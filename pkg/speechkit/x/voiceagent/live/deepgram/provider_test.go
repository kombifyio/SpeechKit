package deepgram

import (
	"strings"
	"testing"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

func TestInjectAgentMessage(t *testing.T) {
	provider, frames := thinkRecoveryPeer(t)
	for _, behavior := range []string{"", "default", "queue", "interrupt"} {
		if err := provider.InjectAgentMessage("result", behavior); err != nil {
			t.Fatal(err)
		}
		frame := nextFrame(t, frames)
		want := behavior
		if want == "" {
			want = "queue"
		}
		if frame["type"] != "InjectAgentMessage" || frame["content"] != "result" || frame["behavior"] != want {
			t.Fatalf("unexpected frame: %#v", frame)
		}
	}
	if err := provider.InjectAgentMessage("result", "invalid"); err == nil {
		t.Fatal("invalid behavior accepted")
	}
	if msg, swallowed := mustParse(t, provider, map[string]any{"type": "InjectionRefused"}); !swallowed || msg != nil {
		t.Fatal("refusal was not swallowed")
	}
}

func TestDeepgramParseConversationText(t *testing.T) {
	t.Parallel()
	p := &Provider{}

	userFrame := mustMarshal(t, map[string]any{
		"type":    "ConversationText",
		"role":    "user",
		"content": "what's the weather",
	})
	msg, swallow, err := p.parseEvent(userFrame)
	if err != nil || swallow {
		t.Fatalf("user ConversationText: swallow=%v err=%v", swallow, err)
	}
	if msg.InputTranscript != "what's the weather" || !msg.InputTranscriptDone {
		t.Errorf("user transcript mismatch: %+v", msg)
	}
	if msg.EventType != live.LiveEventInputFinal || msg.ProviderMetadata["provider_event"] != "ConversationText" {
		t.Fatalf("user event metadata mismatch: %+v", msg)
	}

	agentFrame := mustMarshal(t, map[string]any{
		"type":    "ConversationText",
		"role":    "assistant",
		"content": "it is sunny",
	})
	msg, swallow, err = p.parseEvent(agentFrame)
	if err != nil || swallow {
		t.Fatalf("assistant ConversationText: swallow=%v err=%v", swallow, err)
	}
	if msg.OutputTranscript != "it is sunny" || !msg.OutputTranscriptDone || msg.Text != "it is sunny" {
		t.Errorf("assistant transcript mismatch: %+v", msg)
	}
	if msg.EventType != live.LiveEventOutputText || msg.ProviderMetadata["provider_event"] != "ConversationText" {
		t.Fatalf("assistant event metadata mismatch: %+v", msg)
	}
}

func TestDeepgramParseControlEvents(t *testing.T) {
	t.Parallel()
	p := &Provider{}

	for _, swallowType := range []string{"Welcome", "AgentThinking", "AgentStartedSpeaking", "History", "Warning"} {
		frame := mustMarshal(t, map[string]any{"type": swallowType})
		msg, swallow, err := p.parseEvent(frame)
		if err != nil {
			t.Fatalf("%s: unexpected err %v", swallowType, err)
		}
		if !swallow || msg != nil {
			t.Errorf("%s should be swallowed, got msg=%v swallow=%v", swallowType, msg, swallow)
		}
	}

	started, _, _ := p.parseEvent(mustMarshal(t, map[string]any{"type": "UserStartedSpeaking"}))
	if started == nil || !started.Interrupted || started.EventType != live.LiveEventInterrupted {
		t.Errorf("UserStartedSpeaking should set Interrupted, got %+v", started)
	}
	for _, typ := range []string{"StartOfTurn", "TurnResumed"} {
		turn, swallow, err := p.parseEvent(mustMarshal(t, map[string]any{"type": typ}))
		if err != nil || swallow || turn == nil || !turn.Interrupted || turn.EventType != live.LiveEventInterrupted {
			t.Errorf("%s should surface as interruption, msg=%+v swallow=%v err=%v", typ, turn, swallow, err)
		}
	}
	for _, typ := range []string{"EagerEndOfTurn", "EndOfTurn"} {
		turn, swallow, err := p.parseEvent(mustMarshal(t, map[string]any{"type": typ}))
		if err != nil || swallow || turn == nil || turn.EventType != live.LiveEventTurnEnd {
			t.Errorf("%s should surface as turn_end, msg=%+v swallow=%v err=%v", typ, turn, swallow, err)
		}
	}

	done, _, _ := p.parseEvent(mustMarshal(t, map[string]any{"type": "AgentAudioDone"}))
	if done == nil || !done.Done || done.EventType != live.LiveEventTurnEnd {
		t.Errorf("AgentAudioDone should set Done, got %+v", done)
	}
}

func TestDeepgramParseError(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	frame := mustMarshal(t, map[string]any{
		"type":        "Error",
		"code":        "INVALID_AUTH",
		"description": "bad token",
	})
	// Before SettingsApplied the settings were refused: a session failure.
	_, _, err := p.parseEvent(frame)
	if err == nil {
		t.Fatal("Error before SettingsApplied must surface a Go error")
	}
}

func TestDeepgramParseFunctionCall(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	// Deepgram V1 FunctionCallRequest schema: functions[] with JSON-string arguments + client_side.
	v1Frame := mustMarshal(t, map[string]any{
		"type": "FunctionCallRequest",
		"functions": []map[string]any{
			{
				"id":          "call_v1",
				"name":        "ask_companion",
				"arguments":   `{"request":"Check homelab status"}`,
				"client_side": true,
			},
			{
				"id":          "call_server",
				"name":        "server_only",
				"arguments":   `{}`,
				"client_side": false,
			},
		},
	})
	msg, swallow, err := p.parseEvent(v1Frame)
	if err != nil || swallow {
		t.Fatalf("V1 FunctionCallRequest: swallow=%v err=%v", swallow, err)
	}
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("expected 1 client-side tool call, got %d (%+v)", len(msg.ToolCalls), msg.ToolCalls)
	}
	if msg.EventType != live.LiveEventToolCall || msg.ProviderMetadata["provider_event"] != "FunctionCallRequest" {
		t.Fatalf("V1 tool call event metadata mismatch: %+v", msg)
	}
	if tc := msg.ToolCalls[0]; tc.ID != "call_v1" || tc.Name != "ask_companion" || tc.Args["request"] != "Check homelab status" {
		t.Errorf("V1 tool call mismatch: %+v", tc)
	}

	// FunctionCallCancelled surfaces ToolCallCancellationIDs for barge-in cancellation.
	cancelFrame := mustMarshal(t, map[string]any{
		"type":             "FunctionCallCancelled",
		"function_call_id": "call_v1",
	})
	cancelMsg, swallow, err := p.parseEvent(cancelFrame)
	if err != nil || swallow || cancelMsg == nil || len(cancelMsg.ToolCallCancellationIDs) != 1 || cancelMsg.ToolCallCancellationIDs[0] != "call_v1" {
		t.Fatalf("FunctionCallCancelled mismatch: msg=%+v swallow=%v err=%v", cancelMsg, swallow, err)
	}

	// Legacy flat FunctionCallRequest fallback remains supported.
	frame := mustMarshal(t, map[string]any{
		"type":             "FunctionCallRequest",
		"function_call_id": "call_1",
		"function_name":    "get_time",
		"input":            map[string]any{"zone": "UTC"},
	})
	msg, swallow, err = p.parseEvent(frame)
	if err != nil || swallow {
		t.Fatalf("FunctionCallRequest: swallow=%v err=%v", swallow, err)
	}
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(msg.ToolCalls))
	}
	if msg.EventType != live.LiveEventToolCall || msg.ProviderMetadata["provider_event"] != "FunctionCallRequest" {
		t.Fatalf("tool call event metadata mismatch: %+v", msg)
	}
	tc := msg.ToolCalls[0]
	if tc.ID != "call_1" || tc.Name != "get_time" || tc.Args["zone"] != "UTC" {
		t.Errorf("tool call mismatch: %+v", tc)
	}
}

