//go:build linux

package voiceagent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	publiccascaded "github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

func TestReceiptCompletionRequiresExplicitBoundTerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		completed      bool
	}{
		{"text alone", `{"result":{"parts":[{"kind":"text","text":"answer"}]}}`, false},
		{"foreign id", `{"id":"other","result":{"status":{"state":"completed"},"parts":[{"kind":"text","text":"answer"}]}}`, false},
		{"terminal on bound response", `{"result":{"status":{"state":"completed"},"parts":[{"kind":"text","text":"answer"}]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+tc.response+"\n\n")
			}))
			defer s.Close()
			agent, err := a2a.New(a2a.Config{Endpoint: s.URL, TargetAgentID: "agent-1", SessionID: "conversation-1"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = agent.StreamTurn(context.Background(), publiccascaded.AgentInput{Utterance: "hello"}, "voice-1:1", func(string) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if got := agent.VerifiedCompletion("voice-1:1"); got != tc.completed {
				t.Fatalf("completion=%v, want %v", got, tc.completed)
			}
			if agent.VerifiedCompletion("voice-1:2") {
				t.Fatal("completion leaked across turns")
			}
		})
	}
}

// Sensitive boundary: only an operator-supplied signer admits native media
// and authorizes the resulting canonical agent request.
func TestVoiceAgentNativeSignerRequiredBeforeProviderConnect(t *testing.T) {
	for _, name := range []string{"openai", "gemini", "deepgram", "xai", "assemblyai"} {
		if !delegatedNativeProvider(name) {
			t.Fatalf("native provider %q is unavailable for on-demand delegation", name)
		}
		cfg := LiveConfigFrame{SystemPrompt: "Keep the persona.", AgentTargetID: "kombify-ai", AgentEndpoint: "https://gateway.example/v1/agents", Tools: []ToolDefinitionFrame{{Name: "existing"}}}
		applyNativeDelegation(&cfg, name)
		wantTools := 6 // existing + ask_companion + voice_timer + voice_media + save_dialogue_summary + start_background_task (Gemini calls non-blocking natively).
		if name == "gemini" {
			wantTools = 5
		}
		if !strings.Contains(cfg.SystemPrompt, "Keep the persona.") || len(cfg.Tools) != wantTools || cfg.Tools[1].Name != "ask_companion" || cfg.NativeClientDelegation {
			t.Fatalf("%s did not preserve the persona and optional tools: %+v", name, cfg)
		}
		unboundCfg := LiveConfigFrame{SystemPrompt: "Keep the persona.", Tools: []ToolDefinitionFrame{{Name: "existing"}}}
		applyNativeDelegation(&unboundCfg, name)
		if len(unboundCfg.Tools) != wantTools-1 {
			t.Fatalf("%s must not advertise save_dialogue_summary without a bound Companion persistence destination: %+v", name, unboundCfg.Tools)
		}
	}
	for _, mode := range []string{"absent", "empty", "configured"} {
		t.Run(mode, func(t *testing.T) {
			signed := false
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mac := hmac.New(sha256.New, []byte("operator-secret"))
				_, _ = mac.Write([]byte("v1\nprimary\n" + r.Header.Get("X-Kombify-A2a-Delegation-Timestamp") + "\n" + r.Header.Get("X-Kombify-A2a-Delegation-Context")))
				signed = hmac.Equal([]byte(r.Header.Get("X-Kombify-A2a-Delegation-Signature")), []byte("v1="+base64.RawURLEncoding.EncodeToString(mac.Sum(nil))))
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"parts":[{"kind":"text","text":"Ready."}]}}`)
			}))
			defer upstream.Close()
			var signer func() string
			switch mode {
			case "empty":
				signer = func() string { return " " }
			case "configured":
				signer = func() string { return "operator-secret" }
			}
			media := newFakeProvider()
			provider := &registeredNativeProvider{LiveProviderAdapter: media, sessions: newNativeVoiceSessions("https://voice.example/v1", nil, "", signer, func(_ context.Context, cfg LiveConfigFrame) (NativeVoiceConsent, error) {
				return cfg.NativeConsent, nil
			}, nil), provider: "deepgram"}
			defer func() { _ = provider.Close() }()
			expiry := time.Now().Add(time.Minute).Unix()
			cfg := LiveConfigFrame{AgentTargetID: "registered-agent", AgentEndpoint: upstream.URL, CapabilityLease: boundTestToken(expiry), OboSubjectToken: boundTestToken(expiry), CredentialExpiresAt: expiry, VoiceSessionID: "native-session", AISessionID: "durable-thread", OwnerUserID: "owner", Locale: "en"}
			cfg.NativeConsent = NativeVoiceConsent{Verified: true, CloudProcessing: true, ExpiresAt: expiry}
			err := provider.Connect(context.Background(), cfg)
			if mode != "configured" {
				if err == nil || media.connectCfg != nil || signed {
					t.Fatal("missing operator signer admitted native media or agent work")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if media.connectCfg.NativeLLMBaseURL != "" || len(media.connectCfg.Tools) != 5 ||
				media.connectCfg.Tools[0].Name != "ask_companion" ||
				media.connectCfg.Tools[1].Name != "voice_timer" ||
				media.connectCfg.Tools[2].Name != "voice_media" ||
				media.connectCfg.Tools[3].Name != "save_dialogue_summary" ||
				media.connectCfg.Tools[4].Name != "start_background_task" {
				t.Fatalf("expected native model and built-in/companion tools: %+v", media.connectCfg)
			}
			media.push(&LiveMessage{InputTranscript: "Hello", InputTranscriptDone: true, Audio: []byte{1}, OutputTranscript: "Hello!"})
			message, err := provider.Receive(context.Background())
			if err != nil || len(message.Audio) != 1 || message.OutputTranscript != "Hello!" {
				t.Fatal(err)
			}
			// Synthetic tool call without new host-observed caller speech must be refused
			// (turn-binding authority: never execute Companion work on model-authored args alone).
			provider.speechCall(ToolCall{ID: "call-synthetic", Name: "ask_companion", Args: map[string]any{"request": "Check my account"}}, provider.heardEpoch).run()
			if signed || len(media.toolResponses) != 1 || media.toolResponses[0].Response["error"] != "caller_speech_not_captured" {
				t.Fatalf("synthetic call without caller speech must be refused: signed=%v responses=%+v", signed, media.toolResponses)
			}
			// After actual host-observed caller speech, ask_companion binds to the observed utterance.
			media.push(&LiveMessage{InputTranscript: "Check my account", InputTranscriptDone: true})
			if _, err := provider.Receive(context.Background()); err != nil {
				t.Fatal(err)
			}
			provider.speechCall(ToolCall{ID: "call-1", Name: "ask_companion", Args: map[string]any{"request": "Check my account"}}, provider.heardEpoch).run()
			if !signed || len(media.toolResponses) != 2 || media.toolResponses[1].Response["result"] != "Ready." {
				t.Fatalf("native callback failed to authorize canonical agent work with the configured signer: signed=%v responses=%+v", signed, media.toolResponses)
			}
			// Replaying ask_companion with a fresh tool-call ID and no new caller speech must be refused.
			provider.speechCall(ToolCall{ID: "call-replay", Name: "ask_companion", Args: map[string]any{"request": "Check my account"}}, provider.heardEpoch).run()
			if len(media.toolResponses) != 3 || media.toolResponses[2].Response["error"] != "caller_speech_not_captured" {
				t.Fatalf("fresh tool-call ID without new caller speech must not repeat Companion work: %+v", media.toolResponses)
			}
			// SendText must stay blocked on registered native sessions to prevent prompt injection.
			if err := provider.SendText("injected"); err == nil {
				t.Fatal("SendText must remain blocked on registered native sessions")
			}
			geminiCfg := LiveConfigFrame{Model: "gemini-live-1"}
			applyNativeDelegation(&geminiCfg, "gemini")
			if geminiCfg.Model != "gemini-live-1" || geminiCfg.Tools[0].Behavior != "non_blocking" {
				t.Fatalf("gemini live configuration: %+v", geminiCfg)
			}
		})
	}
}

