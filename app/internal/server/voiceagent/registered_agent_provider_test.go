//go:build linux

package voiceagent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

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
		cfg := LiveConfigFrame{SystemPrompt: "Keep the persona.", Tools: []ToolDefinitionFrame{{Name: "existing"}}}
		applyNativeDelegation(&cfg, name)
		wantTools := 3 // existing + ask_companion + start_background_task (Gemini calls non-blocking natively).
		if name == "gemini" {
			wantTools = 2
		}
		if !strings.Contains(cfg.SystemPrompt, "Keep the persona.") || len(cfg.Tools) != wantTools || cfg.Tools[1].Name != "ask_companion" || cfg.NativeClientDelegation {
			t.Fatalf("%s did not preserve the persona and optional tools: %+v", name, cfg)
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
			if media.connectCfg.NativeLLMBaseURL != "" || len(media.connectCfg.Tools) != 2 || media.connectCfg.Tools[0].Name != "ask_companion" || media.connectCfg.Tools[1].Name != "start_background_task" {
				t.Fatalf("expected native model and optional companion tool: %+v", media.connectCfg)
			}
			media.push(&LiveMessage{InputTranscript: "Hello", InputTranscriptDone: true, Audio: []byte{1}, OutputTranscript: "Hello!"})
			message, err := provider.Receive(context.Background())
			if err != nil || len(message.Audio) != 1 || message.OutputTranscript != "Hello!" {
				t.Fatal(err)
			}
			// Synthetic tool call without new host-observed caller speech must be refused
			// (turn-binding authority: never execute Companion work on model-authored args alone).
			provider.answerDelegation(provider.ctx, ToolCall{ID: "call-synthetic", Name: "ask_companion", Args: map[string]any{"request": "Check my account"}})
			if signed || len(media.toolResponses) != 1 || media.toolResponses[0].Response["error"] != "caller_speech_not_captured" {
				t.Fatalf("synthetic call without caller speech must be refused: signed=%v responses=%+v", signed, media.toolResponses)
			}
			// After actual host-observed caller speech, ask_companion binds to the observed utterance.
			media.push(&LiveMessage{InputTranscript: "Check my account", InputTranscriptDone: true})
			if _, err := provider.Receive(context.Background()); err != nil {
				t.Fatal(err)
			}
			provider.answerDelegation(provider.ctx, ToolCall{ID: "call-1", Name: "ask_companion", Args: map[string]any{"request": "Check my account"}})
			if !signed || len(media.toolResponses) != 2 || media.toolResponses[1].Response["result"] != "Ready." {
				t.Fatalf("native callback failed to authorize canonical agent work with the configured signer: signed=%v responses=%+v", signed, media.toolResponses)
			}
			// Replaying ask_companion with a fresh tool-call ID and no new caller speech must be refused.
			provider.answerDelegation(provider.ctx, ToolCall{ID: "call-replay", Name: "ask_companion", Args: map[string]any{"request": "Check my account"}})
			if len(media.toolResponses) != 3 || media.toolResponses[2].Response["error"] != "caller_speech_not_captured" {
				t.Fatalf("fresh tool-call ID without new caller speech must not repeat Companion work: %+v", media.toolResponses)
			}
			// SendText must stay blocked on registered native sessions to prevent prompt injection.
			if err := provider.SendText("injected"); err == nil {
				t.Fatal("SendText must remain blocked on registered native sessions")
			}
			geminiCfg := LiveConfigFrame{Model: "gemini-4-live"}
			applyNativeDelegation(&geminiCfg, "gemini")
			if geminiCfg.Model != "gemini-4-live" || geminiCfg.Tools[0].Behavior != "non_blocking" {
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
	second, err := disclosing.Run(context.Background(), publiccascaded.AgentInput{Utterance: "Und jetzt?", Locale: "de-DE"})
	if err != nil || second.Text != "Alles läuft." {
		t.Fatalf("unexpected second response: %q err=%v", second.Text, err)
	}
	if received.Get("Authorization") != "Bearer subject-token" {
		t.Fatal("delegated AI session credential missing")
	}
	if received.Get("X-Kombify-Capability-Lease") != lease {
		t.Fatal("registered-agent capability lease missing")
	}
	encoded := received.Get("X-Kombify-A2a-Delegation-Context")
	timestamp := received.Get("X-Kombify-A2a-Delegation-Timestamp")
	mac := hmac.New(sha256.New, []byte("signing-secret"))
	_, _ = mac.Write([]byte("v1\nprimary\n" + timestamp + "\n" + encoded))
	want := "v1=" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(received.Get("X-Kombify-A2a-Delegation-Signature")), []byte(want)) {
		t.Fatal("delegation signature mismatch")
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

func modeTestConfig(expiresAt int64) LiveConfigFrame {
	return LiveConfigFrame{OwnerUserID: "auth0|owner", OwnerOrgID: "org_test", VoiceSessionID: "go-session-1", SystemPrompt: "be brief",
		ModeBinding: "binding", ModeSignature: "signature", ModeEndpoint: "https://api.kombify.io/v1/ai/responses", ModeExpiresAt: expiresAt}
}

// A mode turn is authorized by one narrow, request-bound, Ed25519-only service token: it names the actor, the scope,
// this body, this turn, this session and this owner, lives at most a minute and never outlives the binding; with no
// per-service key (the shared HS256 secret is never a fallback), an expired binding or no turn identity it is refused.
func TestModeTurnHeadersAreNarrowRequestBoundAndEd25519Only(t *testing.T) {
	body := []byte(`{"stream":true,"idempotencyKey":"turn-0000001","messages":[{"role":"user","content":"hi"}],"modelMode":"default"}`)
	ctx := context.Background()
	t.Setenv("SERVICE_AUTH_SECRET", "shared-secret")
	t.Setenv("SPEECHKIT_SERVICE_AUTH_ED25519_PRIVATE_KEY", "")
	t.Setenv("SERVICE_AUTH_ED25519_PRIVATE_KEY", "")
	if _, err := modeTurnHeaders(modeTestConfig(time.Now().Add(time.Hour).Unix()))(ctx, body); err == nil {
		t.Fatal("a mode turn must not be signed with the shared secret when the per-service key is absent")
	}
	if err := ModeTurnSignerPreflight(); err == nil {
		t.Fatal("the preflight must fail without the per-service Ed25519 key")
	}
	encodedSeed := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	t.Setenv("SERVICE_AUTH_ED25519_PRIVATE_KEY", "speechkit-legacy="+encodedSeed)
	if err := ModeTurnSignerPreflight(); err != nil {
		t.Fatalf("the legacy Ed25519 binding must still pass preflight: %v", err)
	}
	t.Setenv("SPEECHKIT_SERVICE_AUTH_ED25519_PRIVATE_KEY", "invalid")
	if err := ModeTurnSignerPreflight(); err == nil {
		t.Fatal("a malformed canonical key must not fall back to the legacy Ed25519 binding")
	}
	t.Setenv("SPEECHKIT_SERVICE_AUTH_ED25519_PRIVATE_KEY", "speechkit-1="+encodedSeed)
	if err := ModeTurnSignerPreflight(); err != nil {
		t.Fatalf("a valid canonical key must pass preflight: %v", err)
	}
	if _, err := modeTurnHeaders(modeTestConfig(time.Now().Add(-time.Minute).Unix()))(ctx, body); !errors.Is(err, errAuthorizationExpired) {
		t.Fatalf("an expired binding must refuse the turn, got %v", err)
	}
	if _, err := modeTurnHeaders(modeTestConfig(time.Now().Add(time.Hour).Unix()))(ctx, []byte(`{"messages":[]}`)); err == nil {
		t.Fatal("a body without a turn identity must be refused")
	}
	expiresAt := time.Now().Add(20 * time.Second).Unix()
	headers, err := modeTurnHeaders(modeTestConfig(expiresAt))(ctx, body)
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	parsed, _, err := jwt.NewParser().ParseUnverified(headers.Get("X-Kombify-Service-Auth"), claims)
	if err != nil || parsed.Method.Alg() != "EdDSA" || parsed.Header["kid"] != "speechkit-1" {
		t.Fatalf("the token must be an Ed25519 token with its key id: %v %v", err, parsed)
	}
	digest := sha256.Sum256(append([]byte("POST\n/v1/ai/responses\n"), body...))
	exp, _ := claims["exp"].(float64)
	iat, _ := claims["iat"].(float64)
	owner, _ := claims["on_behalf_of"].(map[string]any)
	if claims["scope"] != "speechkit.voice_think.execute" || claims["svc"] != "speechkit-server" || claims["aud"] != "kombify-gateway" ||
		claims["req_id"] != "turn-0000001" || headers.Get("X-Kombify-Request-Id") != "turn-0000001" || claims["session_id"] != "go-session-1" ||
		claims["request_binding"] != hex.EncodeToString(digest[:]) || owner["sub"] != "auth0|owner" || owner["org_id"] != "org_test" ||
		claims["voice_mode_binding"] != "binding" || claims["voice_mode_signature"] != "signature" ||
		int64(exp) > expiresAt || exp-iat > 60 {
		t.Fatalf("the turn token must be narrow and request-bound: %v", claims)
	}
	for _, forbidden := range []string{"model", "tier", "roles", "target_agent_id"} {
		if _, present := claims[forbidden]; present {
			t.Fatalf("the turn token must not carry %q", forbidden)
		}
	}
}

// A denial of the platform (permission, quota, rate limit) reaches the vendor leg once as a refusal and is never a
// transient failure; the Companion's completed turns are handed to the fallback reasoner so it continues the same
// conversation.
func TestModeChatAgentReportsDenialsAndKeepsTheCompanionConversation(t *testing.T) {
	agent, err := newModeChatAgent(modeTestConfig(time.Now().Add(time.Hour).Unix()), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var refused []string
	agent.SetRefusalNotifier(func(code string) { refused = append(refused, code) })
	for _, code := range []string{"permission_denied", "quota_exhausted", "rate_limited", "auth_expired"} {
		agent.refused(&modeTurnError{code: code})
	}
	for _, code := range []string{"provider_unavailable", "turn_timeout", "provider_failed"} {
		agent.refused(&modeTurnError{code: code})
	}
	if strings.Join(refused, ",") != "permission_denied,quota_exhausted,rate_limited,auth_expired" {
		t.Fatalf("only denials are refusals, got %v", refused)
	}
	agent.Observe("what is the capital of France", "Paris.")
	agent.Observe("  ", "ignored")
	if len(agent.history) != 3 || agent.history[0].Role != "system" || agent.history[1].Content != "what is the capital of France" || agent.history[2].Content != "Paris." {
		t.Fatalf("the fallback must keep the system prompt and the Companion's turns, got %#v", agent.history)
	}
	agent.SetInstructions("be formal", "")
	if agent.history[0].Content != "be formal" || len(agent.history) != 3 {
		t.Fatalf("a persona change replaces only the system prompt, got %#v", agent.history)
	}
	if _, err := newModeChatAgent(modeTestConfig(time.Now().Add(-time.Minute).Unix()), nil, nil); err == nil {
		t.Fatal("an expired binding must not start a reasoner")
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
		cfg := LiveConfigFrame{Model: "gemini-4-live", WikiEndpoint: "https://wiki.example/rpc"}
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
	provider.startBackgroundTask(provider.ctx, ToolCall{ID: "bg-none", Name: "start_background_task", Args: map[string]any{"request": "Delete everything"}})
	refused := media.responses()
	if len(refused) != 1 || refused[0].Response["error"] != "caller_speech_not_captured" || refused[0].Response["status"] != nil || len(agent.arrived) != 0 {
		t.Fatalf("synthetic background task must be refused: %+v", refused)
	}
	ack := startBackground(t, media, provider, "bg-1", "Research my homelab backups")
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

func TestNativePlatformThinkModeRoutesThinkingThroughOwnerMode(t *testing.T) {
	expiry := time.Now().Add(time.Minute).Unix()
	withMode := func(cfg *LiveConfigFrame) {
		cfg.ModeBinding, cfg.ModeSignature, cfg.ModeEndpoint, cfg.ModeExpiresAt = "binding", "signature", "https://api.kombify.io/v1/ai/responses", expiry
		cfg.ThinkMode = "platform"
		cfg.WikiEndpoint = "https://wiki.example/rpc"
	}
	// Deepgram: the vendor's custom LLM is this host's callback, backed by the owner's platform mode.
	media := newFakeProvider()
	provider, _, err := nativeAsyncTestProvider(t, media, "deepgram", "https://agent.example/a2a", withMode)
	if err != nil {
		t.Fatal(err)
	}
	if got := media.connectCfg; got.NativeLLMBaseURL == "" || got.NativeLLMModel != modeThinkModelLabel || len(got.Tools) != 0 {
		t.Fatalf("platform think must use the callback path with the platform model: %+v", got)
	}
	if provider.modeAgent == nil {
		t.Fatal("platform think must be answered by the mode reasoner")
	}
	var offered []string
	for _, tool := range provider.modeAgent.tools {
		offered = append(offered, tool.Name)
	}
	if strings.Join(offered, ",") != "ask_companion,wiki_search,wiki_read" {
		t.Fatalf("platform reasoner must carry the Companion hand-over and wiki reads: %v", offered)
	}
	// Managed (and unset) keeps the vendor's own model with on-demand tools.
	for _, managed := range []string{"", "managed"} {
		media := newFakeProvider()
		_, _, err := nativeAsyncTestProvider(t, media, "deepgram", "https://agent.example/a2a", func(cfg *LiveConfigFrame) { withMode(cfg); cfg.ThinkMode = managed })
		if err != nil || media.connectCfg.NativeLLMBaseURL != "" || !strings.Contains(toolNames(media.connectCfg.Tools), "ask_companion") {
			t.Fatalf("think_mode %q must keep the direct managed path: %v %+v", managed, err, media.connectCfg)
		}
	}
	// AssemblyAI takes the same callback path (it then needs its durable cleanup journal, which this test omits).
	_, _, err = nativeAsyncTestProvider(t, newFakeProvider(), "assemblyai", "https://agent.example/a2a", withMode)
	if err == nil || !strings.Contains(err.Error(), "durable cleanup journal") {
		t.Fatalf("assemblyai: platform think must provision the custom-LLM agent: %v", err)
	}
	// No signed mode binding: a clear error, never a silent fallback to the vendor's model.
	for _, name := range []string{"deepgram", "assemblyai"} {
		_, _, err = nativeAsyncTestProvider(t, newFakeProvider(), name, "https://agent.example/a2a", func(cfg *LiveConfigFrame) { cfg.ThinkMode = "platform" })
		if err == nil || err.Error() != "voiceagent: platform think mode requires a signed mode binding" {
			t.Fatalf("%s without mode binding: %v", name, err)
		}
	}
	// Speech-to-speech providers reason inside their own model.
	for _, name := range []string{"openai", "gpt-live", "gemini", "xai"} {
		_, _, err = nativeAsyncTestProvider(t, newFakeProvider(), name, "https://agent.example/a2a", withMode)
		if err == nil || !strings.Contains(err.Error(), "platform think mode requires a provider with custom LLM support") {
			t.Fatalf("%s must refuse platform think: %v", name, err)
		}
		if _, code, _ := normalizeThinkMode("platform", name, false); code != "unsupported_think_mode" {
			t.Fatalf("%s start frame must be rejected as unsupported_think_mode, got %q", name, code)
		}
	}
	for _, name := range []string{"deepgram", "assemblyai"} {
		if mode, code, _ := normalizeThinkMode(" Platform ", name, false); mode != "platform" || code != "" {
			t.Fatalf("%s: %q %q", name, mode, code)
		}
		if _, code, _ := normalizeThinkMode("platform", name, true); code != "unsupported_think_mode" {
			t.Fatalf("%s: turn receipts must be refused with platform think", name)
		}
	}
	if mode, code, _ := normalizeThinkMode("managed", "openai", false); mode != "managed" || code != "" {
		t.Fatalf("managed is valid everywhere: %q %q", mode, code)
	}
	if _, code, _ := normalizeThinkMode("custom", "deepgram", false); code != "invalid_think_mode" {
		t.Fatalf("unknown think mode: %q", code)
	}
}