func TestDeepgramBuildSettingsManagedThink(t *testing.T) {
	t.Parallel()
	// An explicit managed model: provider.{type,model} present, no endpoint
	// block (Deepgram supplies the credential server-side). The package holds
	// no default model, so a bare Provider has no route.
	if _, err := (&Provider{}).thinkRoute(); err != ErrThinkNotConfigured {
		t.Fatalf("bare provider route error = %v, want ErrThinkNotConfigured", err)
	}
	// Explicit provider/model override without an endpoint stays managed,
	// and blocking client tools omit endpoint/client_side while setting defer_until_eot.
	p := &Provider{}
	p.ConfigureThink("anthropic", "claude-haiku", "", "")
	settings := p.buildSettings(live.LiveConfig{
		Tools: []live.ToolDefinition{{
			Name:        "ask_companion",
			Description: "Ask Companion",
			Behavior:    "blocking",
			ParametersJSONSchema: map[string]any{
				"type": "object",
			},
		}},
	})
	if settings["mip_opt_out"] != true {
		t.Errorf("Settings must carry mip_opt_out=true (Deepgram Voice Agent training opt-out): %#v", settings["mip_opt_out"])
	}
	think := deepgramThinkFromSettings(t, settings)
	provider := think["provider"].(map[string]any)
	if provider["type"] != "anthropic" || provider["model"] != "claude-haiku" {
		t.Errorf("configured managed think mismatch: %#v", provider)
	}
	if _, hasEndpoint := think["endpoint"]; hasEndpoint {
		t.Errorf("override without endpoint must stay managed, got %#v", think["endpoint"])
	}
	fns, ok := think["functions"].([]map[string]any)
	if !ok || len(fns) != 1 || fns[0]["defer_until_eot"] != true {
		t.Errorf("blocking tool must set defer_until_eot: %#v", think["functions"])
	}
	for _, behavior := range []live.ToolBehavior{live.ToolBehaviorUnspecified, live.ToolBehaviorNonBlocking} {
		fn := buildDeepgramFunctions([]live.ToolDefinition{{Name: "home_command", Behavior: behavior}})[0]
		if fn["defer_until_eot"] != true {
			t.Errorf("a command with behavior %q must wait for final input", behavior)
		}
	}
	if _, hasClientSide := fns[0]["client_side"]; hasClientSide {
		t.Errorf("Deepgram Settings rejects client_side in agent.think.functions: %#v", fns[0])
	}
	if _, hasFnEndpoint := fns[0]["endpoint"]; hasFnEndpoint {
		t.Errorf("client-side tool must omit endpoint: %#v", fns[0])
	}
}

