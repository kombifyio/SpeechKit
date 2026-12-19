//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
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
