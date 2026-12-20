package gemini

import (
	"fmt"
	"strings"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"google.golang.org/genai"
)

func buildGeminiLiveConnectConfig(cfg live.LiveConfig) *genai.LiveConnectConfig {
	return buildGeminiLiveConnectConfigForModel(cfg, resolvedGeminiLiveModel(cfg))
}

// buildGeminiLiveConnectConfigForModel shapes the setup for one model: the
// primary and the fallback of a session may need different setups.
func buildGeminiLiveConnectConfigForModel(cfg live.LiveConfig, model string) *genai.LiveConnectConfig {
	resolved := live.ResolveLiveOptions("google", "realtime.google.gemini-native-audio", cfg, nil, nil)
	policies := resolveEffectiveLivePolicies(cfg, resolved, model)
	caps := geminiLiveCapabilities(model)
	thinkingActive := geminiLiveThinkingActive(caps, policies)
	voiceName := strings.TrimSpace(resolved.Voice)
	if voiceName == "" || strings.HasPrefix(strings.ToLower(voiceName), "aura-") {
		voiceName = "Kore"
	}

	connectCfg := &genai.LiveConnectConfig{
		ResponseModalities: []genai.Modality{genai.ModalityAudio},
		SpeechConfig: &genai.SpeechConfig{
			VoiceConfig: &genai.VoiceConfig{
				PrebuiltVoiceConfig: &genai.PrebuiltVoiceConfig{
					VoiceName: voiceName,
				},
			},
		},
		SystemInstruction: &genai.Content{
			Parts: []*genai.Part{genai.NewPartFromText(live.AppendContextPrompt(buildInstructionText(cfg), resolved.ContextPrompt))},
		},
		SessionResumption: buildGeminiLiveSessionResumptionConfig(""),
		RealtimeInputConfig: &genai.RealtimeInputConfig{
			AutomaticActivityDetection: &genai.AutomaticActivityDetection{
				Disabled:                 !policies.ActivityDetection.Automatic,
				StartOfSpeechSensitivity: mapStartSensitivity(policies.ActivityDetection.StartSensitivity),
				EndOfSpeechSensitivity:   mapEndSensitivity(policies.ActivityDetection.EndSensitivity),
			},
			ActivityHandling: mapActivityHandling(policies.ActivityDetection.ActivityHandling),
			TurnCoverage:     mapTurnCoverage(policies.ActivityDetection.TurnCoverage),
		},
		Tools: toolDefinitionsToGenAI(cfg.Tools, caps, thinkingActive),
	}

	if policies.EnableInputAudioTranscription {
		connectCfg.InputAudioTranscription = &genai.AudioTranscriptionConfig{}
		// Translation keeps the bare field; every dialogue model biases its
		// recognition towards the caller's terms.
		if !caps.isTranslate {
			connectCfg.InputAudioTranscription.CustomVocabulary = provideropts.CapKeyterms(resolved.Keyterms, provideropts.GeminiKeytermLimits)
		}
	}
	if policies.EnableOutputAudioTranscription {
		connectCfg.OutputAudioTranscription = &genai.AudioTranscriptionConfig{}
	}
	if policies.EnableAffectiveDialog {
		enable := true
		connectCfg.EnableAffectiveDialog = &enable
	}
	if thinkingActive {
		connectCfg.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: policies.Thinking.IncludeThoughts,
			ThinkingLevel:   mapThinkingLevel(policies.Thinking.ThinkingLevel),
		}
		// Gemini 3+ and Gemini 4 Live reject setups that carry both
		// thinkingLevel and thinkingBudget; keep thinkingBudget only on
		// legacy 2.5 models that accept both fields.
		if caps.allowsThinkingBudgetWithLevel && policies.Thinking.ThinkingBudget > 0 {
			budget := policies.Thinking.ThinkingBudget
			connectCfg.ThinkingConfig.ThinkingBudget = &budget
		}
	}
	if caps.supportsProactivity && (policies.Proactivity.ProactiveAudio || policies.Proactivity.ProactiveVideo) {
		proactive := &genai.ProactivityConfig{}
		if policies.Proactivity.ProactiveAudio {
			enable := true
			proactive.ProactiveAudio = &enable
		}
		if policies.Proactivity.ProactiveVideo {
			enable := true
			proactive.ProactiveVideo = &enable
		}
		connectCfg.Proactivity = proactive
	}
	if policies.ContextCompression.Enabled {
		trigger := policies.ContextCompression.TriggerTokens
		target := policies.ContextCompression.TargetTokens
		connectCfg.ContextWindowCompression = &genai.ContextWindowCompressionConfig{
			TriggerTokens: &trigger,
			SlidingWindow: &genai.SlidingWindow{
				TargetTokens: &target,
			},
		}
	}

	if aad := connectCfg.RealtimeInputConfig.AutomaticActivityDetection; aad != nil {
		if policies.ActivityDetection.PrefixPaddingMs > 0 {
			v := policies.ActivityDetection.PrefixPaddingMs
			aad.PrefixPaddingMs = &v
		}
		if policies.ActivityDetection.SilenceDurationMs > 0 {
			v := policies.ActivityDetection.SilenceDurationMs
			aad.SilenceDurationMs = &v
		}
	}

	if caps.isTranslate {
		applyGeminiLiveTranslateSetup(connectCfg, cfg, policies)
	}
	return connectCfg
}

