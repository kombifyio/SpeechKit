//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/responses"
)

// ── fakes ───────────────────────────────────────────────────────────────────

// fakeProvider is a controllable LiveProviderAdapter for adapter tests.
// Messages enqueued via Push are returned from Receive in order; client
// pushes are recorded for assertion.
type fakeProvider struct {
	mu             sync.Mutex
	connectErr     error
	connectCfg     *LiveConfigFrame
	receiveQueue   chan *LiveMessage
	receiveErrs    chan error
	sentAudio      [][]byte
	sentText       []string
	updatedConfigs []LiveConfigFrame
	toolResponses  []ToolResponseFrame
	streamEndCalls int
	cancelCalls    int
	liveKitSupport bool
	ownTools       bool
	// name is the provider identity Name reports; empty keeps "fake".
	name   string
	closed bool
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{receiveQueue: make(chan *LiveMessage, 16), receiveErrs: make(chan error, 8)}
}

// failNextReceive makes the next Receive fail the way a realtime provider's
// socket does when the vendor closes it mid-session.
func (p *fakeProvider) failNextReceive(err error) {
	p.receiveErrs <- err
}

func (p *fakeProvider) Connect(_ context.Context, cfg LiveConfigFrame) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connectCfg = &cfg
	return p.connectErr
}
func (p *fakeProvider) Receive(ctx context.Context) (*LiveMessage, error) {
	select {
	case err := <-p.receiveErrs:
		return nil, err
	default:
	}
	select {
	case err := <-p.receiveErrs:
		return nil, err
	case msg, ok := <-p.receiveQueue:
		if !ok {
			return nil, errors.New("provider receive channel closed")
		}
		return msg, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (p *fakeProvider) SendAudio(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := append([]byte(nil), b...)
	p.sentAudio = append(p.sentAudio, cp)
	return nil
}
func (p *fakeProvider) SendAudioStreamEnd() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streamEndCalls++
	return nil
}
func (p *fakeProvider) SendText(t string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sentText = append(p.sentText, t)
	return nil
}
func (p *fakeProvider) UpdateInstructions(_ context.Context, cfg LiveConfigFrame) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updatedConfigs = append(p.updatedConfigs, cfg)
	return nil
}
func (p *fakeProvider) SendToolResponse(frame ToolResponseFrame) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.toolResponses = append(p.toolResponses, frame)
	return nil
}
func (p *fakeProvider) CancelResponse() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelCalls++
	return nil
}
func (p *fakeProvider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	close(p.receiveQueue)
	return nil
}
func (p *fakeProvider) Name() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.name != "" {
		return p.name
	}
	return "fake"
}

func (p *fakeProvider) HandlesOwnTools() bool { return p.ownTools }
func (p *fakeProvider) SupportsLiveKitTransport() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.liveKitSupport
}

func (p *fakeProvider) push(msg *LiveMessage) {
	select {
	case p.receiveQueue <- msg:
	default:
	}
}

// fakeResolver returns a fixed LiveConfigFrame, optionally with an error.
type fakeResolver struct {
	frame      LiveConfigFrame
	stepFrames map[int]LiveConfigFrame
	err        error
}

func (r *fakeResolver) Resolve(_ StartFrame) (LiveConfigFrame, error) {
	return r.frame, r.err
}
func (r *fakeResolver) ResolveStep(_ StartFrame, stepIndex int) (LiveConfigFrame, error) {
	if r.err != nil {
		return LiveConfigFrame{}, r.err
	}
	if r.stepFrames != nil {
		if frame, ok := r.stepFrames[stepIndex]; ok {
			return frame, nil
		}
	}
	return LiveConfigFrame{}, errors.New("missing step")
}

// ── test infrastructure ─────────────────────────────────────────────────────

// adapterTestEnv pairs a running httptest.Server hosting a single Adapter
// run() with a connected client websocket. Cleans up on test completion.
type adapterTestEnv struct {
	srv           *httptest.Server
	conn          *websocket.Conn
	provider      LiveProviderAdapter
	resolver      *fakeResolver
	bridgeFactory *fakeMediaBridgeFactory
	done          chan struct{}
	usage         chan VoiceUsage
	idle          time.Duration
}

// startDelegatedAdapterEnv runs the real adapter over a real socket for a
// delegated session — a registered agent target or an own endpoint — and
// reports the budget renewer the adapter publishes. A session that is
// delegated still holds a reserved media window of its own, so the adapter
// must publish the renewer; the origin's renewal route answers 409
// `voice_budget_not_renewable` without it.
//
// The delegated session carries a live authorization (a lease and a delegated
// credential that both expire later), so the adapter runs as the delegated
// session it claims to be instead of failing its authorization first. An own
// endpoint is authorized by its binding and signature over that credential.
func startDelegatedAdapterEnv(
	t *testing.T,
	targetAgentID string,
	directEndpoint *responses.Context,
	endpointBinding string,
	endpointSignature string,
) (*adapterTestEnv, chan func(wssession.VoiceBudget) error) {
	t.Helper()
	env := &adapterTestEnv{
		provider: newFakeProvider(),
		resolver: &fakeResolver{},
		done:     make(chan struct{}),
		usage:    make(chan VoiceUsage, 1),
		idle:     30 * time.Second,
	}
	published := make(chan func(wssession.VoiceBudget) error, 1)
	expiry := time.Now().Add(time.Hour).Unix()
	env.srv = httptest.NewServer(middleware.RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		conn.SetReadLimit(1 << 20)
		adapter := &Adapter{
			Session: &ManagedSession{
				ID:    "test-session",
				Owner: Identity{UserID: "u1"},
				VoiceAgentBinding: wssession.VoiceAgentBinding{
					TargetAgentID:  targetAgentID,
					DirectEndpoint: directEndpoint,
					Lease:          boundTestToken(expiry),
					// An own endpoint is authorized by its own binding and
					// signature over a delegated credential; a registered
					// agent is authorized by its lease.
					EndpointBinding:     endpointBinding,
					EndpointSignature:   endpointSignature,
					CredentialExpiresAt: expiry,
				},
				DelegatedCredential: boundTestToken(expiry),
				VoiceBudget: wssession.VoiceBudget{
					ReservationID: "reservation-delegated",
					ExpiresAt:     time.Now().Add(time.Minute).Unix(),
				},
			},
			Conn:        conn,
			Provider:    env.provider,
			Persona:     env.resolver,
			IdleTimeout: env.idle,
			OnUsage:     func(usage VoiceUsage) { env.usage <- usage },
			OnClose:     func() { close(env.done) },
			SetVoiceBudgetRenewer: func(renew func(wssession.VoiceBudget) error) {
				if renew != nil {
					select {
					case published <- renew:
					default:
					}
				}
			},
		}
		adapter.Run(r.Context())
	})))
	t.Cleanup(func() { env.srv.Close() })

	wsURL := "ws" + strings.TrimPrefix(env.srv.URL, "http")
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	env.conn = conn
	t.Cleanup(func() { _ = conn.CloseNow() })
	return env, published
}