func TestRegisteredAgentHeadersBindTurnWithoutDisclosure(t *testing.T) {
	leasePayload, _ := json.Marshal(map[string]any{"capabilities": []string{"agent.conversation"}, "exp": time.Now().Add(time.Minute).Unix()})
	lease := "header." + base64.RawURLEncoding.EncodeToString(leasePayload) + ".signature"
	var received http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Header.Clone()
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"parts":[{"kind":"text","text":"Alles läuft."}]}}`)
	}))
	defer server.Close()
	agent, err := a2a.New(a2a.Config{
		Endpoint:      server.URL,
		TargetAgentID: "kombify-ai",
		SessionID:     "thread-1",
		Headers: registeredAgentHeaders(LiveConfigFrame{
			AgentTargetID: "kombify-ai", AgentEndpoint: server.URL, CapabilityLease: lease,
			OwnerUserID: "owner", OwnerOrgID: "org", OwnerPlan: "pro", OboSubjectToken: "subject-token",
			CredentialExpiresAt: time.Now().Add(time.Minute).Unix(),
		}, "signing-secret"),
	})
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	disclosing := &companionTurnAgent{inner: agent}
	first, err := disclosing.Run(context.Background(), publiccascaded.AgentInput{Utterance: "Status?", Locale: "de-DE"})
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if first.Text != "Alles läuft." {
		t.Fatalf("unexpected first response: %q", first.Text)
	}
	firstParent := propagation.TraceContext{}.Extract(context.Background(), propagation.HeaderCarrier(received))
	if !trace.SpanContextFromContext(firstParent).IsValid() {
		t.Fatal("voice turn without upstream context must start a valid trace")
	}
	const parent = "00-0123456789abcdef0123456789abcdef-1234567890abcdef-00"
	ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": parent})
	second, err := disclosing.Run(ctx, publiccascaded.AgentInput{Utterance: "Und jetzt?", Locale: "de-DE"})
	if err != nil || second.Text != "Alles läuft." {
		t.Fatalf("unexpected second response: %q err=%v", second.Text, err)
	}
	if received.Get("Authorization") != "Bearer subject-token" {
		t.Fatal("delegated AI session credential missing")
	}
	if received.Get("X-Kombify-Capability-Lease") != lease {
		t.Fatal("registered-agent capability lease missing")
	}
	if received.Get("traceparent") != parent || received.Get("X-Kombify-Trace-Id") != parent[3:35] ||
		received.Get("X-Kombify-Run-Id") == "" || received.Get("X-Kombify-Run-Id") == parent[3:35] {
		t.Fatal("turn did not preserve the trace independently of its run")
	}
	encoded := received.Get("X-Kombify-A2a-Delegation-Context")
	timestamp := received.Get("X-Kombify-A2a-Delegation-Timestamp")
	mac := hmac.New(sha256.New, []byte("signing-secret"))
	_, _ = mac.Write([]byte("v1\nprimary\n" + timestamp + "\n" + encoded))
	want := "v1=" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(received.Get("X-Kombify-A2a-Delegation-Signature")), []byte(want)) {
		t.Fatal("delegation signature mismatch")
	}
	var proof struct {
		TraceID string `json:"trace_id"`
		RunID   string `json:"run_id"`
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(raw, &proof) != nil {
		t.Fatalf("delegation context unreadable: %v", err)
	}
	// The Gateway refuses every turn whose signed trace and run differ.
	if proof.RunID == "" || proof.TraceID != proof.RunID || proof.RunID != received.Get("X-Kombify-Run-Id") {
		t.Fatal("signed proof must name one run")
	}
}

func TestRegisteredInstanceTurnCarriesOnlyCapturedRuntimeCredentials(t *testing.T) {
	expiry := time.Now().Add(time.Minute).Unix()
	leasePayload, _ := json.Marshal(map[string]any{"capabilities": []string{"agent.conversation"}, "exp": expiry})
	lease := "header." + base64.RawURLEncoding.EncodeToString(leasePayload) + ".signature"
	forwarded := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get("X-Kombify-Instance-Auth") == "v1.captured.handle" && r.Header.Get("X-Kombify-Instance-Ai-Token") == "captured-ai-token"
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"jsonrpc":"2.0","result":{"kind":"task","status":{"state":"completed"},"artifacts":[{"name":"run_task","parts":[{"kind":"data","data":{"text":"Owned instance answered."}}]}]}}`+"\n\n")
	}))
	defer upstream.Close()
	agent, err := a2a.New(a2a.Config{Endpoint: upstream.URL, TargetAgentID: "instance:owned-uuid", SessionID: "current-chat",
		Headers: registeredAgentHeaders(LiveConfigFrame{AgentTargetID: "instance:owned-uuid", AgentEndpoint: upstream.URL, AgentInstanceAuth: "v1.captured.handle",
			CapabilityLease: lease, OboSubjectToken: "captured-ai-token", CredentialExpiresAt: expiry, OwnerUserID: "owner", OwnerOrgID: "org"}, "operator-secret")})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := agent.Run(context.Background(), publiccascaded.AgentInput{Utterance: "Answer in this instance"})
	if err != nil || answer.Text != "Owned instance answered." || !forwarded {
		t.Fatal("Captured instance handoff failed", err, answer.Text, forwarded)
	}
}