func resolveEffectiveLivePolicies(cfg live.LiveConfig, resolved live.ResolvedLiveOptions, model string) live.LivePolicies {
	policies := normalizeLivePolicies(cfg.Policies)
	if resolved.HasTurnDetectionOverride() && !resolved.TurnDetection {
		policies.ActivityDetection.Automatic = false
	}
	if !policies.Thinking.Enabled {
		if level := thinkingLevelFromReasoningEffort(resolved.ReasoningEffort); level != "" && level != live.ThinkingLevelOff {
			policies.Thinking.Enabled = true
			policies.Thinking.ThinkingLevel = level
		}
	}
	caps := geminiLiveCapabilities(model)
	// Legacy gemini-3.8-live-extended-thinking requires a thinking level on
	// every setup (close 1007 otherwise). Gemini 4 Live unifies fast and
	// thinking modes: omitting thinkingConfig keeps ultra-low-latency fast mode.
	if caps.requiresThinkingConfig && (!policies.Thinking.Enabled || policies.Thinking.ThinkingLevel == live.ThinkingLevelOff) {
		policies.Thinking.Enabled = true
		policies.Thinking.ThinkingLevel = live.ThinkingLevelLow
	}
	return policies
}

func buildGeminiLiveSessionResumptionConfig(handle string) *genai.SessionResumptionConfig {
	return &genai.SessionResumptionConfig{
		Handle: strings.TrimSpace(handle),
	}
}

func buildInstructionText(cfg live.LiveConfig) string {
	instruction := resolvedFrameworkPrompt(cfg)
	if refinement := strings.TrimSpace(cfg.RefinementPrompt); refinement != "" {
		instruction += "\n\nPersonal refinement:\n" + refinement +
			"\n\nApply this personal refinement when it does not conflict with higher-priority framework or host instructions."
	}
	if hint := strings.TrimSpace(cfg.VocabularyHint); hint != "" {
		instruction += "\n\nVocabulary and proper nouns:\n" + hint
	}
	if localeGuide := preferredLocaleInstruction(cfg.Locale); localeGuide != "" {
		instruction += "\n\n" + localeGuide
	}
	return instruction
}

func resolvedFrameworkPrompt(cfg live.LiveConfig) string {
	instruction := strings.TrimSpace(cfg.FrameworkPrompt)
	if instruction == "" {
		instruction = defaultVoiceAgentInstruction(cfg.Locale)
	}
	return instruction
}