func startAdapterEnv(t *testing.T, idle time.Duration, provider LiveProviderAdapter, resolver *fakeResolver, reservation ...string) *adapterTestEnv {
	t.Helper()
	return startAdapterEnvWithBridge(t, idle, provider, resolver, nil, reservation...)
}

func startAdapterEnvWithBridge(t *testing.T, idle time.Duration, provider LiveProviderAdapter, resolver *fakeResolver, bridgeFactory *fakeMediaBridgeFactory, reservation ...string) *adapterTestEnv {
	t.Helper()
	env := &adapterTestEnv{
		provider:      provider,
		resolver:      resolver,
		bridgeFactory: bridgeFactory,
		done:          make(chan struct{}),
		usage:         make(chan VoiceUsage, 1),
		idle:          idle,
	}
	// The upgrade runs behind the same RequestID middleware the real server
	// mounts, so error frames carry the correlation id a support request
	// would quote.
	env.srv = httptest.NewServer(middleware.RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		conn.SetReadLimit(1 << 20)
		adapter := &Adapter{
			Session:     &ManagedSession{ID: "test-session", Owner: Identity{UserID: "u1"}},
			Conn:        conn,
			Provider:    provider,
			Persona:     resolver,
			IdleTimeout: idle,
			MediaBridge: bridgeFactory,
			OnUsage:     func(usage VoiceUsage) { env.usage <- usage },
			OnClose:     func() { close(env.done) },
		}
		if len(reservation) > 0 {
			adapter.Session.VoiceBudget.ReservationID = reservation[0]
			adapter.Session.VoiceBudget.ExpiresAt = time.Now().Add(time.Minute).Unix()
		}
		adapter.Run(r.Context())
	})))
	t.Cleanup(func() {
		env.srv.Close()
	})

	// Dial as client.
	wsURL := "ws" + strings.TrimPrefix(env.srv.URL, "http")
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	env.conn = conn
	t.Cleanup(func() {
		_ = conn.CloseNow()
	})
	return env
}

type fakeMediaBridgeFactory struct {
	mu       sync.Mutex
	starts   []MediaBridgeRequest
	bridge   *fakeMediaBridge
	startErr error
}

func (f *fakeMediaBridgeFactory) Start(_ context.Context, req MediaBridgeRequest) (MediaBridge, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, req)
	if f.startErr != nil {
		return nil, f.startErr
	}
	if f.bridge == nil {
		f.bridge = &fakeMediaBridge{}
	}
	return f.bridge, nil
}

type fakeMediaBridge struct {
	mu     sync.Mutex
	audio  [][]byte
	closed bool
}

func (b *fakeMediaBridge) SendAudio(data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.audio = append(b.audio, append([]byte(nil), data...))
	return nil
}

func (b *fakeMediaBridge) ClearQueue() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.audio = nil
}

func (b *fakeMediaBridge) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return nil
}

// sendStart sends a "start" frame; helper that nearly every test needs.
func sendStart(t *testing.T, conn *websocket.Conn, frame StartFrame) {
	t.Helper()
	frame.Type = MsgStart
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write start: %v", err)
	}
}

// readBinaryFrame blocks on a single binary (downlink audio) frame and reports
// its length. Times out after 2 seconds.
func readBinaryFrame(t *testing.T, conn *websocket.Conn) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read audio frame: %v", err)
	}
	if typ != websocket.MessageBinary {
		t.Fatalf("expected binary audio frame, got %v", typ)
	}
	return len(data)
}

// readJSONFrame blocks on a single text frame and decodes it as the given
// target type. Times out after 2 seconds.
func readJSONFrame(t *testing.T, conn *websocket.Conn, dst any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("expected text frame, got %v", typ)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("unmarshal frame %s: %v", string(data), err)
	}
}

type staticProviderFactory struct {
	provider LiveProviderAdapter
}

// gatedConnectProvider blocks Connect until the test releases it, so a test
// can hold the session's provider connect while the wake turn goes on.
type gatedConnectProvider struct {
	*fakeProvider
	gate chan struct{}
}