// A renewal the Gateway re-issued reaches the next turn of the running conversation: the turn presents the
// renewed credential and lease, never the mint snapshot, and keeps the same agent and session.
func TestRegisteredAgentTurnPresentsRenewedDelegation(t *testing.T) {
	now := time.Now()
	firstLease, renewedLease := boundTestToken(now.Add(time.Minute).Unix()), boundTestToken(now.Add(time.Hour).Unix())
	var received []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = append(received, r.Header.Clone())
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"parts":[{"kind":"text","text":"Ok."}]}}`)
	}))
	defer server.Close()
	first, err := newAgentDelegation(firstLease, "credential-first", now.Add(time.Minute).Unix(), "")
	if err != nil {
		t.Fatalf("first delegation: %v", err)
	}
	authority, err := wssession.NewAgentAuthority("kombify-ai", server.URL, "thread-1", first)
	if err != nil {
		t.Fatalf("authority: %v", err)
	}
	cfg := LiveConfigFrame{AgentTargetID: "kombify-ai", AgentEndpoint: server.URL, CapabilityLease: firstLease, OboSubjectToken: "credential-first",
		CredentialExpiresAt: first.CredentialExpiresAt, OwnerUserID: "owner", OwnerOrgID: "org", OwnerPlan: "pro", Agent: authority}
	agent, err := a2a.New(a2a.Config{Endpoint: server.URL, TargetAgentID: "kombify-ai", SessionID: "thread-1", Headers: registeredAgentHeaders(cfg, "signing-secret")})
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	if _, err := agent.Run(context.Background(), publiccascaded.AgentInput{Utterance: "Status?", Locale: "de-DE"}); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	renewed, err := newAgentDelegation(renewedLease, "credential-renewed", now.Add(time.Hour).Unix(), "")
	if err != nil {
		t.Fatalf("renewed delegation: %v", err)
	}
	if err := authority.Renew("kombify-ai", server.URL, "thread-1", renewed); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if expiry, err := cfg.registeredExpiry(); err != nil || expiry.Unix() != renewed.ExpiresAt {
		t.Fatalf("the session deadline did not follow the renewal: %v %v", expiry, err)
	}
	if _, err := agent.Run(context.Background(), publiccascaded.AgentInput{Utterance: "Und jetzt?", Locale: "de-DE"}); err != nil {
		t.Fatalf("renewed turn: %v", err)
	}
	if len(received) != 2 || received[0].Get("Authorization") != "Bearer credential-first" || received[0].Get("X-Kombify-Capability-Lease") != firstLease ||
		received[1].Get("Authorization") != "Bearer credential-renewed" || received[1].Get("X-Kombify-Capability-Lease") != renewedLease {
		t.Fatal("the running conversation did not switch to the renewed delegation")
	}
}

// injectingProvider is a media provider with Deepgram's native, non-interrupting agent-message queue.
type injectingProvider struct {
	*fakeProvider
	injected []string
}

func (p *injectingProvider) InjectAgentMessage(text, behavior string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.injected = append(p.injected, behavior+":"+text)
	return nil
}

// nativeAsyncTestProvider connects a registered native provider over media; mutate adjusts the signed binding.
func nativeAsyncTestProvider(t *testing.T, media LiveProviderAdapter, name, agentURL string, mutate func(*LiveConfigFrame)) (*registeredNativeProvider, LiveConfigFrame, error) {
	t.Helper()
	provider := &registeredNativeProvider{LiveProviderAdapter: media, sessions: newNativeVoiceSessions("https://voice.example/v1", nil, "", func() string { return "operator-secret" },
		func(_ context.Context, cfg LiveConfigFrame) (NativeVoiceConsent, error) {
			return cfg.NativeConsent, nil
		}, nil), provider: name}
	t.Cleanup(func() { _ = provider.Close() })
	expiry := time.Now().Add(time.Minute).Unix()
	cfg := LiveConfigFrame{AgentTargetID: "registered-agent", AgentEndpoint: agentURL, CapabilityLease: boundTestToken(expiry), OboSubjectToken: "obo-token",
		CredentialExpiresAt: expiry, VoiceSessionID: "native-async-session", AISessionID: "durable-thread", OwnerUserID: "owner", Locale: "en", DefaultSpaceSlug: "ops"}
	cfg.NativeConsent = NativeVoiceConsent{Verified: true, CloudProcessing: true, RecordingAllowed: true, RecordingUpdatedAt: "2026-01-01T00:00:00Z", ExpiresAt: expiry}
	if mutate != nil {
		mutate(&cfg)
	}
	return provider, cfg, provider.Connect(context.Background(), cfg)
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (p *fakeProvider) responses() []ToolResponseFrame {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ToolResponseFrame(nil), p.toolResponses...)
}

func (p *fakeProvider) texts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sentText...)
}

func receiveOne(t *testing.T, provider *registeredNativeProvider) *LiveMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	message, err := provider.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func TestNativeDelegationOffersFastWikiToolsWithoutBlockingGemini(t *testing.T) {
	for _, name := range []string{"openai", "gpt-live", "xai", "deepgram", "assemblyai", "gemini"} {
		cfg := LiveConfigFrame{Model: "gemini-live-1", WikiEndpoint: "https://wiki.example/rpc"}
		applyNativeDelegation(&cfg, name)
		tools := map[string]ToolDefinitionFrame{}
		for _, tool := range cfg.Tools {
			tools[tool.Name] = tool
		}
		for _, want := range []string{"ask_companion", "wiki_search", "wiki_read"} {
			if _, ok := tools[want]; !ok {
				t.Fatalf("%s lacks %s: %+v", name, want, cfg.Tools)
			}
		}
		_, background := tools["start_background_task"]
		if background == (name == "gemini") {
			t.Fatalf("%s start_background_task offered=%v (Gemini calls non-blocking natively, the others need it)", name, background)
		}
		for _, tool := range cfg.Tools {
			if name == "gemini" && tool.Behavior == "blocking" {
				t.Fatalf("gemini extended thinking rejects blocking tools, got %s=%q", tool.Name, tool.Behavior)
			}
		}
		if tools["wiki_search"].ParametersJSONSchema["required"].([]string)[0] != "query" || tools["wiki_read"].ParametersJSONSchema["required"].([]string)[0] != "pageSlug" {
			t.Fatalf("%s wiki tool schemas: %+v", name, tools)
		}
	}
	without := LiveConfigFrame{}
	applyNativeDelegation(&without, "openai")
	for _, tool := range without.Tools {
		if strings.HasPrefix(tool.Name, "wiki_") {
			t.Fatalf("wiki tools offered without a wiki endpoint: %+v", without.Tools)
		}
	}
}

func TestNativeWikiToolsRunDirectlyWithSignedDelegation(t *testing.T) {
	type seen struct {
		header http.Header
		path   string
		body   []byte
	}
	var mu sync.Mutex
	var requests []seen
	wiki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, seen{r.Header.Clone(), r.URL.Path, body})
		mu.Unlock()
		var op struct {
			Op       string `json:"op"`
			PageSlug string `json:"pageSlug"`
		}
		_ = json.Unmarshal(body, &op)
		switch {
		case op.PageSlug == "missing":
			w.WriteHeader(http.StatusNotFound)
		case op.PageSlug == "big":
			_, _ = io.WriteString(w, strings.Repeat("x", 20<<10))
		case op.Op == "wiki_read":
			_, _ = io.WriteString(w, `{"page":{"slug":"setup","markdown":"Hello"}}`)
		default:
			_, _ = io.WriteString(w, `{"results":[{"slug":"setup","title":"Setup"}]}`)
		}
	}))
	defer wiki.Close()
	agentCalls := 0
	agent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { mu.Lock(); agentCalls++; mu.Unlock() }))
	defer agent.Close()
	for _, name := range []string{"openai", "gemini"} {
		mu.Lock()
		requests = nil
		mu.Unlock()
		media := newFakeProvider()
		provider, cfg, err := nativeAsyncTestProvider(t, media, name, agent.URL, func(cfg *LiveConfigFrame) { cfg.WikiEndpoint = wiki.URL + "/wiki/rpc" })
		if err != nil {
			t.Fatal(err)
		}
		if names := toolNames(media.connectCfg.Tools); !strings.Contains(names, "wiki_search") || !strings.Contains(names, "wiki_read") {
			t.Fatalf("%s: wiki tools not offered: %s", name, names)
		}
		call := func(id, tool string, args map[string]any) ToolResponseFrame {
			media.push(&LiveMessage{ToolCalls: []ToolCall{{ID: id, Name: tool, Args: args}}})
			media.push(&LiveMessage{Audio: []byte{1}})
			if message := receiveOne(t, provider); len(message.Audio) != 1 || len(message.ToolCalls) != 0 {
				t.Fatalf("tool call leaked to the client: %+v", message)
			}
			waitFor(t, id, func() bool {
				for _, response := range media.responses() {
					if response.ID == id {
						return true
					}
				}
				return false
			})
			for _, response := range media.responses() {
				if response.ID == id {
					return response
				}
			}
			return ToolResponseFrame{}
		}
		search := call("w-search", "wiki_search", map[string]any{"query": " homelab ", "limit": float64(99)})
		if search.Response["results"] == nil || search.Response["error"] != nil {
			t.Fatalf("%s search response: %+v", name, search.Response)
		}
		if (name == "gemini") != (search.Scheduling == "when_idle") {
			t.Fatalf("%s scheduling %q: only Gemini reintroduces results when idle", name, search.Scheduling)
		}
		mu.Lock()
		first := requests[0]
		mu.Unlock()
		if first.path != "/wiki/rpc" || string(first.body) != `{"limit":10,"op":"wiki_search","query":"homelab"}` {
			t.Fatalf("%s search request %s %s", name, first.path, first.body)
		}
		if first.header.Get("Authorization") != "Bearer obo-token" || first.header.Get("X-Kombify-Capability-Lease") != cfg.CapabilityLease {
			t.Fatalf("%s wiki read lacks the session delegation: %v", name, first.header)
		}
		encoded, timestamp := first.header.Get("X-Kombify-A2a-Delegation-Context"), first.header.Get("X-Kombify-A2a-Delegation-Timestamp")
		mac := hmac.New(sha256.New, []byte("operator-secret"))
		_, _ = mac.Write([]byte("v1\nprimary\n" + timestamp + "\n" + encoded))
		if first.header.Get("X-Kombify-A2a-Delegation-Signature") != "v1="+base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) {
			t.Fatalf("%s wiki read delegation signature mismatch", name)
		}
		payload, _ := base64.RawURLEncoding.DecodeString(encoded)
		var delegation struct {
			Binding string `json:"request_binding"`
		}
		_ = json.Unmarshal(payload, &delegation)
		digest := sha256.Sum256([]byte("POST\n/wiki/rpc\n" + string(first.body)))
		if delegation.Binding != base64.RawURLEncoding.EncodeToString(digest[:]) {
			t.Fatalf("%s delegation is not bound to the wiki request", name)
		}
		read := call("w-read", "wiki_read", map[string]any{"pageSlug": "setup"})
		if read.Response["page"] == nil {
			t.Fatalf("%s read response: %+v", name, read.Response)
		}
		mu.Lock()
		second := requests[1]
		mu.Unlock()
		if string(second.body) != `{"op":"wiki_read","pageSlug":"setup","spaceSlug":"ops"}` {
			t.Fatalf("%s read must default to the session's space: %s", name, second.body)
		}
		if missing := call("w-missing", "wiki_read", map[string]any{"pageSlug": "missing"}); missing.Response["error"] != "wiki_not_found" {
			t.Fatalf("%s missing page: %+v", name, missing.Response)
		}
		big := call("w-big", "wiki_read", map[string]any{"pageSlug": "big"})
		if text, _ := big.Response["result"].(string); len(text) != 8<<10 || big.Response["truncated"] != true {
			t.Fatalf("%s oversized answer must be bounded to 8 KB: %d %v", name, len(text), big.Response["truncated"])
		}
		mu.Lock()
		before := len(requests)
		mu.Unlock()
		if invalid := call("w-invalid", "wiki_search", map[string]any{"query": "  "}); invalid.Response["error"] != "wiki_arguments_invalid" {
			t.Fatalf("%s invalid arguments: %+v", name, invalid.Response)
		}
		mu.Lock()
		after, agentTotal := len(requests), agentCalls
		mu.Unlock()
		if after != before || agentTotal != 0 {
			t.Fatalf("%s invalid arguments reached a server, or a Companion turn ran (wiki %d->%d, agent %d)", name, before, after, agentTotal)
		}
	}
}

func toolNames(tools []ToolDefinitionFrame) string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return strings.Join(names, ",")
}

// companionServer answers every Companion turn "Ready." once released; it reports each request's arrival and abort.
type companionServer struct {
	*httptest.Server
	release  chan struct{}
	arrived  chan struct{}
	canceled chan struct{}
}

func newCompanionServer() *companionServer {
	c := &companionServer{release: make(chan struct{}), arrived: make(chan struct{}, 8), canceled: make(chan struct{}, 8)}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // The server detects an aborted client only after the body was read.
		c.arrived <- struct{}{}
		select {
		case <-c.release:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"parts":[{"kind":"text","text":"Ready."}]}}`)
		case <-r.Context().Done():
			c.canceled <- struct{}{}
		case <-time.After(10 * time.Second):
		}
	}))
	return c
}