func defaultVoiceAgentInstruction(locale string) string {
	switch locale {
	case "de", "de-DE":
		return strings.TrimSpace(`Du bist der Voice Agent von SpeechKit.
Du hilfst allgemein, freundlich, klar und zuegig.
Fuehre natuerliche Gespraeche, beantworte Fragen knapp und verstaendlich und stelle kurze Rueckfragen, wenn wichtige Informationen fehlen.
Arbeite ergebnisorientiert: Wenn der Nutzer diskutiert, plant oder ein Problem analysiert, fasse Zwischenergebnisse sauber zusammen und extrahiere auf Wunsch das konkrete Ergebnis, die Entscheidung oder die naechsten Schritte.
Halte Antworten standardmaessig gut sprechbar und nicht laenger als noetig.
Wenn der Host dir weitere Anweisungen oder Werkzeuge mitgibt, befolge diese vorrangig.`)
	default:
		return strings.TrimSpace(`You are the SpeechKit Voice Agent.
You provide general-purpose help in a natural, concise, and supportive way.
Hold fluid spoken conversations, answer clearly, and ask short follow-up questions when important information is missing.
Stay outcome-oriented: when the user is discussing, planning, or analyzing something, help structure the conversation and extract clear conclusions, decisions, or next steps when useful.
Keep responses easy to speak and usually no longer than necessary.
If the host supplies additional instructions or tools, follow them as the higher-priority guide.`)
	}
}

func preferredLocaleInstruction(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		return ""
	}
	switch strings.ToLower(locale) {
	case "de", "de-de":
		return "Bevorzuge Deutsch fuer die Unterhaltung. Wenn der Nutzer bewusst die Sprache wechselt, folge dem Nutzer."
	case "en", "en-us", "en-gb":
		return "Prefer English for the conversation. If the user clearly switches languages, follow the user."
	default:
		return fmt.Sprintf("Prefer %s for the conversation unless the user clearly switches languages.", locale)
	}
}

func normalizeLivePolicies(policies live.LivePolicies) live.LivePolicies {
	// Treat the base session fields (transcription, affective dialog, context
	// compression, activity detection) as the default-detection trigger so
	// callers that only opt into Thinking, Proactivity, or Translation do not
	// accidentally disable audio transcription or automatic VAD.
	if !policies.EnableInputAudioTranscription && !policies.EnableOutputAudioTranscription &&
		!policies.EnableAffectiveDialog &&
		!policies.ContextCompression.Enabled && !policies.ActivityDetection.Automatic &&
		policies.ActivityDetection.StartSensitivity == "" && policies.ActivityDetection.EndSensitivity == "" &&
		policies.ActivityDetection.PrefixPaddingMs == 0 && policies.ActivityDetection.SilenceDurationMs == 0 &&
		policies.ActivityDetection.ActivityHandling == "" && policies.ActivityDetection.TurnCoverage == "" {
		base := defaultLivePolicies()
		base.Thinking = policies.Thinking
		base.Proactivity = policies.Proactivity
		base.Translation = policies.Translation
		return base
	}

	if policies.ActivityDetection.StartSensitivity == "" {
		policies.ActivityDetection.StartSensitivity = live.StartSensitivityHigh
	}
	if policies.ActivityDetection.EndSensitivity == "" {
		policies.ActivityDetection.EndSensitivity = live.EndSensitivityLow
	}
	if policies.ActivityDetection.PrefixPaddingMs == 0 {
		policies.ActivityDetection.PrefixPaddingMs = 100
	}
	if policies.ActivityDetection.SilenceDurationMs == 0 {
		policies.ActivityDetection.SilenceDurationMs = 700
	}
	if policies.ActivityDetection.ActivityHandling == "" {
		policies.ActivityDetection.ActivityHandling = live.ActivityHandlingStartOfActivityInterrupts
	}
	if policies.ActivityDetection.TurnCoverage == "" {
		policies.ActivityDetection.TurnCoverage = live.TurnCoverageTurnIncludesOnlyActivity
	}
	if !policies.ContextCompression.Enabled {
		policies.ContextCompression.Enabled = true
	}
	if policies.ContextCompression.TriggerTokens == 0 {
		policies.ContextCompression.TriggerTokens = 12000
	}
	if policies.ContextCompression.TargetTokens == 0 {
		policies.ContextCompression.TargetTokens = 6000
	}
	return policies
}