func TestDeepgramBuildSettingsBYOThink(t *testing.T) {
	t.Parallel()
	// Bring-your-own think LLM: endpoint.url + Authorization: Bearer header,
	// per the Deepgram Voice Agent Settings schema. The credential lives on the
	// endpoint, never on the provider object.
	p := &Provider{}
	p.ConfigureThink("open_ai", "gpt-4o", "https://llm.example/v1/chat", "sk-byo-123")
	think := deepgramThinkFromSettings(t, p.buildSettings(live.LiveConfig{}))

	provider := think["provider"].(map[string]any)
	if provider["type"] != "open_ai" || provider["model"] != "gpt-4o" {
		t.Errorf("BYO provider mismatch: %#v", provider)
	}
	if _, leaked := provider["headers"]; leaked {
		t.Errorf("credential must not appear on the provider object: %#v", provider)
	}
	endpoint, ok := think["endpoint"].(map[string]any)
	if !ok {
		t.Fatalf("BYO think.endpoint missing: %#v", think)
	}
	if endpoint["url"] != "https://llm.example/v1/chat" {
		t.Errorf("endpoint.url mismatch: %#v", endpoint["url"])
	}
	headers, ok := endpoint["headers"].(map[string]any)
	if !ok || headers["authorization"] != "Bearer sk-byo-123" {
		t.Errorf("endpoint.headers.authorization mismatch: %#v", endpoint["headers"])
	}

	// Endpoint URL without a key still emits the endpoint (e.g. a credential-less
	// internal gateway) but omits the headers block.
	p = &Provider{}
	p.ConfigureThink("", "internal-model", "https://internal.gw/llm", "")
	think = deepgramThinkFromSettings(t, p.buildSettings(live.LiveConfig{}))
	endpoint = think["endpoint"].(map[string]any)
	if endpoint["url"] != "https://internal.gw/llm" {
		t.Errorf("keyless endpoint.url mismatch: %#v", endpoint["url"])
	}
	if _, hasHeaders := endpoint["headers"]; hasHeaders {
		t.Errorf("keyless endpoint must omit headers, got %#v", endpoint["headers"])
	}
}