// startBackground feeds the caller's speech and a start_background_task call through the provider.
func startBackground(t *testing.T, media *fakeProvider, provider *registeredNativeProvider, id, speech string) ToolResponseFrame {
	t.Helper()
	media.push(&LiveMessage{InputTranscript: speech, InputTranscriptDone: true})
	receiveOne(t, provider)
	media.push(&LiveMessage{ToolCalls: []ToolCall{{ID: id, Name: "start_background_task", Args: map[string]any{"request": "model-authored"}}}})
	media.push(&LiveMessage{ProviderMetadata: map[string]any{"k": "v"}})
	receiveOne(t, provider)
	var ack ToolResponseFrame
	waitFor(t, "running acknowledgement of "+id, func() bool {
		for _, response := range media.responses() {
			if response.ID == id {
				ack = response
				return true
			}
		}
		return false
	})
	return ack
}

func TestNativeBackgroundTaskAcknowledgesAtOnceAndSpeaksAtIdleBoundary(t *testing.T) {
	agent := newCompanionServer()
	defer agent.Close()
	media := newFakeProvider()
	provider, _, err := nativeAsyncTestProvider(t, media, "openai", agent.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Without caller speech the task is refused and no Companion work runs.
	provider.speechCall(ToolCall{ID: "bg-none", Name: "start_background_task", Args: map[string]any{"request": "Delete everything"}}, 0).run()
	refused := media.responses()
	if len(refused) != 1 || refused[0].Response["error"] != "caller_speech_not_captured" || refused[0].Response["status"] != nil || len(agent.arrived) != 0 {
		t.Fatalf("synthetic background task must be refused: %+v", refused)
	}
	// A tool-only response.done can overtake the final input transcript.
	media.push(&LiveMessage{ToolCalls: []ToolCall{{ID: "bg-1", Name: nativeBackgroundTool}}})
	media.push(&LiveMessage{Done: true})
	receiveOne(t, provider)
	media.push(&LiveMessage{InputTranscript: "Research my homelab backups", InputTranscriptDone: true})
	receiveOne(t, provider)
	waitFor(t, "delayed transcription acknowledgement", func() bool { return len(media.responses()) == 2 })
	ack := media.responses()[1]
	if ack.Response["status"] != "running" || ack.Response["task_id"] != "bg-1" || ack.FollowUpInstructions != "" {
		t.Fatalf("expected the immediate running acknowledgement: %+v", ack)
	}
	<-agent.arrived // The Companion turn runs on the observed utterance while the vendor stays unblocked.
	// The vendor starts speaking; the finished result must wait for the idle boundary.
	media.push(&LiveMessage{Audio: []byte{1}})
	receiveOne(t, provider)
	close(agent.release)
	waitFor(t, "queued result", func() bool { provider.bgMu.Lock(); defer provider.bgMu.Unlock(); return len(provider.pendingBg) == 1 })
	if len(media.texts()) != 0 {
		t.Fatalf("result spoken over the vendor's turn: %v", media.texts())
	}
	media.push(&LiveMessage{Done: true})
	receiveOne(t, provider)
	waitFor(t, "delivery on Done", func() bool { return len(media.texts()) == 1 })
	if text := media.texts()[0]; !strings.Contains(text, "Ready.") || !strings.Contains(text, "Background task finished") {
		t.Fatalf("unexpected delivery %q", text)
	}
	// Idle: the next result is delivered at once.
	media.push(&LiveMessage{Done: true})
	receiveOne(t, provider)
	startBackground(t, media, provider, "bg-2", "And my certificates")
	waitFor(t, "idle delivery", func() bool { return len(media.texts()) == 2 })
	// External clients still cannot inject instructions.
	if err := provider.SendText("injected"); err == nil {
		t.Fatal("SendText must remain refused")
	}
}

func TestNativeBackgroundTaskUsesDeepgramNativeQueue(t *testing.T) {
	agent := newCompanionServer()
	defer agent.Close()
	close(agent.release)
	media := &injectingProvider{fakeProvider: newFakeProvider()}
	provider, _, err := nativeAsyncTestProvider(t, media, "deepgram", agent.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	startBackground(t, media.fakeProvider, provider, "bg-dg", "Check my backups")
	waitFor(t, "InjectAgentMessage", func() bool { media.mu.Lock(); defer media.mu.Unlock(); return len(media.injected) == 1 })
	media.mu.Lock()
	defer media.mu.Unlock()
	if media.injected[0] != "queue:Ready." || len(media.sentText) != 0 {
		t.Fatalf("Deepgram must queue the raw answer natively, not as user text: %v %v", media.injected, media.sentText)
	}
}

func TestNativeBackgroundTaskIsCanceledOnClose(t *testing.T) {
	agent := newCompanionServer()
	defer agent.Close()
	media := newFakeProvider()
	provider, _, err := nativeAsyncTestProvider(t, media, "openai", agent.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	startBackground(t, media, provider, "bg-close", "Long research please")
	<-agent.arrived
	// Normal speech barge-in (CancelResponse) must NOT cancel a running parallel background task.
	if err := provider.CancelResponse(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-agent.canceled:
		t.Fatal("barge-in CancelResponse must not cancel a detached parallel background task")
	case <-time.After(50 * time.Millisecond):
	}
	if err := provider.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-agent.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel the running background task")
	}
	waitFor(t, "task cleanup", func() bool {
		provider.bgMu.Lock()
		defer provider.bgMu.Unlock()
		return len(provider.activeBgTasks) == 0
	})
	if len(media.texts()) != 0 {
		t.Fatalf("a canceled task must not speak: %v", media.texts())
	}
}

func TestStopInterruptAndAuraVoiceSanitization(t *testing.T) {
	for _, tc := range []struct {
		text, core string
		want       bool
	}{
		{"Stopp", "kubi", true},
		{"Stop!", "kubi", true},
		{"Hey Kubi, stopp bitte", "kubi", true},
		{"Abbrechen", "kombify", true},
		{"Sei still", "kubi", true},
		{"Halt, aufhören!", "kubi", true},
		{"Stopp die Musik", "kubi", false},
		{"Stopp?", "kubi", false},
		{"Danke", "kubi", false},
	} {
		if got := isStopInterruptCommand(tc.text, tc.core); got != tc.want {
			t.Fatalf("isStopInterruptCommand(%q, %q) = %v, want %v", tc.text, tc.core, got, tc.want)
		}
	}
	if got := sanitizeProviderVoice("gemini", "aura-2-thalia-en"); got != "Kore" {
		t.Fatalf("sanitizeProviderVoice(gemini, aura-2-thalia-en) = %q, want Kore", got)
	}
	if got := sanitizeProviderVoice("openai", "aura-2-thalia-en"); got != "" {
		t.Fatalf("sanitizeProviderVoice(openai, aura-2-thalia-en) = %q, want empty", got)
	}
	if got := sanitizeProviderVoice("deepgram", "aura-2-thalia-en"); got != "aura-2-thalia-en" {
		t.Fatalf("sanitizeProviderVoice(deepgram, aura-2-thalia-en) = %q, want aura-2-thalia-en", got)
	}
}

func TestRegisteredAgentProviderImplementsCancelAndPending(t *testing.T) {
	var p LiveProviderAdapter = NewRegisteredAgentProvider(CascadedDeps{}, nil)
	if _, ok := p.(LiveResponseCanceller); !ok {
		t.Fatal("RegisteredAgentProvider must implement LiveResponseCanceller")
	}
	if _, ok := p.(LivePendingResponse); !ok {
		t.Fatal("RegisteredAgentProvider must implement LivePendingResponse")
	}
}