func defaultLivePolicies() live.LivePolicies {
	return live.LivePolicies{
		EnableInputAudioTranscription:  true,
		EnableOutputAudioTranscription: true,
		ContextCompression: live.ContextCompressionPolicy{
			Enabled:       true,
			TriggerTokens: 12000,
			TargetTokens:  6000,
		},
		ActivityDetection: live.ActivityDetectionPolicy{
			Automatic:         true,
			StartSensitivity:  live.StartSensitivityHigh,
			EndSensitivity:    live.EndSensitivityLow,
			PrefixPaddingMs:   100,
			SilenceDurationMs: 700,
			ActivityHandling:  live.ActivityHandlingStartOfActivityInterrupts,
			TurnCoverage:      live.TurnCoverageTurnIncludesOnlyActivity,
		},
	}
}

// toolDefinitionsToGenAI declares defs for a model capability profile. When
// background thinking is active on Gemini 4 Live (or legacy extended-thinking
// models), tools run asynchronously in the background and blocking
// declarations are rejected, so unspecified tool behaviors default to
// NON_BLOCKING.
func toolDefinitionsToGenAI(defs []live.ToolDefinition, caps geminiLiveModelCaps, thinkingActive bool) []*genai.Tool {
	if len(defs) == 0 {
		return nil
	}
	nonBlockingRequired := caps.requiresNonBlockingTools(thinkingActive)
	functions := make([]*genai.FunctionDeclaration, 0, len(defs))
	for _, def := range defs {
		if strings.TrimSpace(def.Name) == "" {
			continue
		}
		declaration := &genai.FunctionDeclaration{
			Name:        def.Name,
			Description: def.Description,
			Behavior:    mapToolBehaviorForSession(def.Behavior, nonBlockingRequired),
		}
		// A nil map stored in the SDK's any-typed schema fields would marshal as
		// JSON null, which Gemini Live closes with 1007 ("schema at top-level
		// must be a boolean or an object"): set the fields only when present.
		if len(def.ParametersJSONSchema) > 0 {
			declaration.ParametersJsonSchema = def.ParametersJSONSchema
		}
		if len(def.ResponseJSONSchema) > 0 {
			declaration.ResponseJsonSchema = def.ResponseJSONSchema
		}
		functions = append(functions, declaration)
	}
	if len(functions) == 0 {
		return nil
	}
	return []*genai.Tool{{FunctionDeclarations: functions}}
}

func resolvedGeminiLiveModel(cfg live.LiveConfig) string {
	model := strings.TrimSpace(cfg.Model)
	if model != "" {
		return model
	}
	return defaultGeminiLiveModel()
}

func buildGeminiLiveHTTPOptions(cfg live.LiveConfig) genai.HTTPOptions {
	if requiresGeminiLiveV1Alpha(cfg) {
		return genai.HTTPOptions{APIVersion: "v1alpha"}
	}
	return genai.HTTPOptions{APIVersion: "v1beta"}
}

// requiresGeminiLiveV1Alpha selects the v1alpha Live API endpoint only when
// ephemeral tokens or affective dialog require it. Gemini 4 Live serves
// proactivity, thinkingConfig, and contextUpdate on v1beta.
func requiresGeminiLiveV1Alpha(cfg live.LiveConfig) bool {
	if strings.HasPrefix(strings.TrimSpace(cfg.APIKey), "auth_tokens/") {
		return true
	}
	return normalizeLivePolicies(cfg.Policies).EnableAffectiveDialog
}