func TestDeepgramBuildSettingsMapsProviderNeutralLiveOptions(t *testing.T) {
	t.Parallel()
	settings := (&Provider{}).buildSettings(live.LiveConfig{
		ProviderOptions: provideropts.Values{
			provideropts.OptionContextPrompt: "Use the customer CRM glossary.",
			provideropts.OptionLanguageHints: []string{"de", "en"},
			provideropts.OptionKeyterms:      []string{"Kombify"},
		},
	})
	think := deepgramThinkFromSettings(t, settings)
	if got := think["prompt"].(string); !strings.Contains(got, "Use the customer CRM glossary.") {
		t.Fatalf("think.prompt = %q", got)
	}
	listen := deepgramListenProviderFromSettings(t, settings)
	if got := strings.Join(listen["keyterms"].([]string), ","); got != "Kombify" {
		t.Fatalf("keyterms = %q", got)
	}
	if got := strings.Join(listen["language_hints"].([]string), ","); got != "de,en" {
		t.Fatalf("language_hints = %q", got)
	}
}

func TestDeepgramBuildSettingsOmitsAgentLanguageForFluxListen(t *testing.T) {
	t.Parallel()
	settings := (&Provider{}).buildSettings(live.LiveConfig{Locale: "en-US"})
	agent := settings["agent"].(map[string]any)
	if _, ok := agent["language"]; ok {
		t.Fatalf("Flux settings must omit deprecated agent.language: %#v", agent["language"])
	}
	listen := deepgramListenProviderFromSettings(t, settings)
	hints := listen["language_hints"].([]string)
	if strings.Join(hints, ",") != "en" {
		t.Fatalf("language_hints = %v, want en", hints)
	}
}

func TestDeepgramBuildSettingsKeepsAgentLanguageForNonFluxListen(t *testing.T) {
	t.Parallel()
	settings := (&Provider{ListenModel: "nova-3"}).buildSettings(live.LiveConfig{Locale: "de-DE"})
	agent := settings["agent"].(map[string]any)
	if got := agent["language"]; got != "de" {
		t.Fatalf("agent.language = %v, want de", got)
	}
}

// deepgramThinkFromSettings extracts agent.think from a buildSettings result.
func deepgramThinkFromSettings(t *testing.T, settings map[string]any) map[string]any {
	t.Helper()
	agent, ok := settings["agent"].(map[string]any)
	if !ok {
		t.Fatalf("settings.agent missing or wrong type: %#v", settings["agent"])
	}
	think, ok := agent["think"].(map[string]any)
	if !ok {
		t.Fatalf("agent.think missing or wrong type: %#v", agent["think"])
	}
	return think
}

func deepgramListenProviderFromSettings(t *testing.T, settings map[string]any) map[string]any {
	t.Helper()
	agent, ok := settings["agent"].(map[string]any)
	if !ok {
		t.Fatalf("settings.agent missing or wrong type: %#v", settings["agent"])
	}
	listen, ok := agent["listen"].(map[string]any)
	if !ok {
		t.Fatalf("agent.listen missing or wrong type: %#v", agent["listen"])
	}
	provider, ok := listen["provider"].(map[string]any)
	if !ok {
		t.Fatalf("agent.listen.provider missing or wrong type: %#v", listen["provider"])
	}
	return provider
}