func (p *gatedConnectProvider) Connect(ctx context.Context, cfg LiveConfigFrame) error {
	select {
	case <-p.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	return p.fakeProvider.Connect(ctx, cfg)
}

// acceptingWakeVerifier verifies every wake candidate, on a window small
// enough that the test's short audio completes the collection.
type acceptingWakeVerifier struct{}

func (acceptingWakeVerifier) WakeWindowBytes() int { return 32000 } // 1 s of 16 kHz mono
func (acceptingWakeVerifier) VerifyWake(_ context.Context, _ []byte, phrase, _ string) (WakeVerdict, error) {
	return WakeVerdict{Accepted: true, Phrase: phrase}, nil
}
func (acceptingWakeVerifier) VerifyWakeCloud(_ context.Context, _ []byte, phrase, _ string) (WakeVerdict, error) {
	return WakeVerdict{Accepted: true, Phrase: phrase}, nil
}

// TestWakeTurnAcknowledgesListeningWhileTheProviderConnects runs a wake turn
// against a provider whose connect the test holds: the listening
// acknowledgement goes out while the connect is still waiting, and the frames
// the device streams in that window are held and fed to the provider in
// arrival order behind the verified wake audio, once it is ready.
func TestWakeTurnAcknowledgesListeningWhileTheProviderConnects(t *testing.T) {
	provider := newFakeProvider()
	gate := make(chan struct{})
	slow := &gatedConnectProvider{fakeProvider: provider, gate: gate}
	env := &adapterTestEnv{
		provider: slow,
		resolver: &fakeResolver{},
		done:     make(chan struct{}),
		usage:    make(chan VoiceUsage, 1),
		idle:     30 * time.Second,
	}
	env.srv = httptest.NewServer(middleware.RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		conn.SetReadLimit(1 << 20)
		adapter := &Adapter{
			Session:      &ManagedSession{ID: "test-session", Owner: Identity{UserID: "u1"}},
			Conn:         conn,
			Provider:     slow,
			Persona:      env.resolver,
			IdleTimeout:  env.idle,
			WakeVerifier: acceptingWakeVerifier{},
			OnUsage:      func(usage VoiceUsage) { env.usage <- usage },
			OnClose:      func() { close(env.done) },
		}
		adapter.Run(r.Context())
	})))
	t.Cleanup(func() { env.srv.Close() })

	wsURL := "ws" + strings.TrimPrefix(env.srv.URL, "http")
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	env.conn = conn

	sendStart(t, conn, StartFrame{
		Wake: &WakeCandidate{Phrase: "kombi_frei"},
	})
	// The device drains what it held while the session opened: 1 s of audio,
	// exactly the verifier's window.
	drain := make([]byte, 640) // 20 ms of 16 kHz mono S16LE
	var state StateFrame
	readJSONFrame(t, conn, &state)
	if state.State != "verifying" {
		t.Fatalf("first state = %q, want verifying", state.State)
	}
	writeCtx, writeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer writeCancel()
	for i := 0; i < 50; i++ {
		if err := conn.Write(writeCtx, websocket.MessageBinary, drain); err != nil {
			t.Fatalf("write verification audio: %v", err)
		}
	}
	var verdict WakeResultFrame
	readJSONFrame(t, conn, &verdict)
	if verdict.Type != MsgWakeVerified {
		t.Fatalf("wake result = %q, want wake_verified", verdict.Type)
	}
	readJSONFrame(t, conn, &state)
	if state.State != "listening" {
		t.Fatalf("state after verification = %q, want listening", state.State)
	}
	// The acknowledgement is out while the provider connect is still held.
	provider.mu.Lock()
	notConnected := provider.connectCfg == nil
	provider.mu.Unlock()
	if !notConnected {
		t.Fatalf("listening arrived after the provider connect completed")
	}

	// The device keeps streaming while the server listens: the frames join the
	// hold and must reach the provider only after the wake audio, in order.
	for i := 0; i < 3; i++ {
		if err := conn.Write(writeCtx, websocket.MessageBinary, drain); err != nil {
			t.Fatalf("write live audio: %v", err)
		}
	}
	close(gate)

	// The wake audio is replayed in 3200-byte chunks (50 x 640 B = 10 chunks),
	// then the three held frames follow in order.
	want := 10 + 3
	deadline := time.Now().Add(5 * time.Second)
	for {
		provider.mu.Lock()
		sent := len(provider.sentAudio)
		provider.mu.Unlock()
		if sent == want {
			break
		}
		if sent > want || time.Now().After(deadline) {
			t.Fatalf("provider received %d audio sends, want %d", sent, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	provider.mu.Lock()
	heldInOrder := len(provider.sentAudio[10]) == len(drain) && len(provider.sentAudio[12]) == len(drain)
	replayChunks := true
	for i := 0; i < 10; i++ {
		if len(provider.sentAudio[i]) != 3200 {
			replayChunks = false
		}
	}
	provider.mu.Unlock()
	if !heldInOrder {
		t.Fatalf("held frames reached the provider out of order: %d, %d, %d bytes",
			len(provider.sentAudio[10]), len(provider.sentAudio[11]), len(provider.sentAudio[12]))
	}
	if !replayChunks {
		t.Fatalf("the wake audio was not replayed in 3200-byte chunks")
	}

	// The turn ends with the device's audio_end, forwarded after the held audio.
	endCtx, endCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer endCancel()
	if err := conn.Write(endCtx, websocket.MessageText, []byte(`{"type":"audio_end"}`)); err != nil {
		t.Fatalf("write audio_end: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		provider.mu.Lock()
		calls := provider.streamEndCalls
		provider.mu.Unlock()
		if calls > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audio_end was not forwarded to the provider")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The session still answers and ends cleanly on the client's stop.
	provider.push(&LiveMessage{OutputTranscript: "Hallo!", OutputTranscriptDone: true, Done: true})
	var transcript TranscriptFrame
	readJSONFrame(t, conn, &transcript)
	if transcript.Text != "Hallo!" {
		t.Fatalf("reply transcript = %q, want Hallo!", transcript.Text)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	if err := conn.Write(stopCtx, websocket.MessageText, []byte(`{"type":"stop"}`)); err != nil {
		t.Fatalf("write stop: %v", err)
	}
	var end SessionEndFrame
	readJSONFrame(t, conn, &end)
	if end.Reason != "client" {
		t.Fatalf("session end reason = %q, want client", end.Reason)
	}
	select {
	case <-env.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("session did not end after the client stop")
	}
}

func (f staticProviderFactory) NewProvider() LiveProviderAdapter {
	return f.provider
}

// mustManager builds a SessionManager with a deterministic test secret. The
// session-manager behavior tests themselves moved to
// app/internal/server/wssession; this helper stays because the WS handler and
// LiveKit tests construct managers constantly.
// Offline TurnDelivery sampling (platform-9ph400.1.8): reconciled turns
// aggregate per (slot, route, provider, language, device class); an error
// is an accepted input with no first audio, a success a completed or
// verified turn, and unmeasured cost/load/battery stay unknown (nil),
// never zero.
func TestSampleTurnDeliveriesAggregatesHonestly(t *testing.T) {
	cost := func(v float64) *float64 { return &v }
	turn := func(id, route, provider string, complete bool, firstAudio int64) TurnDelivery {
		return TurnDelivery{
			SessionID: "voice-1", TurnID: id, Mode: VoiceModeVoiceAgent,
			Route: route, Provider: provider, Execution: ExecutionRemote,
			InputAccepted: true, FirstAudioSent: firstAudio >= 0,
			Completion: complete, FirstAudioMs: firstAudio,
		}
	}
	records := []TurnDelivery{
		turn("t1", "realtime.openai.gpt-realtime-2", "openai", true, 300),
		turn("t2", "realtime.openai.gpt-realtime-2", "openai", false, -1), // accepted, no first audio: error
		turn("t3", "realtime.openai.gpt-realtime-2", "openai", true, 500), // box cell, cost unknown on t4
		turn("t4", "realtime.openai.gpt-realtime-2", "openai", true, 700),
		turn("t5", "tts.local.sherpa-piper", "local", true, 120),
		TurnDelivery{SessionID: "voice-1", TurnID: "t6", Mode: VoiceModeDictation, Route: "stt.groq.whisper-large-v3-turbo", Provider: "groq", Execution: ExecutionRemote, InputAccepted: true, FirstAudioSent: true, FirstAudioMs: 100},
		turn("t7", "realtime.openai.gpt-realtime-2", "openai", true, 300), // no facts: skipped
	}
	facts := map[string]TurnSampleFacts{
		"t1": {Language: "de", DeviceClass: "phone", GrossCostUSD: cost(0.02)},
		"t2": {Language: "de", DeviceClass: "phone", GrossCostUSD: cost(0.04)},
		"t3": {Language: "de", DeviceClass: "box", GrossCostUSD: cost(0.03)},
		"t4": {Language: "de", DeviceClass: "box"}, // cost unknown
		"t5": {Language: "de", DeviceClass: "box", DeviceLoadPct: cost(40), BatteryPctPerHour: cost(5)},
		"t6": {Language: "de", DeviceClass: "phone"},
	}
	samples, skipped := SampleTurnDeliveries(records, facts)
	if skipped != 2 {
		t.Fatalf("skipped = %d, want 2 (dictation turn + unfacted turn)", skipped)
	}
	byCell := map[string]VoiceRouteSample{}
	for _, sample := range samples {
		byCell[sample.Slot+"|"+sample.Route+"|"+sample.DeviceClass+"|"+sample.Scenario] = sample
	}
	phone := byCell["realtime|realtime.openai.gpt-realtime-2|phone|normal"]
	if phone.Turns != 2 || phone.Errors != 1 || phone.TaskSuccesses != 1 {
		t.Fatalf("phone cell = %+v, want 2 turns/1 error/1 success", phone)
	}
	if phone.FirstAudioP50Ms == nil || *phone.FirstAudioP50Ms != 300 {
		t.Fatalf("phone first audio = %v, want the measured mean 300", phone.FirstAudioP50Ms)
	}
	if phone.GrossCostUSD == nil || *phone.GrossCostUSD != 0.06 {
		t.Fatalf("phone gross cost = %v, want 0.06 (every turn measured)", phone.GrossCostUSD)
	}
	if phone.DeviceLoadPct != nil || phone.BatteryPctPerHour != nil {
		t.Fatalf("unmeasured load/battery fabricated: %+v", phone)
	}
	box := byCell["realtime|realtime.openai.gpt-realtime-2|box|normal"]
	if box.GrossCostUSD != nil {
		t.Fatalf("box cost = %v, want unknown while one turn is unmeasured", *box.GrossCostUSD)
	}
	if box.FirstAudioP50Ms == nil || *box.FirstAudioP50Ms != 600 {
		t.Fatalf("box first audio = %v, want 600", box.FirstAudioP50Ms)
	}
	local := byCell["tts|tts.local.sherpa-piper|box|normal"]
	if local.Provider != "local" || local.DeviceLoadPct == nil || *local.DeviceLoadPct != 40 ||
		local.BatteryPctPerHour == nil || *local.BatteryPctPerHour != 5 || local.GrossCostUSD != nil {
		t.Fatalf("local cell = %+v, want measured load/battery and unknown cost", local)
	}
	// Edge scenarios stay separate samples carrying their observed outcome.
	edgeRecords := []TurnDelivery{turn("e1", "realtime.openai.gpt-realtime-2", "openai", false, -1)}
	edgeFacts := map[string]TurnSampleFacts{
		"e1": {Language: "de", DeviceClass: "phone", Scenario: "provider_outage", FallbackOutcome: "next_allowed"},
	}
	edgeSamples, edgeSkipped := SampleTurnDeliveries(edgeRecords, edgeFacts)
	if edgeSkipped != 0 || len(edgeSamples) != 1 || edgeSamples[0].Scenario != "provider_outage" ||
		edgeSamples[0].FallbackOutcome != "next_allowed" || edgeSamples[0].Turns != 1 {
		t.Fatalf("edge samples = %+v skipped=%d", edgeSamples, edgeSkipped)
	}
	// A turn never accepted is not an error; providers normalize like the
	// qualification side, and an invalid provider id skips the turn.
	extra := []TurnDelivery{
		// Never accepted (no input stage): not an error even with no first audio.
		{SessionID: "voice-1", TurnID: "x1", Mode: VoiceModeVoiceAgent, Route: "realtime.openai.gpt-realtime-2", Provider: " OpenAI ", Execution: ExecutionRemote, FirstAudioMs: -1},
		{SessionID: "voice-1", TurnID: "x2", Mode: VoiceModeVoiceAgent, Route: "realtime.openai.gpt-realtime-2", Provider: "bad provider", Execution: ExecutionRemote, FirstAudioMs: 200, FirstAudioSent: true, Completion: true},
	}
	extraFacts := map[string]TurnSampleFacts{
		"x1": {Language: "de", DeviceClass: "phone"},
		"x2": {Language: "de", DeviceClass: "phone"},
	}
	extraSamples, extraSkipped := SampleTurnDeliveries(extra, extraFacts)
	if extraSkipped != 1 || len(extraSamples) != 1 || extraSamples[0].Provider != "openai" || extraSamples[0].Errors != 0 {
		t.Fatalf("extra samples = %+v skipped=%d, want one normalized openai sample with no errors", extraSamples, extraSkipped)
	}
}

func TestCompareVoiceRouteSamplesKeepsUnknowns(t *testing.T) {
	cost := func(v float64) *float64 { return &v }
	samples := []VoiceRouteSample{
		{Slot: "realtime", Route: "realtime.openai.gpt-realtime-2", Provider: "openai", Language: "de", DeviceClass: "phone", Turns: 100, Errors: 2, TaskSuccesses: 90, FirstAudioP50Ms: cost(300), GrossCostUSD: cost(9)},
		{Slot: "realtime", Route: "realtime.alt.model", Provider: "alt", Language: "de", DeviceClass: "phone", Turns: 100, Errors: 4, TaskSuccesses: 80, FirstAudioP50Ms: cost(400)}, // cost unknown
		{Slot: "realtime", Route: "realtime.alt.model", Provider: "alt", Language: "de", DeviceClass: "box", Turns: 50, Errors: 1, TaskSuccesses: 45},
	}
	comparisons := CompareVoiceRouteSamples(samples, "realtime.openai.gpt-realtime-2")
	if len(comparisons) != 2 {
		t.Fatalf("comparisons = %+v, want one per candidate cell", comparisons)
	}
	byDevice := map[string]VoiceRouteSampleComparison{}
	for _, comparison := range comparisons {
		byDevice[comparison.DeviceClass] = comparison
	}
	phone := byDevice["phone"]
	near := func(value *float64, want float64) bool {
		return value != nil && *value > want-1e-9 && *value < want+1e-9
	}
	if !phone.BaselineAvailable || !near(phone.ErrorRateDelta, 0.02) ||
		!near(phone.SuccessRateDelta, -0.1) || !near(phone.FirstAudioMsDelta, 100) {
		t.Fatalf("phone comparison = %+v", phone)
	}
	if phone.GrossCostPerSuccessDelta != nil {
		t.Fatalf("candidate cost unknown but delta fabricated: %v", *phone.GrossCostPerSuccessDelta)
	}
	box := byDevice["box"]
	if box.BaselineAvailable || box.Baseline != nil || box.ErrorRateDelta != nil || box.FirstAudioMsDelta != nil {
		t.Fatalf("baseline-less cell must stay explicitly unavailable: %+v", box)
	}
	// Provider binding: the same route under another provider is a
	// candidate against the (route, lowest-provider) baseline incarnation,
	// never a second baseline.
	dualProvider := []VoiceRouteSample{
		{Slot: "realtime", Route: "realtime.openai.gpt-realtime-2", Provider: "openai", Language: "de", DeviceClass: "phone", Turns: 100, Errors: 2, TaskSuccesses: 90},
		{Slot: "realtime", Route: "realtime.openai.gpt-realtime-2", Provider: "azure-openai", Language: "de", DeviceClass: "phone", Turns: 100, Errors: 5, TaskSuccesses: 85},
	}
	dual := CompareVoiceRouteSamples(dualProvider, "realtime.openai.gpt-realtime-2")
	if len(dual) != 1 || !dual[0].BaselineAvailable || dual[0].Baseline == nil || dual[0].Baseline.Provider != "azure-openai" ||
		dual[0].Candidate == nil || dual[0].Candidate.Provider != "openai" {
		t.Fatalf("dual-provider comparison = %+v, want azure-openai baseline vs openai candidate", dual)
	}
}

func mustManager(t *testing.T, opts Options) *SessionManager {
	t.Helper()
	if len(opts.TicketSecret) == 0 {
		opts.TicketSecret = []byte("super-secret-key-16+bytes")
	}
	m, err := NewSessionManager(opts)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	return m
}

// recordingWakeProvider records every byte a wake turn hands to its provider:
// audio, and the phrase's audio beside it (wakeStarter).
type recordingWakeProvider struct {
	*fakeProvider
	lead    []byte
	refuses bool
	onAudio func() // runs after each chunk
}

func (p *recordingWakeProvider) SendAudio(b []byte) error {
	defer p.onAudio()
	return p.fakeProvider.SendAudio(b)
}

func (p *recordingWakeProvider) StartWake(start cascaded.WakeStart) bool {
	if p.refuses {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lead = append(p.lead, start.Lead...)
	return true
}

func (p *recordingWakeProvider) got() (lead, audio []byte, closed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return bytes.Clone(p.lead), bytes.Join(p.sentAudio, nil), p.closed
}

// gatedWakeVerifier decides on a 1 s window when the test says so, and keeps
// what it was given. It ignores its context, as a stuck one does.
type gatedWakeVerifier struct {
	gate   chan struct{}
	accept bool
	heard  chan []byte
}

func (v gatedWakeVerifier) WakeWindowBytes() int { return 32000 }
func (v gatedWakeVerifier) VerifyWake(_ context.Context, pcm []byte, phrase, _ string) (WakeVerdict, error) {
	v.heard <- bytes.Clone(pcm)
	<-v.gate
	return WakeVerdict{Accepted: v.accept, Phrase: phrase, PhraseBytes: 16000, TrimBytes: 25600, Stage: wakeStageCloud}, nil
}
func (v gatedWakeVerifier) VerifyWakeCloud(ctx context.Context, pcm []byte, phrase, locale string) (WakeVerdict, error) {
	return v.VerifyWake(ctx, pcm, phrase, locale)
}

// TestNoWakeAudioLeavesBeforeItsVerdict: the verifier gets the candidate
// window and nobody gets another byte until the wake is verified, its
// arbitration won and the budget authority has answered. Then the provider
// gets everything from the end of the phrase on, in order, without a gap.
func TestNoWakeAudioLeavesBeforeItsVerdict(t *testing.T) {
	const reject, lost, refused, gone, stop, stuck, accept = "reject", "arbitration lost", "budget refused", "disconnect", "stop", "verifier stuck", "accept"
	const stopLater, goneLater, declined = "stop during the replay", "disconnect during the replay", "provider takes no turn"
	for _, name := range []string{reject, lost, refused, gone, stop, stuck, accept, stopLater, goneLater, declined} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			provider := &recordingWakeProvider{fakeProvider: newFakeProvider(), refuses: name == declined, onAudio: func() {}}
			var adapter *Adapter
			var conn *websocket.Conn
			if name == stopLater || name == goneLater {
				provider.onAudio = sync.OnceFunc(func() { // the client leaves while the first chunk is on its way
					if name == goneLater {
						_ = conn.CloseNow()
					} else {
						_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"stop"}`))
					}
					<-adapter.uplinkHold.gone
				})
			}
			verifier := gatedWakeVerifier{gate: make(chan struct{}), accept: name != reject, heard: make(chan []byte, 2)}
			openGate := sync.OnceFunc(func() { close(verifier.gate) })
			defer openGate()
			budgetGate := make(chan struct{})
			openBudget := sync.OnceFunc(func() { close(budgetGate) })
			defer openBudget()
			owner := Identity{UserID: "wake-" + name}
			done := make(chan bool, 1)
			srv := httptest.NewServer(middleware.RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				server, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
				if err != nil {
					t.Errorf("server accept: %v", err)
					return
				}
				server.SetReadLimit(1 << 20)
				adapter = &Adapter{
					Session: &ManagedSession{ID: "wake-" + name, Owner: owner, VoiceBudget: wssession.VoiceBudget{Deferred: true}},
					Conn:    server, Provider: provider, Persona: &fakeResolver{}, IdleTimeout: 30 * time.Second, WakeVerifier: verifier,
					ActivateVoiceBudget: func(context.Context, wssession.Identity, wssession.VoiceBudget) (VoiceBudgetGrant, error) {
						<-budgetGate
						return VoiceBudgetGrant{}, ErrVoiceActivationExhausted
					},
				}
				adapter.Run(r.Context())
				adapter.uplinkHold.mu.Lock()
				defer adapter.uplinkHold.mu.Unlock()
				done <- adapter.uplinkHold.readerDone
			})))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			dialed, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatalf("client dial: %v", err)
			}
			conn = dialed
			defer conn.CloseNow() //nolint:errcheck // best effort
			loudness := -30.0
			sendStart(t, conn, StartFrame{DeviceID: "box-far", AreaID: "kitchen",
				Wake: &WakeCandidate{Phrase: "kombi_frei", Silent: true, PrerollMs: 500, RMSDB: &loudness}})
			var state StateFrame
			readJSONFrame(t, conn, &state)
			if state.State != "verifying" {
				t.Fatalf("first state = %q, want verifying", state.State)
			}
			// 2 s in frames that each carry their own number: the first 1 s is the
			// window, the rest is said while the check runs.
			var spoken []byte
			for i := range 100 {
				frame := bytes.Repeat([]byte{byte(i + 1), 0}, 320)
				spoken = append(spoken, frame...)
				if err := conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
					t.Fatalf("write audio: %v", err)
				}
			}
			silent := func(when string) {
				t.Helper()
				time.Sleep(150 * time.Millisecond)
				if lead, audio, _ := provider.got(); len(lead)+len(audio) != 0 {
					t.Fatalf("%s: the provider already has %d bytes", when, len(lead)+len(audio))
				}
			}
			if window := <-verifier.heard; !bytes.Equal(window, spoken[:32000]) {
				t.Fatalf("the verifier got %d bytes, want the 32000 of the candidate window", len(window))
			}
			silent("during the check")

			var verdict WakeResultFrame
			switch name {
			case gone:
				_ = conn.CloseNow()
			case stop:
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"stop"}`))
			case lost:
				louder := -10.0
				globalWakeArbiter.Arbitrate(ctx, owner.UserID, "", "box-near", "kitchen", "kombi_frei", 0.9, &louder, nil)
				openGate()
			case stuck: // the verifier never answers: its time runs out
			default:
				openGate()
			}
			switch name {
			case gone, stop:
			case reject, lost:
				if readJSONFrame(t, conn, &verdict); verdict.Type != MsgWakeRejected {
					t.Fatalf("wake result = %q, want wake_rejected", verdict.Type)
				}
			default:
				if name == stuck {
					time.Sleep(wakeVerifyTimeout - time.Second) // longer than readJSONFrame waits
					silent("while the verifier is stuck")
				}
				if readJSONFrame(t, conn, &verdict); verdict.Type != MsgWakeVerified {
					t.Fatalf("wake result = %q, want wake_verified", verdict.Type)
				}
				silent("before the budget authority answered")
			}
			openBudget()
			if name == refused || name == stuck || name == accept {
				trim, leadFrom := 25600, 16000-wakeLeadMarginBytes
				if name == stuck {
					trim, leadFrom = 0, 0 // nobody knows where the phrase ends
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					lead, audio, _ := provider.got()
					if bytes.Equal(audio, spoken[trim:]) && bytes.Equal(lead, spoken[leadFrom:trim]) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("after the verdict: lead %d and %d bytes of audio, want %d and %d in order", len(lead), len(audio), trim-leadFrom, len(spoken)-trim)
					}
					time.Sleep(5 * time.Millisecond)
				}
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"stop"}`))
			}
			// The verifier of a session that ended early is still stuck here.
			select {
			case readerDone := <-done:
				if !readerDone {
					t.Fatal("the session ended before its read pump")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the session did not end")
			}
			lead, audio, closed := provider.got()
			if !closed {
				t.Fatal("the provider was left open")
			}
			if name == stopLater || name == goneLater {
				if !bytes.Equal(audio, spoken[25600:25600+3200]) {
					t.Fatalf("the provider got %d bytes, want the one chunk before the client left", len(audio))
				}
				return
			}
			if name != refused && name != stuck && name != accept && len(lead)+len(audio) != 0 {
				t.Fatalf("the provider got %d bytes of a turn that never was one", len(lead)+len(audio))
			}
		})
	}
}

// wakeTurnSTT is a batch recogniser that keeps what it was given.
type wakeTurnSTT struct {
	mu     sync.Mutex
	audios [][]byte
	answer func(audio []byte) *stt.Result
}

func (s *wakeTurnSTT) Route(_ context.Context, audio []byte, _ float64, _ stt.TranscribeOpts) (*stt.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audios = append(s.audios, bytes.Clone(audio))
	return s.answer(audio), nil
}

type echoAgent struct{}

func (echoAgent) Run(_ context.Context, in cascaded.AgentInput) (cascaded.AgentOutput, error) {
	return cascaded.AgentOutput{Text: in.Utterance}, nil
}

// noLiveRecognition fails a wake turn that is given to a live recogniser.
type noLiveRecognition struct{ t *testing.T }

func (n noLiveRecognition) OpenRecognition(context.Context, cascaded.RecognitionOptions, func()) (cascaded.Recognition, error) {
	n.t.Error("a wake turn opened a live recognition")
	return nil, errors.New("no live recognition")
}

// squareWave is ms of a 400 Hz sound at level, 16 kHz S16LE.
func squareWave(ms int, level int16) []byte {
	pcm := make([]byte, 0, ms*32)
	for i := range ms * 16 {
		v := level
		if i/20%2 == 0 {
			v = -level
		}
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(v)) //nolint:gosec // the bits of a sample
	}
	return pcm
}

// TestWakeTurnKeepsItsWordsAndLosesItsPhrase: a verified wake turn is
// recognised whole, with the phrase it was said in one breath with, and the
// agent gets the request without the phrase and with every word.
func TestWakeTurnKeepsItsWordsAndLosesItsPhrase(t *testing.T) {
	room, voice := func(ms int) []byte { return squareWave(ms, 60) }, func(ms int) []byte { return squareWave(ms, 6000) }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	lead := voice(500)
	verifier := NewSTTWakeVerifier(&wakeTranscriberStub{}, map[string]WakePhrase{
		"kombi_frei": {Cores: []string{"kombify"}, Heard: CompileWakeHeard("kombi_frei", []string{"kombi (?:frei|fi)"})},
	}, nil).(wakeStripper)
	strip := func(text string) string { return verifier.StripWake(text, "kombi_frei") }
	said := func(text string) func([]byte) *stt.Result {
		return func([]byte) *stt.Result { return &stt.Result{Text: text} }
	}
	for _, tc := range []struct {
		name     string
		lead     []byte
		audio    []byte
		answer   func([]byte) *stt.Result
		complete bool
		want     string // "": no turn
		withLead bool
	}{
		{"one breath", lead, join(voice(900), room(1500)), said("Kombi frei, Licht an."), false, "Licht an.", true},
		{"a complete command", lead, join(voice(900), room(600)), said("Kombi frei, Licht an."), true, "Licht an.", true},
		{"no word times", nil, join(lead, voice(900), room(1500)), said("Kombi frei Licht an."), false, "Licht an.", false},
		{"an unknown spelling of the phrase", lead, join(voice(900), room(1500)), func([]byte) *stt.Result {
			return &stt.Result{Text: "Kombinat Licht an.", Words: []stt.WordConfidence{{Text: "Kombinat", EndMs: 480}, {Text: "Licht", StartMs: 480, EndMs: 900}, {Text: "an.", StartMs: 900, EndMs: 1300}}}
		}, false, "Licht an.", true},
		{"the phrase was not heard again", lead, join(voice(900), room(1500)), said("Mach das Licht an."), false, "Mach das Licht an.", true},
		{"a pause, then the product by name", lead, join(room(1500), voice(900), room(1500)), said("Kombify ist was?"), false, "Kombify ist was?", false},
		{"the phrase alone", nil, join(lead, room(1500)), said("Kombi frei."), false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			batch := &wakeTurnSTT{answer: tc.answer}
			provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}, Recognizer: noLiveRecognition{t},
				CompleteUtterance: func(text, _ string) bool { return tc.complete && text == "Licht an." }})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
				t.Fatal(err)
			}
			defer provider.Close() //nolint:errcheck // best effort
			if !provider.StartWake(cascaded.WakeStart{Lead: tc.lead, Strip: strip}) {
				t.Fatal("the provider took no wake turn")
			}
			for off := 0; off < len(tc.audio); off += 640 {
				if err := provider.SendAudio(tc.audio[off:min(off+640, len(tc.audio))]); err != nil {
					t.Fatal(err)
				}
			}
			if tc.want == "" {
				waitCtx, stop := context.WithTimeout(ctx, 300*time.Millisecond)
				defer stop()
				if msg, err := provider.Receive(waitCtx); err == nil {
					t.Fatalf("the phrase alone became a turn: %+v", msg)
				}
				return
			}
			msg, err := provider.Receive(ctx)
			if err != nil || msg.InputTranscript != tc.want {
				t.Fatalf("the agent was asked %+v (%v), want %q", msg, err, tc.want)
			}
			batch.mu.Lock()
			defer batch.mu.Unlock()
			for _, heard := range batch.audios {
				want := tc.audio
				if tc.withLead {
					want = join(tc.lead, tc.audio)
				}
				if !bytes.HasPrefix(want, heard) || len(heard) < len(want)-len(room(1500)) {
					t.Fatalf("a recognition got %d bytes that are not the whole turn so far", len(heard))
				}
			}
		})
	}
}

// stallingSTT never answers its first recognition, also when it is cancelled.
type stallingSTT struct {
	asked   atomic.Int32
	release chan struct{}
}

func (s *stallingSTT) Route(context.Context, []byte, float64, stt.TranscribeOpts) (*stt.Result, error) {
	if s.asked.Add(1) == 1 {
		<-s.release
		return nil, errors.New("stalled")
	}
	return &stt.Result{Text: "Licht an."}, nil
}

// TestStalledEarlyRecognitionDoesNotHoldTheTurn: a wake turn whose early
// recognition never answers is recognised anew at its end.
func TestStalledEarlyRecognitionDoesNotHoldTheTurn(t *testing.T) {
	t.Parallel()
	batch := &stallingSTT{release: make(chan struct{})}
	defer close(batch.release)
	provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
		t.Fatal(err)
	}
	defer provider.Close() //nolint:errcheck // best effort
	if !provider.StartWake(cascaded.WakeStart{}) {
		t.Fatal("the provider took no wake turn")
	}
	for _, audio := range [][]byte{squareWave(900, 6000), squareWave(1500, 60)} {
		for off := 0; off < len(audio); off += 640 {
			if err := provider.SendAudio(audio[off : off+640]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if msg, err := provider.Receive(ctx); err != nil || msg.InputTranscript != "Licht an." {
		t.Fatalf("the stalled turn became %+v (%v)", msg, err)
	}
	if asked := batch.asked.Load(); asked != 2 {
		t.Fatalf("%d recognitions, want the stalled one and one for the whole turn", asked)
	}
}

// TestShortNoisePeaksDoNotHoldTurnClosing proves that isolated 20 ms noise
// peaks during trailing silence do not reset turn closing across chunk borders
// (20, 60, 100 ms and odd-byte chunks), while turn start stays as sensitive as
// main and continuations at the 800 ms deadline are never cut off or answered
// with a stale early recognition.
func TestShortNoisePeaksDoNotHoldTurnClosing(t *testing.T) {
	room := func(ms int) []byte { return squareWave(ms, 60) }
	voice := func(ms int) []byte { return squareWave(ms, 6000) }
	click := func() []byte { return squareWave(20, 12000) }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	sendChunked := func(t *testing.T, p *CascadedProvider, pcm []byte, chunkBytes int, oddFirst bool) {
		t.Helper()
		for off := 0; off < len(pcm); {
			sz := chunkBytes
			if oddFirst && off == 0 && sz > 1 {
				sz--
			}
			end := min(len(pcm), off+sz)
			if err := p.SendAudio(pcm[off:end]); err != nil {
				t.Fatal(err)
			}
			off = end
		}
	}

	t.Run("isolated 20ms peaks do not reset trailing silence across chunk sizes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			chunkBytes int
			oddFirst   bool
		}{
			{"20ms", 640, false},
			{"60ms", 1920, false},
			{"100ms", 3200, false},
			{"20ms-odd", 640, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				batch := &wakeTurnSTT{answer: func([]byte) *stt.Result {
					return &stt.Result{Text: "Was ist die Hauptstadt von Frankreich?"}
				}}
				provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}, Recognizer: noLiveRecognition{t}})
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
					t.Fatal(err)
				}
				defer provider.Close() //nolint:errcheck // best effort
				if !provider.StartWake(cascaded.WakeStart{}) {
					t.Fatal("the provider took no wake turn")
				}
				// 900 ms speech followed by 800 ms silence containing isolated 20 ms
				// clicks (including one misaligned by 5 ms across 10 ms windows).
				// Send only through 900 + 820 ms so the turn can only commit here
				// if the 20 ms peaks did NOT reset the 800 ms silence timer.
				stream := join(
					voice(900),
					room(205), click(),
					room(275), click(),
					room(300),
				)
				sendChunked(t, provider, stream, tc.chunkBytes, tc.oddFirst)
				msg, err := provider.Receive(ctx)
				if err != nil || msg.InputTranscript != "Was ist die Hauptstadt von Frankreich?" {
					t.Fatalf("turn after isolated peaks = %+v (%v)", msg, err)
				}
			})
		}
	})

	t.Run("quiet alternating speech starts wake and ordinary turns", func(t *testing.T) {
		t.Parallel()
		stream := join(
			squareWave(1100, 1000),
			squareWave(20, 2700), squareWave(20, 1800), squareWave(20, 2700), squareWave(20, 1800), squareWave(20, 2700),
			squareWave(1100, 1000),
		)
		for _, wake := range []bool{true, false} {
			for _, chunkBytes := range []int{640, 1920, 3200} {
				name := fmt.Sprintf("wake=%v-%dms", wake, chunkBytes/32)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					batch := &wakeTurnSTT{answer: func([]byte) *stt.Result {
						return &stt.Result{Text: "quiet speech"}
					}}
					var rec cascaded.RecognitionStreamer
					if wake {
						rec = noLiveRecognition{t}
					}
					provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}, Recognizer: rec})
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
						t.Fatal(err)
					}
					defer provider.Close() //nolint:errcheck // best effort
					if wake && !provider.StartWake(cascaded.WakeStart{}) {
						t.Fatal("the provider took no wake turn")
					}
					sendChunked(t, provider, stream, chunkBytes, false)
					msg, err := provider.Receive(ctx)
					if err != nil || msg.InputTranscript != "quiet speech" {
						t.Fatalf("quiet speech turn = %+v (%v)", msg, err)
					}
				})
			}
		}
	})

	t.Run("continuation at 780ms pause is not cut off on wake or ordinary turns", func(t *testing.T) {
		t.Parallel()
		prefix := join(room(1100), voice(900), room(780), voice(200))
		stream := join(prefix, room(1000))
		for _, wake := range []bool{true, false} {
			for _, tc := range []struct {
				name       string
				chunkBytes int
				oddFirst   bool
			}{
				{"20ms", 640, false},
				{"60ms", 1920, false},
				{"100ms", 3200, false},
				{"20ms-odd", 640, true},
			} {
				name := fmt.Sprintf("wake=%v-%s", wake, tc.name)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					// Answer deterministically from the audio content so racing
					// early recognitions never affect the assertion.
					batch := &wakeTurnSTT{answer: func(audio []byte) *stt.Result {
						if len(audio) >= len(prefix) {
							return &stt.Result{Text: "Was ist die Hauptstadt von Frankreich?"}
						}
						return &stt.Result{Text: "Was ist die Hauptstadt"}
					}}
					var rec cascaded.RecognitionStreamer
					if wake {
						rec = noLiveRecognition{t}
					}
					provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}, Recognizer: rec})
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
						t.Fatal(err)
					}
					defer provider.Close() //nolint:errcheck // best effort
					if wake && !provider.StartWake(cascaded.WakeStart{}) {
						t.Fatal("the provider took no wake turn")
					}
					sendChunked(t, provider, stream, tc.chunkBytes, tc.oddFirst)
					msg, err := provider.Receive(ctx)
					if err != nil || msg.InputTranscript != "Was ist die Hauptstadt von Frankreich?" {
						t.Fatalf("delivered transcript = %+v (%v), want full continuation", msg, err)
					}
				})
			}
		}
	})

	t.Run("audio_end during pending continuation does not use stale early recognition", func(t *testing.T) {
		t.Parallel()
		// 1100 ms room + 900 ms speech + 400 ms pause (triggers early STT at 250 ms)
		// + 20 ms continuation onset, immediately followed by SendAudioStreamEnd.
		beforeTail := join(room(1100), voice(900), room(400))
		tail := voice(20)
		fullLen := len(beforeTail) + len(tail)
		earlyDone := make(chan struct{})
		var earlyOnce sync.Once
		batch := &wakeTurnSTT{answer: func(audio []byte) *stt.Result {
			if len(audio) < fullLen {
				earlyOnce.Do(func() { close(earlyDone) })
				return &stt.Result{Text: "stale early"}
			}
			return &stt.Result{Text: "with continuation"}
		}}
		provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}, Recognizer: noLiveRecognition{t}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
			t.Fatal(err)
		}
		defer provider.Close() //nolint:errcheck // best effort
		if !provider.StartWake(cascaded.WakeStart{}) {
			t.Fatal("the provider took no wake turn")
		}
		sendChunked(t, provider, beforeTail, 640, false)
		select {
		case <-earlyDone:
		case <-ctx.Done():
			t.Fatal("early recognition did not run")
		}
		sendChunked(t, provider, tail, 640, false)
		if err := provider.SendAudioStreamEnd(); err != nil {
			t.Fatal(err)
		}
		msg, err := provider.Receive(ctx)
		if err != nil || msg.InputTranscript != "with continuation" {
			t.Fatalf("audio_end transcript = %+v (%v), want %q", msg, err, "with continuation")
		}
	})

	t.Run("bounded hold closes turn when stream stops on a peak at the deadline", func(t *testing.T) {
		t.Parallel()
		batch := &wakeTurnSTT{answer: func([]byte) *stt.Result {
			return &stt.Result{Text: "bounded close"}
		}}
		provider := NewCascadedProvider(CascadedDeps{STT: batch, Agent: echoAgent{}, Recognizer: noLiveRecognition{t}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
			t.Fatal(err)
		}
		defer provider.Close() //nolint:errcheck // best effort
		if !provider.StartWake(cascaded.WakeStart{}) {
			t.Fatal("the provider took no wake turn")
		}
		// 900 ms speech + 780 ms quiet + 20 ms peak right at the 800 ms deadline, then stream stops.
		stream := join(voice(900), room(780), click())
		sendChunked(t, provider, stream, 640, false)
		msg, err := provider.Receive(ctx)
		if err != nil || msg.InputTranscript != "bounded close" {
			t.Fatalf("bounded hold transcript = %+v (%v), want %q", msg, err, "bounded close")
		}
	})

	t.Run("live recognizer does not reuse stale flush on pending continuation", func(t *testing.T) {
		t.Parallel()
		rec := &flushingLiveRec{opened: make(chan struct{}), flushed: make(chan struct{})}
		batch := &wakeTurnSTT{answer: func([]byte) *stt.Result { return &stt.Result{Text: "batch fallback"} }}
		provider := NewCascadedProvider(CascadedDeps{
			STT: batch, Agent: echoAgent{}, Recognizer: rec,
			CompleteUtterance: func(text, _ string) bool { return text == "Licht aus" },
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := provider.Connect(ctx, LiveConfigFrame{Locale: "de"}); err != nil {
			t.Fatal(err)
		}
		defer provider.Close() //nolint:errcheck // best effort
		// 100 ms speech starts live recognition; wait until it opens and catches up
		// with that 100 ms burst before sending 260 ms of pause (>= 250 ms flush,
		// < 300 ms earlyCommitSilenceMs).
		sendChunked(t, provider, voice(100), 640, false)
		select {
		case <-rec.opened:
		case <-ctx.Done():
			t.Fatal("live recognizer did not open")
		}
		time.Sleep(120 * time.Millisecond)
		sendChunked(t, provider, room(260), 640, false)
		select {
		case <-rec.flushed:
		case <-ctx.Done():
			t.Fatal("live recognizer flush did not trigger")
		}
		// Inject 20 ms continuation onset and immediately send audio_end: must NOT return stale "Licht aus"!
		sendChunked(t, provider, voice(20), 640, false)
		if err := provider.SendAudioStreamEnd(); err != nil {
			t.Fatal(err)
		}
		msg, err := provider.Receive(ctx)
		if err != nil || msg.InputTranscript != "Licht aus im Wohnzimmer" {
			t.Fatalf("live audio_end transcript = %+v (%v), want %q", msg, err, "Licht aus im Wohnzimmer")
		}
	})
}

type flushingLiveRec struct {
	mu       sync.Mutex
	opts     cascaded.RecognitionOptions
	onFinal  func()
	opened   chan struct{}
	openOnce sync.Once
	flushed  chan struct{}
	once     sync.Once
}

func (r *flushingLiveRec) OpenRecognition(_ context.Context, opts cascaded.RecognitionOptions, onFinal func()) (cascaded.Recognition, error) {
	r.mu.Lock()
	r.opts = opts
	r.onFinal = onFinal
	r.mu.Unlock()
	r.openOnce.Do(func() { close(r.opened) })
	return r, nil
}

func (*flushingLiveRec) SendPCM(context.Context, []byte) error { return nil }

func (r *flushingLiveRec) Flush(context.Context) error {
	r.mu.Lock()
	complete := r.opts.Complete
	r.mu.Unlock()
	if complete != nil {
		complete("Licht aus")
	}
	r.once.Do(func() { close(r.flushed) })
	return nil
}

func (*flushingLiveRec) Finish(context.Context) (string, error) {
	return "Licht aus im Wohnzimmer", nil
}
func (*flushingLiveRec) Close() error { return nil }

// wakeTranscriberStub only makes a verifier; StripWake recognises nothing.
type wakeTranscriberStub struct{}

func (*wakeTranscriberStub) Transcribe(context.Context, []byte, stt.TranscribeOpts) (*stt.Result, error) {
	return nil, errors.New("not asked")
}