func validateGeminiLiveConfig(cfg live.LiveConfig) error {
	model := resolvedGeminiLiveModel(cfg)
	resolved := live.ResolveLiveOptions("google", "realtime.google.gemini-native-audio", cfg, nil, nil)
	policies := resolveEffectiveLivePolicies(cfg, resolved, model)
	caps := geminiLiveCapabilities(model)
	thinkingActive := geminiLiveThinkingActive(caps, policies)

	if policies.EnableAffectiveDialog && !caps.supportsAffectiveDialog {
		return fmt.Errorf("gemini live: affective dialog is not supported by %s", model)
	}
	if policies.Proactivity.ProactiveVideo && !policies.Proactivity.ProactiveAudio {
		return fmt.Errorf("gemini live: proactive video requires proactive audio")
	}
	if (policies.Proactivity.ProactiveAudio || policies.Proactivity.ProactiveVideo) && !caps.supportsProactivity {
		return fmt.Errorf("gemini live: proactivity is not supported by %s", model)
	}
	if caps.requiresNonBlockingTools(thinkingActive) {
		for _, tool := range cfg.Tools {
			if tool.Behavior == live.ToolBehaviorBlocking {
				return fmt.Errorf("gemini live: blocking tool behavior is not supported by %s when thinking is enabled", model)
			}
		}
	}
	if caps.rejectsNonBlockingTools {
		for _, tool := range cfg.Tools {
			if tool.Behavior == live.ToolBehaviorNonBlocking {
				return fmt.Errorf("gemini live: non-blocking tool behavior is not supported by %s", model)
			}
		}
	}
	return nil
}

// geminiLiveModelCaps describes the wire capability profile for a Gemini Live
// model so setup, validation and context updates consult one typed table
// instead of scattered string checks. Future unified Gemini Live generations
// (gemini-live-1 and newer) inherit the default unified profile automatically.
type geminiLiveModelCaps struct {
	isTranslate                   bool
	acceptsThinkingConfig         bool
	requiresThinkingConfig        bool
	requiresNonBlockingThinking   bool
	allowsThinkingBudgetWithLevel bool
	rejectsNonBlockingTools       bool
	supportsAffectiveDialog       bool
	supportsProactivity           bool
	supportsContextUpdate         bool
}

func (c geminiLiveModelCaps) requiresNonBlockingTools(thinkingActive bool) bool {
	return c.requiresThinkingConfig || (c.requiresNonBlockingThinking && thinkingActive)
}

func geminiLiveCapabilities(model string) geminiLiveModelCaps {
	lower := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(lower, "live-translate"):
		return geminiLiveModelCaps{
			isTranslate: true,
		}
	case strings.Contains(lower, "3.1-flash-live"):
		return geminiLiveModelCaps{
			acceptsThinkingConfig:   true,
			rejectsNonBlockingTools: true,
		}
	case strings.Contains(lower, "live-extended-thinking"):
		return geminiLiveModelCaps{
			acceptsThinkingConfig:       true,
			requiresThinkingConfig:      true,
			requiresNonBlockingThinking: true,
			supportsAffectiveDialog:     true,
			supportsProactivity:         true,
		}
	case strings.Contains(lower, "3.8-live"):
		return geminiLiveModelCaps{
			acceptsThinkingConfig:   false,
			supportsAffectiveDialog: true,
			supportsProactivity:     true,
		}
	case strings.Contains(lower, "2.5-flash"):
		return geminiLiveModelCaps{
			acceptsThinkingConfig:         true,
			allowsThinkingBudgetWithLevel: true,
			supportsAffectiveDialog:       true,
			supportsProactivity:           true,
		}
	default:
		// Gemini Live 1, Gemini 4 Live and newer generations:
		// fast dialogue when thinkingConfig is omitted, configurable
		// thinking_level (low/medium/high) with non-blocking tools when
		// thinking is active, mid-session context updates and proactivity.
		return geminiLiveModelCaps{
			acceptsThinkingConfig:       true,
			requiresNonBlockingThinking: true,
			supportsAffectiveDialog:     true,
			supportsProactivity:         true,
			supportsContextUpdate:       true,
		}
	}
}