func TestDeepgramResolveSpeakModel(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	if got := p.resolveSpeakModel("de-DE", "", nil); got != deepgramSpeakModelDefaultDE {
		t.Errorf("German locale: got %q, want %q", got, deepgramSpeakModelDefaultDE)
	}
	if got := p.resolveSpeakModel("en-US", "", nil); got != deepgramSpeakModelDefaultEN {
		t.Errorf("English locale: got %q, want %q", got, deepgramSpeakModelDefaultEN)
	}
	if got := p.resolveSpeakModel("", "aura-2-apollo-en", nil); got != "aura-2-apollo-en" {
		t.Errorf("Voice override: got %q, want aura-2-apollo-en", got)
	}
	configured := &Provider{SpeakModel: "aura-2-zeus-en"}
	if got := configured.resolveSpeakModel("de", "", nil); got != deepgramSpeakModelDefaultDE {
		t.Errorf("an English SpeakModel must not read a German session, got %q", got)
	}
}

// Flux TTS is English-only, so a Flux voice must survive an English-pinned
// session and be swapped for the locale's Aura-2 voice on every other session.
func TestDeepgramResolveSpeakModelFluxLanguageGate(t *testing.T) {
	t.Parallel()
	p := &Provider{SpeakModel: deepgramSpeakModelFluxEN}
	cases := []struct {
		name   string
		locale string
		hints  []string
		want   string
	}{
		{"english locale", "en-US", []string{"en"}, deepgramSpeakModelFluxEN},
		{"unset locale", "", nil, deepgramSpeakModelFluxEN},
		{"german locale", "de-DE", []string{"de"}, deepgramSpeakModelDefaultDE},
		{"english locale with german hint", "en-US", []string{"en", "de"}, deepgramSpeakModelDefaultEN},
		{"auto locale", "auto", nil, deepgramSpeakModelDefaultEN},
	}
	for _, tc := range cases {
		if got := p.resolveSpeakModel(tc.locale, "", tc.hints); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// An explicit Flux voice is subject to the same gate.
	if got := (&Provider{}).resolveSpeakModel("de-DE", "flux-haley-en", nil); got != deepgramSpeakModelDefaultDE {
		t.Errorf("explicit Flux voice on a German session: got %q, want %q", got, deepgramSpeakModelDefaultDE)
	}
	if got := (&Provider{}).resolveSpeakModel("en-US", "flux-haley-en", nil); got != "flux-haley-en" {
		t.Errorf("explicit Flux voice on an English session: got %q", got)
	}
}

func TestDeepgramBuildSpeak(t *testing.T) {
	t.Parallel()
	// Aura keeps the single-provider object form.
	aura := (&Provider{}).buildSpeak("de-DE", "", []string{"de"})
	speak, ok := aura.(map[string]any)
	if !ok {
		t.Fatalf("Aura speak should be an object, got %#v", aura)
	}
	provider := speak["provider"].(map[string]any)
	if provider["model"] != deepgramSpeakModelDefaultDE {
		t.Errorf("Aura speak model = %v", provider["model"])
	}
	if _, ok := provider["version"]; ok {
		t.Error("Aura speak must not carry a version field")
	}

	// Flux uses the array form with Aura-2 as the fallback entry.
	flux := (&Provider{SpeakModel: deepgramSpeakModelFluxEN, SpeakSpeed: 1.13, SpeakExpressivity: 1}).
		buildSpeak("en-US", "", []string{"en"})
	entries, ok := flux.([]any)
	if !ok || len(entries) != 2 {
		t.Fatalf("Flux speak should be a 2-entry array, got %#v", flux)
	}
	primary := entries[0].(map[string]any)["provider"].(map[string]any)
	if primary["model"] != deepgramSpeakModelFluxEN || primary["version"] != "v2" {
		t.Errorf("Flux primary provider = %#v", primary)
	}
	if primary["speed"] != 1.15 {
		t.Errorf("speed should snap to the nearest Flux step, got %v", primary["speed"])
	}
	if primary["expressivity"] != 1 {
		t.Errorf("expressivity should reach the Flux speak provider, got %v", primary["expressivity"])
	}
	fallback := entries[1].(map[string]any)["provider"].(map[string]any)
	if fallback["model"] != deepgramSpeakModelDefaultEN {
		t.Errorf("Flux fallback provider = %#v", fallback)
	}
}

// Flux listen requires version v2 and is the only leg that accepts the
// end-of-turn thresholds; Nova must never receive either.
func TestDeepgramBuildSettingsFluxListenTuning(t *testing.T) {
	t.Parallel()
	p := &Provider{EOTThreshold: 0.95, EagerEOTThreshold: 0.4, EOTTimeoutMs: 3000}
	listen := deepgramListenProviderFromSettings(t, p.buildSettings(live.LiveConfig{Locale: "en-US"}))
	if listen["version"] != "v2" {
		t.Errorf("Flux listen version = %v, want v2", listen["version"])
	}
	if listen["eot_threshold"] != deepgramEOTThresholdMax {
		t.Errorf("out-of-range eot_threshold should clamp, got %v", listen["eot_threshold"])
	}
	if listen["eager_eot_threshold"] != 0.4 {
		t.Errorf("eager_eot_threshold = %v", listen["eager_eot_threshold"])
	}
	if listen["eot_timeout_ms"] != 3000 {
		t.Errorf("eot_timeout_ms = %v", listen["eot_timeout_ms"])
	}

	for _, c := range []struct{ final, eager, want float64 }{
		{0, .9, .8}, {.62, .8, .62}, {.2, .8, .5}, {.8, .45, .45},
	} {
		p := &Provider{EOTThreshold: c.final, EagerEOTThreshold: c.eager}
		values := deepgramListenProviderFromSettings(t, p.buildSettings(live.LiveConfig{}))
		if values["eager_eot_threshold"] != c.want {
			t.Errorf("final %g, eager %g: got %v, want %g", c.final, c.eager, values["eager_eot_threshold"], c.want)
		}
		if _, ok := values["eot_threshold"]; c.final == 0 && ok {
			t.Error("eager override must not pin the provider default")
		}
	}

	nova := deepgramListenProviderFromSettings(t, (&Provider{ListenModel: "nova-3", EOTThreshold: 0.6}).
		buildSettings(live.LiveConfig{Locale: "en-US"}))
	if _, ok := nova["version"]; ok {
		t.Error("Nova listen must not carry a version field")
	}
	if _, ok := nova["eot_threshold"]; ok {
		t.Error("Nova listen must not carry Flux turn-detection thresholds")
	}

	unset := deepgramListenProviderFromSettings(t, (&Provider{}).buildSettings(live.LiveConfig{Locale: "en-US"}))
	for _, key := range []string{"eot_threshold", "eager_eot_threshold", "eot_timeout_ms"} {
		if _, ok := unset[key]; ok {
			t.Errorf("unset tuning must be omitted, %s present", key)
		}
	}
}

func TestDeepgramAgentLanguage(t *testing.T) {
	t.Parallel()
	cases := map[string]string{"de-DE": "de", "en-US": "en", "de": "de", "auto": "", "": ""}
	for in, want := range cases {
		if got := deepgramAgentLanguage(in); got != want {
			t.Errorf("deepgramAgentLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComposeDeepgramPrompt(t *testing.T) {
	t.Parallel()
	got := composeDeepgramPrompt(live.LiveConfig{FrameworkPrompt: "be concise", RefinementPrompt: "in German"})
	if got != "be concise\n\nin German" {
		t.Errorf("merged prompt mismatch: %q", got)
	}
	if got := composeDeepgramPrompt(live.LiveConfig{RefinementPrompt: "only this"}); got != "only this" {
		t.Errorf("refinement-only prompt mismatch: %q", got)
	}
}