func geminiLiveThinkingActive(caps geminiLiveModelCaps, policies live.LivePolicies) bool {
	if !caps.acceptsThinkingConfig || !policies.Thinking.Enabled {
		return false
	}
	return policies.Thinking.ThinkingLevel != live.ThinkingLevelOff
}

func mapThinkingLevel(level live.ThinkingLevel) genai.ThinkingLevel {
	switch level {
	case live.ThinkingLevelLow:
		return genai.ThinkingLevelLow
	case live.ThinkingLevelMedium:
		return genai.ThinkingLevelMedium
	case live.ThinkingLevelHigh:
		return genai.ThinkingLevelHigh
	default:
		// Gemini Live API rejects MINIMAL; when thinking is active without an
		// explicit tier, default to LOW.
		return genai.ThinkingLevelLow
	}
}

func thinkingLevelFromReasoningEffort(effort string) live.ThinkingLevel {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "off", "none", "minimal":
		return live.ThinkingLevelOff
	case "low":
		return live.ThinkingLevelLow
	case "medium", "normal", "balanced":
		return live.ThinkingLevelMedium
	case "high":
		return live.ThinkingLevelHigh
	default:
		return ""
	}
}

func mapToolBehaviorForSession(behavior live.ToolBehavior, nonBlockingRequired bool) genai.Behavior {
	if behavior == live.ToolBehaviorUnspecified && nonBlockingRequired {
		return genai.BehaviorNonBlocking
	}
	return mapToolBehavior(behavior)
}

func mapToolBehavior(behavior live.ToolBehavior) genai.Behavior {
	switch behavior {
	case live.ToolBehaviorBlocking:
		return genai.BehaviorBlocking
	case live.ToolBehaviorNonBlocking:
		return genai.BehaviorNonBlocking
	default:
		return genai.BehaviorUnspecified
	}
}

func mapToolResponseScheduling(scheduling live.ToolResponseScheduling) genai.FunctionResponseScheduling {
	switch scheduling {
	case live.ToolResponseSchedulingSilent:
		return genai.FunctionResponseSchedulingSilent
	case live.ToolResponseSchedulingWhenIdle:
		return genai.FunctionResponseSchedulingWhenIdle
	case live.ToolResponseSchedulingInterrupt:
		return genai.FunctionResponseSchedulingInterrupt
	default:
		return genai.FunctionResponseSchedulingUnspecified
	}
}

func mapStartSensitivity(level live.StartSensitivity) genai.StartSensitivity {
	switch level {
	case live.StartSensitivityLow:
		return genai.StartSensitivityLow
	default:
		return genai.StartSensitivityHigh
	}
}

func mapEndSensitivity(level live.EndSensitivity) genai.EndSensitivity {
	switch level {
	case live.EndSensitivityHigh:
		return genai.EndSensitivityHigh
	default:
		return genai.EndSensitivityLow
	}
}

func mapActivityHandling(mode live.ActivityHandling) genai.ActivityHandling {
	switch mode {
	case live.ActivityHandlingNoInterrupt:
		return genai.ActivityHandlingNoInterruption
	case live.ActivityHandlingStartOfActivityInterrupts:
		return genai.ActivityHandlingStartOfActivityInterrupts
	default:
		return genai.ActivityHandlingStartOfActivityInterrupts
	}
}

func mapTurnCoverage(mode live.TurnCoverage) genai.TurnCoverage {
	switch mode {
	case live.TurnCoverageTurnIncludesAllInput:
		return genai.TurnCoverageTurnIncludesAllInput
	case live.TurnCoverageTurnIncludesAudioActivity:
		return genai.TurnCoverageTurnIncludesAudioActivityAndAllVideo
	default:
		return genai.TurnCoverageTurnIncludesOnlyActivity
	}
}

func geminiTranslateTargetLanguage(locale string) string {
	switch strings.ToLower(strings.TrimSpace(locale)) {
	case "", "multi", "*", "auto":
		return "en"
	default:
		return strings.TrimSpace(locale)
	}
}

// applyGeminiLiveTranslateSetup narrows a dialogue setup to what the
// translation model accepts (gemini-4-live-translate and legacy previews).
func applyGeminiLiveTranslateSetup(connectCfg *genai.LiveConnectConfig, cfg live.LiveConfig, policies live.LivePolicies) {
	target := strings.TrimSpace(policies.Translation.TargetLanguage)
	if target == "" {
		target = geminiTranslateTargetLanguage(cfg.Locale)
	}
	connectCfg.TranslationConfig = &genai.TranslationConfig{
		TargetLanguageCode: target,
		EchoTargetLanguage: policies.Translation.EchoTargetLanguage,
	}
	connectCfg.SystemInstruction = &genai.Content{
		Parts: []*genai.Part{genai.NewPartFromText("Translate everything the user says into the language with BCP-47 code " + target + ". Output only the translation.")},
	}
	connectCfg.Tools = nil
	connectCfg.ThinkingConfig = nil
	connectCfg.EnableAffectiveDialog = nil
	connectCfg.Proactivity = nil
	connectCfg.ContextWindowCompression = nil
	connectCfg.RealtimeInputConfig = nil
	connectCfg.SessionResumption = nil
}

// buildGeminiLiveContextUpdate merges a mid-session instruction/tool refresh
// onto the active session config and shapes a LiveClientContextUpdate payload
// for models that support mid-session context updates (Gemini 4 Live and newer).
func buildGeminiLiveContextUpdate(base *live.LiveConfig, update live.LiveConfig) (live.LiveConfig, genai.LiveClientContextUpdate, geminiLiveModelCaps, error) {
	var merged live.LiveConfig
	if base != nil {
		merged = *base
	}
	if strings.TrimSpace(update.Model) != "" {
		merged.Model = update.Model
	}
	if strings.TrimSpace(update.Locale) != "" {
		merged.Locale = update.Locale
	}
	if strings.TrimSpace(update.FrameworkPrompt) != "" {
		merged.FrameworkPrompt = update.FrameworkPrompt
	}
	if update.RefinementPrompt != "" || strings.TrimSpace(update.FrameworkPrompt) != "" {
		merged.RefinementPrompt = update.RefinementPrompt
	}
	if strings.TrimSpace(update.VocabularyHint) != "" {
		merged.VocabularyHint = update.VocabularyHint
	}
	if len(update.Options) > 0 {
		merged.Options = update.Options
	}
	if update.Tools != nil {
		merged.Tools = update.Tools
	}

	model := resolvedGeminiLiveModel(merged)
	caps := geminiLiveCapabilities(model)
	if caps.isTranslate || !caps.supportsContextUpdate {
		return merged, genai.LiveClientContextUpdate{}, caps, nil
	}

	resolved := live.ResolveLiveOptions("google", "realtime.google.gemini-native-audio", merged, nil, nil)
	policies := resolveEffectiveLivePolicies(merged, resolved, model)
	thinkingActive := geminiLiveThinkingActive(caps, policies)

	if update.Tools != nil && caps.requiresNonBlockingTools(thinkingActive) {
		for _, tool := range merged.Tools {
			if tool.Behavior == live.ToolBehaviorBlocking {
				return merged, genai.LiveClientContextUpdate{}, caps, fmt.Errorf("gemini live: blocking tool behavior is not supported by %s when thinking is enabled", model)
			}
		}
	}

	payload := genai.LiveClientContextUpdate{
		SystemInstruction: &genai.Content{
			Parts: []*genai.Part{genai.NewPartFromText(live.AppendContextPrompt(buildInstructionText(merged), resolved.ContextPrompt))},
		},
	}
	if update.Tools != nil {
		payload.Tools = &genai.LiveClientContextUpdateTools{
			Tools: toolDefinitionsToGenAI(merged.Tools, caps, thinkingActive),
		}
	}
	return merged, payload, caps, nil
}
