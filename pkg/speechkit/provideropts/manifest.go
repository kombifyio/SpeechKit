package provideropts

// Metadata stamped on every built-in manifest.
const (
	// SchemaProviderOptions is the schema identifier of the manifest format,
	// echoed by the catalog API.
	SchemaProviderOptions = "speechkit.provider_options.v1"
	// ManifestUpdated is the date (YYYY-MM-DD) the built-in manifests were
	// last audited against vendor documentation.
	ManifestUpdated = "2026-09-30"

	// Modalities a manifest describes; [FindManifest] keys on them.
	ModalitySTT        = "stt"
	ModalityTTS        = "tts"
	ModalityVoiceAgent = "voice_agent"
)

// DefaultManifests returns the built-in option manifests SpeechKit
// registers for its STT, TTS, and Voice Agent adapters, one per provider
// and modality. Each call builds a fresh slice.
func DefaultManifests() []ProviderOptionManifest {
	return []ProviderOptionManifest{
		deepgramSTTManifest(),
		openAIDirectSTTManifest(),
		openAISTTManifest("groq", "Groq", []string{"stt.groq.whisper-large-v3-turbo"}, "https://console.groq.com/docs/speech-to-text"),
		openAISTTManifest("ollama", "Ollama", []string{"stt.ollama.gemma4-e4b-transcribe"}, "https://platform.openai.com/docs/guides/speech-to-text"),
		// "vps" is the self-hosted whisper-server adapter's own identifier, which
		// is what the resolver looks up; it has no catalog profile of its own.
		openAISTTManifest("vps", "Self-hosted whisper-server", nil, "https://github.com/ggerganov/whisper.cpp"),
		googleSTTManifest(),
		azureSpeechSTTManifest(),
		geminiTranscribeSTTManifest(),
		assemblyAISTTManifest(),
		mistralSTTManifest(),
		openRouterSTTManifest(),
		huggingFaceSTTManifest(),
		localSTTManifest(),
		xaiSTTManifest(),
		deepgramTTSManifest(),
		openAITTSManifest(),
		googleTTSManifest(),
		geminiTTSManifest(),
		huggingFaceTTSManifest(),
		piperTTSManifest(),
		sherpaPiperTTSManifest(),
		xaiTTSManifest(),
		mistralTTSManifest(),
		deepgramVoiceAgentManifest(),
		assemblyAIVoiceAgentManifest(),
		geminiVoiceAgentManifest(),
		openAIVoiceAgentManifest(),
		openAILiveVoiceAgentManifest(),
		xaiVoiceAgentManifest(),
		cascadedVoiceAgentManifest("cascaded", "Cascaded Voice Agent"),
		cascadedVoiceAgentManifest("local-cascaded", "In-process Cascaded Voice Agent"),
	}
}

// ManifestsByProvider groups [DefaultManifests] by provider identifier; a
// provider that serves several modalities has one entry per modality.
func ManifestsByProvider() map[string][]ProviderOptionManifest {
	out := map[string][]ProviderOptionManifest{}
	for _, manifest := range DefaultManifests() {
		out[manifest.Provider] = append(out[manifest.Provider], manifest)
	}
	return out
}

// FindManifest returns the built-in manifest for the adapter identifier
// provider and modality (one of the Modality constants). The boolean is
// false when no manifest describes that pair.
func FindManifest(provider, modality string) (ProviderOptionManifest, bool) {
	// Adapter names identify the concrete transport in logs. Catalog provider
	// ids identify its option contract; keep this mapping modality-specific.
	if modality == ModalityVoiceAgent {
		switch provider {
		case "deepgram-agent":
			provider = "deepgram"
		case "assemblyai-agent":
			provider = "assemblyai"
		case "gemini-live":
			provider = "google"
		case "openai-realtime", "foundry-realtime", "foundry-voicelive":
			provider = "openai"
		case "xai-grok-voice":
			provider = "xai"
		case "foundry-gpt-live":
			provider = "gpt-live"
		}
	}
	for _, manifest := range DefaultManifests() {
		if manifest.Provider == provider && manifest.Modality == modality {
			return manifest, true
		}
	}
	return ProviderOptionManifest{}, false
}

// These are pipeline forwarding contracts, not claims about an underlying
// vendor. Both adapters consume the same minimal cascaded SessionConfig.
func cascadedVoiceAgentManifest(provider, label string) ProviderOptionManifest {
	const evidence = "pkg/speechkit/voiceagent/cascaded/types.go#SessionConfig"
	return manifest(provider, label, ModalityVoiceAgent, nil, []OptionSupport{
		derived(OptionLanguage, TypeString, "Language", "SessionConfig.Locale is forwarded to recognition, reasoning and synthesis.", evidence),
		derived(OptionVoice, TypeString, "Voice", "SessionConfig.Voice is forwarded to the configured TTS router.", evidence),
		derived(OptionContextPrompt, TypeString, "Context prompt", "The live adapter appends context to the framework prompt; SessionConfig.SystemPrompt reaches the agent.", evidence),
	})
}

func deepgramSTTManifest() ProviderOptionManifest {
	return manifest("deepgram", "Deepgram", ModalitySTT, []string{"stt.deepgram.nova-3", "stt.deepgram.nova-3-diarization"}, []OptionSupport{
		// Deepgram Listen takes a language, including the "multi" value that
		// selects multilingual code-switching. Leaving it out of the manifest
		// made the resolver drop every configured language as unsupported, so
		// the picker in Settings could not influence the request at all.
		languageOption("language", "https://developers.deepgram.com/docs/multilingual-code-switching",
			"Multilanguage: send the literal language=multi. Verified 2026-08-11: code-switching is available on Nova-2, Nova-3 and Flux Multilingual; Flux instead uses model=flux-general-multi with language_hint. Deepgram also recommends endpointing=100 for code-switching in streaming."),
		unsupported(OptionDetectLanguage, TypeBool, "Detect language", "SpeechKit sends an explicit language (or \"multi\" for code-switching) and never requests Deepgram's detection."),
		native(OptionPunctuation, TypeBool, "Punctuation", "punctuate", "https://developers.deepgram.com/docs/punctuation"),
		native(OptionSmartFormat, TypeBool, "Smart format", "smart_format", "https://developers.deepgram.com/docs/smart-format"),
		native(OptionDictation, TypeBool, "Dictation punctuation", "dictation", "https://developers.deepgram.com/docs/dictation"),
		native(OptionFillerWords, TypeBool, "Filler words", "filler_words", "https://developers.deepgram.com/docs/filler-words"),
		native(OptionNumerals, TypeBool, "Numerals", "numerals", "https://developers.deepgram.com/docs/numerals"),
		native(OptionVocabularyBias, TypeBool, "Use vocabulary bias", "keyterm", "https://developers.deepgram.com/docs/keyterm"),
		native(OptionKeyterms, TypeStringList, "Static keyterms", "keyterm", "https://developers.deepgram.com/docs/keyterm"),
		native(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "diarize_model", "https://developers.deepgram.com/docs/diarization"),
		native(OptionEndpointingMs, TypeInt, "Endpointing", "endpointing", "https://developers.deepgram.com/docs/endpointing"),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "Deepgram Listen uses keyterms/keywords for vocabulary bias."),
		unsupported(OptionTimestamps, TypeBool, "Word timestamps", "Deepgram returns word timing in verbose alternatives but SpeechKit does not expose it as a global toggle yet."),
	})
}

// openAIDirectSTTManifest is the OpenAI API's own transcription manifest:
// gpt-transcribe adds native keywords and candidate languages on top of the
// shared OpenAI-compatible request shape.
func openAIDirectSTTManifest() ProviderOptionManifest {
	const evidence = "https://developers.openai.com/api/docs/models/gpt-transcribe"
	m := openAISTTManifest("openai", "OpenAI", []string{"stt.openai.gpt-transcribe"}, evidence)
	for i, opt := range m.Options {
		if opt.ID == OptionKeyterms {
			m.Options[i] = native(OptionKeyterms, TypeStringList, "Native keywords", "keywords", evidence)
		}
	}
	m.Options = append(m.Options, native(OptionLanguageHints, TypeStringList, "Candidate languages", "languages", evidence))
	return m
}

// OpenAICompatibleSTTManifest describes the shipped generic multipart adapter's
// language and prompt serialization under a host's provider identity. It does
// not assert native keyword support; concrete models may supply their own
// definition to ResolveTranscribeOptionsWithManifest.
func OpenAICompatibleSTTManifest(provider string) ProviderOptionManifest {
	return openAISTTManifest(provider, provider, nil, "https://platform.openai.com/docs/guides/speech-to-text")
}

func openAISTTManifest(provider, label string, profileIDs []string, evidence string) ProviderOptionManifest {
	return manifest(provider, label, ModalitySTT, profileIDs, []OptionSupport{
		languageOption("language", evidence,
			"Multilanguage: OMIT the field. Verified 2026-08-11 against openai/openai-openapi: language is optional and ISO-639-1, supplied only to \"improve accuracy and latency\". There is no auto or multi token -- sending one would be an invalid language code."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "Omit language so the provider auto-detects when supported.", evidence),
		native(OptionPromptHint, TypeString, "Prompt hint", "prompt", evidence),
		unsupported(OptionTimestamps, TypeBool, "Timestamps", "The adapter requests no timestamp granularities and keeps only the transcript text."),
		derived(OptionVocabularyBias, TypeBool, "Use vocabulary bias", "Dictionary terms are rendered into the prompt field.", evidence),
		unsupported(OptionKeyterms, TypeStringList, "Native keyterms", "OpenAI-compatible STT uses prompt hints, not native keyterms."),
		unsupported(OptionPunctuation, TypeBool, "Punctuation", "The transcription request carries no punctuation switch; the model decides."),
		unsupported(OptionSmartFormat, TypeBool, "Smart format", "Formatting is model/provider default for OpenAI-compatible transcription."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch transcription has no server endpointing control."),
		unsupported(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "OpenAI-compatible batch STT does not expose speaker labels in this adapter."),
	})
}

// geminiTranscribeSTTManifest describes the Gemini Transcribe adapter, which
// resolves its options under its own provider name "gemini".
func geminiTranscribeSTTManifest() ProviderOptionManifest {
	const evidence = "https://ai.google.dev/gemini-api/docs/models/gemini-transcribe-1"
	return manifest("gemini", "Gemini Transcribe", ModalitySTT, []string{"stt.google.gemini-3.5-transcribe"}, []OptionSupport{
		languageOption("transcription_config.language_codes", evidence,
			"Multilanguage: OMIT the field. language_codes only steers recognition; left out, Gemini Transcribe detects the language itself, so an unpinned session sends none."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "Omit language_codes so the model detects the language.", evidence),
		native(OptionLanguageHints, TypeStringList, "Candidate languages", "transcription_config.language_codes", evidence),
		native(OptionVocabularyBias, TypeBool, "Use custom vocabulary", "transcription_config.custom_vocabulary", evidence),
		native(OptionKeyterms, TypeStringList, "Custom vocabulary", "transcription_config.custom_vocabulary", evidence),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "Gemini Transcribe takes custom vocabulary, not a free-text prompt."),
		unsupported(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "The adapter runs smart mode, which does not return speaker annotations."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch transcription has no server endpointing control."),
	})
}

func googleSTTManifest() ProviderOptionManifest {
	return manifest("google", "Google Speech-to-Text", ModalitySTT, []string{"stt.google.latest-long", "stt.google.latest-long-diarization", "stt.google.chirp-3"}, []OptionSupport{
		languageOption("languageCode", "https://docs.cloud.google.com/speech-to-text/docs/multiple-languages",
			"Multilanguage: NOT open-ended. Verified 2026-08-11: v2 takes a language_codes LIST and \"You can list up to three languages for automatic language recognition\"; there is no auto value, and v1 requires a languageCode. Google therefore cannot express unconstrained multilanguage and needs candidate languages. RESOLVED by candidate list rather than by exclusion (adapter googleLanguageCodes): English carries the request as the primary code and a language the user configured rides along in alternativeLanguageCodes, so mixed speech resolves to whichever fits. Omitting the field is not an option here -- it produced an invalid request, which is why the sentinel is translated per provider."),
		unsupported(OptionDetectLanguage, TypeBool, "Detect language", "SpeechKit's v1 REST adapter uses one languageCode; multi-language alternatives are not wired yet."),
		native(OptionPunctuation, TypeBool, "Automatic punctuation", "enableAutomaticPunctuation", "https://docs.cloud.google.com/speech-to-text/docs/reference/rest/v1/RecognitionConfig"),
		native(OptionVocabularyBias, TypeBool, "Use vocabulary bias", "speechContexts.phrases", "https://docs.cloud.google.com/speech-to-text/docs/reference/rest/v1/RecognitionConfig"),
		native(OptionKeyterms, TypeStringList, "Phrase hints", "speechContexts.phrases", "https://docs.cloud.google.com/speech-to-text/docs/reference/rest/v1/RecognitionConfig"),
		native(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "diarizationConfig", "https://docs.cloud.google.com/speech-to-text/docs/reference/rest/v1/RecognitionConfig"),
		native(OptionTimestamps, TypeBool, "Word timestamps", "enableWordTimeOffsets", "https://docs.cloud.google.com/speech-to-text/docs/reference/rest/v1/RecognitionConfig"),
		unsupported(OptionSmartFormat, TypeBool, "Smart format", "Google STT v1 does not expose a Deepgram-style smart_format switch."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch recognition has no server endpointing control."),
	})
}

func azureSpeechSTTManifest() ProviderOptionManifest {
	const evidence = "https://learn.microsoft.com/azure/ai-services/speech-service/mai-transcribe"
	return manifest("foundry", "Azure Speech (Foundry)", ModalitySTT, []string{"stt.foundry.mai-transcribe-2"}, []OptionSupport{
		languageOption("locales", evidence, "The fast-transcription adapter sends a short locale only when one is pinned; multilanguage omits locales."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "Omit locales so the model detects the language.", evidence),
		native(OptionVocabularyBias, TypeBool, "Use phrase hints", "phraseList.phrases", evidence),
		native(OptionKeyterms, TypeStringList, "Phrase hints", "phraseList.phrases", evidence),
		native(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "diarization.enabled", evidence),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "The fast-transcription adapter sends phraseList, not a free-text prompt."),
		unsupported(OptionTimestamps, TypeBool, "Timestamps", "The adapter configures none/segment/word through its Timestamps field, not this boolean option."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "The fast-transcription adapter serves batch requests only."),
	})
}

func assemblyAISTTManifest() ProviderOptionManifest {
	return manifest("assemblyai", "AssemblyAI", ModalitySTT, []string{"stt.assemblyai.universal", "stt.assemblyai.universal-diarization"}, []OptionSupport{
		languageOption("language_code", "https://www.assemblyai.com/docs/api-reference/transcripts/submit",
			"Multilanguage: OMIT language_code. Verified 2026-08-11: \"If you dont specify a language, its detected automatically\", and language_detection \"is applied automatically when you dont specify a language_code\" (default true). True in-file code-switching is separate: language_codes plus language_detection_options.code_switching, and one of the values must be en."),
		native(OptionDetectLanguage, TypeBool, "Detect language", "language_detection", "https://www.assemblyai.com/docs/api-reference/transcripts/submit"),
		native(OptionPunctuation, TypeBool, "Punctuation", "punctuate", "https://www.assemblyai.com/docs/api-reference/transcripts/submit"),
		native(OptionSmartFormat, TypeBool, "Format text", "format_text", "https://www.assemblyai.com/docs/api-reference/transcripts/submit"),
		native(OptionContextPrompt, TypeString, "Context prompt", "prompt", "https://www.assemblyai.com/docs/streaming/prompting-and-keyterms"),
		native(OptionPrivacyRedaction, TypeBool, "PII redaction", "redact_pii", "https://www.assemblyai.com/docs/pre-recorded-audio/pii-redaction"),
		native(OptionVoiceFocus, TypeBool, "Voice focus", "voice_focus", "https://www.assemblyai.com/docs/speech-to-text/voice-focus"),
		native(OptionMedicalDomain, TypeBool, "Medical domain", "domain=medical-v1", "https://www.assemblyai.com/blog/introducing-medical-mode"),
		native(OptionSpeakerDiarization, TypeBool, "Speaker labels", "speaker_labels", "https://www.assemblyai.com/docs/pre-recorded-audio/label-speakers"),
		native(OptionVocabularyBias, TypeBool, "Use keyterms prompting", "keyterms_prompt", "https://www.assemblyai.com/docs/pre-recorded-audio/universal-3-pro/prompting"),
		native(OptionKeyterms, TypeStringList, "Native keyterms", "keyterms_prompt", "https://www.assemblyai.com/docs/pre-recorded-audio/universal-3-pro/prompting"),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Pre-recorded transcription has no endpointing control."),
	})
}

// mistralSTTManifest describes the Mistral AI (Voxtral) batch transcription
// adapter (https://docs.mistral.ai/capabilities/audio_transcription).
func mistralSTTManifest() ProviderOptionManifest {
	const evidence = "https://docs.mistral.ai/capabilities/audio_transcription"
	return manifest("mistral", "Mistral AI", ModalitySTT, []string{"stt.mistral.voxtral-mini-transcribe-3", "stt.mistral.voxtral-small-transcribe-3"}, []OptionSupport{
		languageOption("language", evidence,
			"Multilanguage: OMIT the field; Voxtral then detects the language. A pinned locale is reduced to its ISO primary subtag (de-DE becomes de). Verified live 2026-12-18 on the EU endpoint."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "Omit language so the model detects it.", evidence),
		support(OptionVocabularyBias, TypeBool, "Use vocabulary bias", SupportNative, "context_bias", evidence,
			"Dictionary terms are sent as repeated context_bias fields."),
		support(OptionKeyterms, TypeStringList, "Context bias", SupportNative, "context_bias", evidence,
			"One context_bias field per term, at most 100 terms. Never sent as a prompt."),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "Voxtral transcription takes context_bias terms, not a free-text prompt."),
		unsupported(OptionTimestamps, TypeBool, "Timestamps", "The adapter requests no timestamp granularities and keeps only the transcript text."),
		unsupported(OptionPunctuation, TypeBool, "Punctuation", "The transcription request carries no punctuation switch; the model decides."),
		unsupported(OptionSmartFormat, TypeBool, "Smart format", "The model formats its transcript; there is no switch."),
		unsupported(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "Mistral offers diarize with segment timestamps on the transcription API; the SpeechKit adapter does not map it to speaker turns yet."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch transcription has no server endpointing control."),
	})
}

// mistralTTSManifest describes the Mistral AI Voxtral text-to-speech adapter
// (https://docs.mistral.ai/capabilities/audio/text_to_speech).
func mistralTTSManifest() ProviderOptionManifest {
	const evidence = "https://docs.mistral.ai/capabilities/audio/text_to_speech"
	return manifest("mistral", "Mistral AI", ModalityTTS, []string{"tts.mistral.voxtral-mini-tts-3"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "voice", evidence),
		derived(OptionLanguage, TypeString, "Language", "A preset voice carries its language (GET /v1/audio/voices lists them); the request has no language field.", evidence),
		support(OptionAudioFormat, TypeString, "Audio format", SupportNative, "response_format", evidence,
			"mp3 and wav map directly; pcm is the WAV payload without its header (24 kHz, mono, 16-bit); opus is not offered and falls back to mp3."),
		unsupported(OptionSpeed, TypeFloat, "Speed", "The Voxtral TTS request has no speed control."),
	})
}

func openRouterSTTManifest() ProviderOptionManifest {
	return manifest("openrouter", "OpenRouter", ModalitySTT, []string{"stt.openrouter.gpt-transcribe"}, []OptionSupport{
		languageOption("language", "https://openrouter.ai/api/v1/models/openai/whisper-1/endpoints",
			"Multilanguage: OMIT the field, inferred from OpenAI schema compatibility. STILL DERIVED, NOT VENDOR-VERIFIED. Re-checked 2026-08-12: OpenRouter still publishes no audio-transcription reference (the previously cited docs path now 404s, and the API overview documents only chat/completions and generation). What the API itself confirms: openai/whisper-1 exists with modality audio->transcription, input audio, output transcription, priced at 0.006, described as supporting \"transcription and translation across 50+ languages\". The live roundtrip is blocked, not skipped: the account's credits are exhausted (usage 5.19 of 5 total, so transcription requests return HTTP 402) and OpenRouter offers no free transcription model. Gated by TestOpenRouterLiveMultilanguageRoundtrip, which runs as soon as the balance allows."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "Omit language to let the routed model detect when supported.", "https://openrouter.ai/api/v1/models/openai/whisper-1/endpoints"),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "The current OpenRouter adapter uses the JSON transcription endpoint without prompt."),
		unsupported(OptionKeyterms, TypeStringList, "Native keyterms", "No native keyterm mapping is exposed by the current adapter."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch transcription has no server endpointing control."),
	})
}

func huggingFaceSTTManifest() ProviderOptionManifest {
	return manifest("huggingface", "Hugging Face", ModalitySTT, []string{"stt.routed.whisper-large-v3"}, []OptionSupport{
		derived(OptionLanguage, TypeString, "Language", "No language parameter exists: the routed HF ASR payload is raw audio, and the response carries no language either. The reported label therefore echoes what was asked for, or the multilanguage sentinel when nothing was pinned -- never an inferred locale. It used to default to \"de\", which mislabelled every unpinned transcript and pulled a German customization dictionary onto speech in any language.", "https://huggingface.co/docs/inference-providers/tasks/automatic-speech-recognition"),
		unsupported(OptionDetectLanguage, TypeBool, "Detect language", "Model/provider default."),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "The current HF routed ASR adapter posts raw audio only."),
		unsupported(OptionKeyterms, TypeStringList, "Native keyterms", "No native keyterm mapping is exposed by the current adapter."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch transcription has no server endpointing control."),
	})
}

func localSTTManifest() ProviderOptionManifest {
	return manifest("local", "Local STT", ModalitySTT, []string{"stt.local.whispercpp"}, []OptionSupport{
		// The bundled whisper-server speaks the OpenAI multipart shape, so both
		// values travel as their own request fields rather than being folded
		// into some other parameter.
		languageOption("language", "https://github.com/ggerganov/whisper.cpp/blob/master/examples/server/README.md",
			"Multilanguage: send the literal auto. Verified 2026-08-11: the server help reads \"-l LANG, --language LANG [en] spoken language (auto for auto-detect)\" -- the DEFAULT IS ENGLISH, so omitting the field pins English instead of detecting. This is why the sentinel is translated per provider rather than normalized away."),
		native(OptionPromptHint, TypeString, "Prompt hint", "prompt", "https://github.com/ggerganov/whisper.cpp"),
		derived(OptionVocabularyBias, TypeBool, "Use vocabulary bias", "Dictionary terms are rendered into the prompt field.", "https://github.com/ggerganov/whisper.cpp"),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Local batch transcription uses SpeechKit VAD/recording controls."),
	})
}

// LocalParakeetSTTManifest describes the built-in local provider when its
// model is a sherpa-onnx Parakeet directory served by speechkit-stt-sherpa.
// It shares the provider id "local" with [localSTTManifest] (one local runtime
// runs at a time), so it is not in [DefaultManifests]; the local provider
// resolves Parakeet requests against it directly.
func LocalParakeetSTTManifest() ProviderOptionManifest {
	const evidence = "https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3"
	return manifest("local", "Local STT (Parakeet)", ModalitySTT, []string{"stt.local.parakeet"}, []OptionSupport{
		languageOption("language", evidence,
			"Multilanguage: send the literal auto. Parakeet detects which of its 25 European languages is spoken and cannot be pinned; a pinned language outside them is refused by speechkit-stt-sherpa instead of transcribed wrongly. The English-only Bark 3.0 and Phonon-2.5 English variants refuse every pinned language other than English."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "The model always detects the spoken language.", evidence),
		support(OptionKeyterms, TypeStringList, "Keyterms", SupportNative, "keyterm", evidence,
			"One keyterm field per term. The Phonon-2.5 engine boosts them in its greedy decoder; the sherpa-onnx Parakeet models ignore them (sherpa-onnx reads hotwords only in its beam search, which drops speech on Parakeet TDT)."),
		support(OptionVocabularyBias, TypeBool, "Use vocabulary bias", SupportNative, "keyterm", evidence,
			"Dictionary terms are sent as keyterm fields and boosted by Phonon-2.5; Replacements still apply to every Parakeet transcript."),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "Parakeet does not condition on a text prompt."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Local batch transcription uses SpeechKit VAD/recording controls."),
	})
}

// xaiSTTManifest describes the xAI batch transcription adapter
// (https://docs.x.ai/developers/model-capabilities/audio/speech-to-text).
func xaiSTTManifest() ProviderOptionManifest {
	const evidence = "https://docs.x.ai/developers/model-capabilities/audio/speech-to-text"
	return manifest("xai", "xAI Grok Voice Transcribe", ModalitySTT, []string{"stt.xai.grok-transcribe"}, []OptionSupport{
		languageOption("language", evidence,
			"Multilanguage: OMIT the field; xAI then transcribes in the spoken language. Verified live 2026-10-16: German audio sent without a language still transcribes as German, but the answer labels it language=en, so SpeechKit never reads the answer's language field and reports the multilanguage sentinel instead."),
		derived(OptionDetectLanguage, TypeBool, "Detect language", "Omit language so the model detects it.", evidence),
		support(OptionSmartFormat, TypeBool, "Inverse text normalization", SupportNative, "format", evidence,
			"Spoken forms become written forms (currency, numbers). xAI requires a language with it, so SpeechKit sends it only when a language is pinned."),
		native(OptionFillerWords, TypeBool, "Filler words", "filler_words", evidence),
		support(OptionVocabularyBias, TypeBool, "Use vocabulary bias", SupportNative, "keyterm", evidence,
			"Dictionary terms are sent as keyterm fields."),
		support(OptionKeyterms, TypeStringList, "Keyterms", SupportNative, "keyterm", evidence,
			"One keyterm field per term; xAI accepts at most 100 terms of 50 characters, and SpeechKit drops longer terms."),
		unsupported(OptionPromptHint, TypeString, "Prompt hint", "xAI takes keyterms, not a free-text prompt."),
		unsupported(OptionSpeakerDiarization, TypeBool, "Speaker diarization", "xAI offers diarize on the REST endpoint; the SpeechKit adapter does not map it to speaker turns yet."),
		unsupported(OptionTimestamps, TypeBool, "Word timestamps", "xAI returns word timings, but SpeechKit's word list carries per-word confidence, which xAI does not report."),
		unsupported(OptionEndpointingMs, TypeInt, "Endpointing", "Batch transcription has no server endpointing control."),
	})
}

// xaiTTSManifest describes the xAI Grok Voice text-to-speech adapter
// (https://docs.x.ai/developers/model-capabilities/audio/text-to-speech).
func xaiTTSManifest() ProviderOptionManifest {
	const evidence = "https://docs.x.ai/developers/model-capabilities/audio/text-to-speech"
	return manifest("xai", "xAI Grok Voice", ModalityTTS, []string{"tts.xai.grok-voice"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "voice_id", evidence),
		support(OptionLanguage, TypeString, "Language", SupportNative, "language", evidence,
			"xAI requires the field: SpeechKit sends the closest supported BCP-47 code, or auto when the locale is unset or unsupported. Every voice speaks every language."),
		support(OptionSpeed, TypeFloat, "Speed", SupportNative, "speed", evidence,
			"xAI accepts 0.7 to 1.5; SpeechKit clamps to that range."),
		support(OptionAudioFormat, TypeString, "Audio format", SupportNative, "output_format.codec", evidence,
			"mp3, wav and pcm map to the same codec at 24 kHz; opus is not offered and falls back to mp3."),
	})
}

func deepgramTTSManifest() ProviderOptionManifest {
	return manifest("deepgram", "Deepgram", ModalityTTS, []string{"tts.deepgram.aura-2"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "model", "https://developers.deepgram.com/docs/tts-models"),
		native(OptionAudioFormat, TypeString, "Audio format", "encoding/container", "https://developers.deepgram.com/docs/tts-encoding"),
		derived(OptionLanguage, TypeString, "Language", "Voice/model selection derives language.", "https://developers.deepgram.com/docs/tts-models"),
		unsupported(OptionSpeed, TypeFloat, "Speed", "Deepgram Aura-2 does not expose SpeechKit's generic speed control in this adapter."),
	})
}

func openAITTSManifest() ProviderOptionManifest {
	return manifest("openai", "OpenAI", ModalityTTS, []string{"tts.openai.gpt-4o-mini-tts"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "voice", "https://developers.openai.com/api/docs/guides/text-to-speech"),
		native(OptionSpeed, TypeFloat, "Speed", "speed", "https://developers.openai.com/api/docs/guides/text-to-speech"),
		native(OptionAudioFormat, TypeString, "Audio format", "response_format", "https://developers.openai.com/api/docs/guides/text-to-speech"),
	})
}

func geminiTTSManifest() ProviderOptionManifest {
	const evidence = "https://ai.google.dev/gemini-api/docs/speech-generation"
	return manifest("gemini", "Gemini TTS", ModalityTTS, []string{"tts.google.gemini-3.8-tts"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "generation_config.speech_config[].voice", evidence),
		native(OptionLanguage, TypeString, "Language", "generation_config.speech_config[].language", evidence),
		derived(OptionAudioFormat, TypeString, "Audio format", "The unary response is WAV; SpeechKit strips the header when PCM is asked for.", evidence),
		unsupported(OptionSpeed, TypeFloat, "Speed", "Gemini TTS steers pacing through speech metadata, not a numeric rate."),
	})
}

func googleTTSManifest() ProviderOptionManifest {
	return manifest("google", "Google Text-to-Speech", ModalityTTS, []string{"tts.google.studio-o-de"}, []OptionSupport{
		native(OptionLanguage, TypeString, "Language", "voice.languageCode", "https://cloud.google.com/text-to-speech/docs/reference/rest/v1/text/synthesize"),
		native(OptionVoice, TypeString, "Voice", "voice.name", "https://cloud.google.com/text-to-speech/docs/reference/rest/v1/text/synthesize"),
		native(OptionSpeed, TypeFloat, "Speed", "audioConfig.speakingRate", "https://cloud.google.com/text-to-speech/docs/reference/rest/v1/text/synthesize"),
		native(OptionAudioFormat, TypeString, "Audio format", "audioConfig.audioEncoding", "https://cloud.google.com/text-to-speech/docs/reference/rest/v1/text/synthesize"),
	})
}

func huggingFaceTTSManifest() ProviderOptionManifest {
	return manifest("huggingface", "Hugging Face", ModalityTTS, []string{"tts.huggingface.parler-multilingual"}, []OptionSupport{
		// Parler-style models take a natural-language voice description; the
		// adapter maps SpeechKit language to a canned description when voice
		// is unset, and sends an explicit voice string as parameters.description.
		derived(OptionLanguage, TypeString, "Language", "Locale selects a canned parameters.description when no explicit voice is set. Adapter-wired 2026-08-25; live roundtrip pending.", "https://huggingface.co/docs/api-inference/tasks/text-to-speech"),
		native(OptionVoice, TypeString, "Voice description", "description", "https://huggingface.co/docs/api-inference/tasks/text-to-speech"),
		unsupported(OptionSpeed, TypeFloat, "Speed", "Hugging Face Inference TTS does not expose SpeechKit's generic speed control in this adapter."),
		unsupported(OptionAudioFormat, TypeString, "Audio format", "The response Content-Type labels the payload; the request does not select encoding."),
	})
}

func sherpaPiperTTSManifest() ProviderOptionManifest {
	return manifest("sherpa_piper", "Local voices (sherpa-onnx Piper)", ModalityTTS, []string{"tts.local.sherpa-piper"}, []OptionSupport{
		derived(OptionLanguage, TypeString, "Language", "A German locale selects the bundled Ramona voice; every other locale selects LJSpeech.", "https://github.com/k2-fsa/sherpa-onnx"),
		derived(OptionVoice, TypeString, "Voice", "An explicit voice id overrides the locale when it names one of the bundled voices.", "https://github.com/k2-fsa/sherpa-onnx"),
		derived(OptionSpeed, TypeFloat, "Speed", "Passed to sherpa-onnx as the speech-speed multiplier (1 keeps the trained pace).", "https://github.com/k2-fsa/sherpa-onnx"),
		unsupported(OptionAudioFormat, TypeString, "Audio format", "The sidecar always returns 16-bit PCM WAV."),
	})
}

func piperTTSManifest() ProviderOptionManifest {
	return manifest("piper", "Piper Local TTS", ModalityTTS, []string{"tts.local.piper"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice model", "--model", "https://github.com/rhasspy/piper"),
		derived(OptionLanguage, TypeString, "Language", "Locale selects a default .onnx voice from the configured Piper voice map when voice is unset. Adapter-wired 2026-08-25.", "https://github.com/rhasspy/piper"),
		unsupported(OptionSpeed, TypeFloat, "Speed", "Piper length-scale is not exposed through the current SpeechKit adapter."),
		unsupported(OptionAudioFormat, TypeString, "Audio format", "Piper always emits WAV via --output_file -."),
	})
}

func deepgramVoiceAgentManifest() ProviderOptionManifest {
	return manifest("deepgram", "Deepgram Voice Agent", ModalityVoiceAgent, []string{"realtime.deepgram.voice-agent"}, []OptionSupport{
		derived(OptionLanguage, TypeString, "Language", "Deepgram deprecated agent.language; Flux takes the session locale through language_hints instead.", "https://developers.deepgram.com/docs/configure-voice-agent"),
		native(OptionLanguageHints, TypeStringList, "Language hints", "agent.listen.provider.language_hints", "https://developers.deepgram.com/docs/multilingual-voice-agent"),
		native(OptionKeyterms, TypeStringList, "Listen keyterms", "agent.listen.provider.keyterms", "https://developers.deepgram.com/docs/voice-agent-settings"),
		native(OptionVoice, TypeString, "Speak model", "agent.speak.provider.model", "https://developers.deepgram.com/docs/voice-agent-tts-models"),
		native(OptionSpeed, TypeFloat, "Speak speed", "agent.speak.provider.speed", "https://developers.deepgram.com/docs/voice-agent-tts-models"),
		native(OptionContextPrompt, TypeString, "Context prompt", "agent.think.prompt", "https://developers.deepgram.com/docs/voice-agent-settings"),
		// Flux performs endpointing inside the model; the thresholds tune it
		// rather than switching it on or off.
		native(OptionTurnDetection, TypeFloat, "Turn detection confidence", "agent.listen.provider.eot_threshold", "https://developers.deepgram.com/docs/configure-voice-agent"),
		native(OptionEndpointingMs, TypeInt, "End-of-turn timeout", "agent.listen.provider.eot_timeout_ms", "https://developers.deepgram.com/docs/configure-voice-agent"),
		unsupported(OptionResume, TypeBool, "Session resume", "Deepgram Voice Agent resume is not exposed through the current SpeechKit adapter."),
		unsupported(OptionPrivacyRedaction, TypeBool, "PII redaction", "Deepgram Voice Agent redaction is not exposed through the current SpeechKit adapter."),
		unsupported(OptionVoiceFocus, TypeBool, "Voice focus", "Deepgram Voice Agent has no AssemblyAI-style voice_focus switch in SpeechKit."),
		unsupported(OptionMedicalDomain, TypeBool, "Medical domain", "Deepgram medical-domain routing is not exposed through the current SpeechKit Voice Agent adapter."),
		unsupported(OptionReasoningEffort, TypeString, "Reasoning effort", "Deepgram Voice Agent reasoning is controlled by the configured think provider/model."),
		unsupported(OptionTranslation, TypeBool, "Translation", "Realtime translation is not exposed through the current SpeechKit Deepgram adapter."),
		unsupported(OptionTranscriptionOnly, TypeBool, "Transcription only", "Use Deepgram STT/Flux, not the full Voice Agent adapter, for transcription-only hosts."),
	})
}

func assemblyAIVoiceAgentManifest() ProviderOptionManifest {
	return manifest("assemblyai", "AssemblyAI Voice Agent", ModalityVoiceAgent, []string{"realtime.assemblyai.voice-agent"}, []OptionSupport{
		native(OptionKeyterms, TypeStringList, "Input keyterms", "session.input.keyterms", "https://www.assemblyai.com/docs/voice-agents/voice-agent-api/session-configuration"),
		native(OptionVoice, TypeString, "Voice", "session.output.voice", "https://www.assemblyai.com/docs/voice-agents/voice-agent-api/session-configuration"),
		native(OptionTurnDetection, TypeBool, "Turn detection", "session.input.turn_detection", "https://www.assemblyai.com/docs/voice-agents/voice-agent-api/session-configuration"),
		native(OptionContextPrompt, TypeString, "Context prompt", "session.system_prompt", "https://www.assemblyai.com/docs/voice-agents/voice-agent-api/session-configuration"),
		native(OptionResume, TypeBool, "Session resume", "session.resume", "https://www.assemblyai.com/docs/voice-agents/voice-agent-api/events-reference"),
		derived(OptionLanguage, TypeString, "Language", "AssemblyAI Voice Agent infers language from audio and prompt context.", "https://www.assemblyai.com/docs/voice-agents/voice-agent-api"),
		unsupported(OptionLanguageHints, TypeStringList, "Language hints", "AssemblyAI Voice Agent uses audio and prompt context rather than explicit language_hints."),
		unsupported(OptionPrivacyRedaction, TypeBool, "PII redaction", "AssemblyAI Voice Agent PII redaction is not exposed through the current SpeechKit adapter."),
		unsupported(OptionVoiceFocus, TypeBool, "Voice focus", "AssemblyAI Voice Agent voice_focus is not exposed through the current SpeechKit adapter."),
		unsupported(OptionMedicalDomain, TypeBool, "Medical domain", "AssemblyAI Voice Agent medical-domain routing is not exposed through the current SpeechKit adapter."),
		unsupported(OptionReasoningEffort, TypeString, "Reasoning effort", "AssemblyAI Voice Agent reasoning is controlled by its session configuration and prompt."),
		unsupported(OptionTranslation, TypeBool, "Translation", "Realtime translation is not exposed through the current SpeechKit AssemblyAI adapter."),
		unsupported(OptionTranscriptionOnly, TypeBool, "Transcription only", "Use AssemblyAI streaming STT, not the full Voice Agent adapter, for transcription-only hosts."),
	})
}

func geminiVoiceAgentManifest() ProviderOptionManifest {
	return manifest("google", "Gemini Live", ModalityVoiceAgent, []string{"realtime.google.gemini-native-audio", "realtime.google.gemini-live-translate"}, []OptionSupport{
		derived(OptionLanguage, TypeString, "Language", "SpeechKit injects locale guidance into the system instruction.", "https://ai.google.dev/gemini-api/docs/live-guide"),
		native(OptionVoice, TypeString, "Voice", "speechConfig.voiceConfig", "https://ai.google.dev/gemini-api/docs/live-guide"),
		native(OptionTurnDetection, TypeBool, "Turn detection", "realtimeInputConfig.automaticActivityDetection", "https://ai.google.dev/gemini-api/docs/live-guide"),
		native(OptionContextPrompt, TypeString, "Context prompt", "systemInstruction", "https://ai.google.dev/gemini-api/docs/live-guide"),
		native(OptionReasoningEffort, TypeString, "Reasoning effort", "thinkingConfig.thinkingLevel", "https://ai.google.dev/gemini-api/docs/live-api/capabilities"),
		native(OptionKeyterms, TypeStringList, "Custom vocabulary", "inputAudioTranscription.customVocabulary", "https://ai.google.dev/gemini-api/docs/live-api/live-transcribe"),
		native(OptionResume, TypeBool, "Session resume", "sessionResumption", "https://ai.google.dev/gemini-api/docs/live-api/capabilities"),
		native(OptionTranslation, TypeBool, "Translation", "translationConfig", "https://ai.google.dev/gemini-api/docs/models/gemini-4-live-translate"),
		unsupported(OptionLanguageHints, TypeStringList, "Language hints", "Gemini Live uses prompt/locale guidance rather than native language_hints."),
		unsupported(OptionPrivacyRedaction, TypeBool, "PII redaction", "Gemini Live PII redaction is not exposed through the current SpeechKit adapter."),
		unsupported(OptionVoiceFocus, TypeBool, "Voice focus", "Gemini Live has no AssemblyAI-style voice_focus switch."),
		unsupported(OptionMedicalDomain, TypeBool, "Medical domain", "Gemini Live medical-domain routing is not exposed through the current SpeechKit adapter."),
		unsupported(OptionTranscriptionOnly, TypeBool, "Transcription only", "Gemini Live transcription-only sessions are not exposed through the current SpeechKit adapter."),
	})
}

// openAILiveVoiceAgentManifest describes the GPT-Live adapter: the voice layer
// takes a built-in voice and instructions, and the delegated backend model the
// reasoning effort.
func openAILiveVoiceAgentManifest() ProviderOptionManifest {
	const evidence = "https://developers.openai.com/api/docs/models/gpt-live-1.1"
	return manifest("gpt-live", "OpenAI GPT-Live", ModalityVoiceAgent, []string{"realtime.openai.gpt-live-1"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "session.audio.output.voice", evidence),
		native(OptionContextPrompt, TypeString, "Context prompt", "session.instructions", evidence),
		native(OptionReasoningEffort, TypeString, "Reasoning effort", "session.delegation.responses.reasoning.effort", evidence),
		unsupported(OptionTurnDetection, TypeBool, "Turn detection", "GPT-Live is full duplex; the session exposes no turn-detection control."),
		unsupported(OptionLanguageHints, TypeStringList, "Language hints", "The GPT-Live session config has no language field."),
		unsupported(OptionResume, TypeBool, "Session resume", "GPT-Live sessions are not resumable through this adapter."),
	})
}

// xaiVoiceAgentManifest describes the Grok Voice adapter
// (https://docs.x.ai/developers/model-capabilities/audio/speech-to-speech).
func xaiVoiceAgentManifest() ProviderOptionManifest {
	const evidence = "https://docs.x.ai/developers/model-capabilities/audio/speech-to-speech"
	return manifest("xai", "xAI Grok Voice", ModalityVoiceAgent, []string{"realtime.xai.grok-voice"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "session.voice", evidence),
		native(OptionTurnDetection, TypeBool, "Turn detection", "session.turn_detection", evidence),
		native(OptionContextPrompt, TypeString, "Context prompt", "session.instructions", evidence),
		native(OptionReasoningEffort, TypeString, "Reasoning effort", "session.reasoning.effort", evidence),
		unsupported(OptionEndpointingMs, TypeInt, "Silence duration", "Grok server VAD exposes no silence-duration tuning."),
		unsupported(OptionLanguageHints, TypeStringList, "Language hints", "Grok transcription language hints are not exposed through the current SpeechKit adapter."),
		unsupported(OptionResume, TypeBool, "Session resume", "Grok session resumption is not exposed through the current SpeechKit adapter."),
		unsupported(OptionTranslation, TypeBool, "Translation", "Realtime translation is not exposed through the current SpeechKit xAI adapter."),
		unsupported(OptionTranscriptionOnly, TypeBool, "Transcription only", "Grok transcription-only sessions are not exposed through the current SpeechKit adapter."),
	})
}

func openAIVoiceAgentManifest() ProviderOptionManifest {
	return manifest("openai", "OpenAI Realtime", ModalityVoiceAgent, []string{"realtime.openai.gpt-realtime-2"}, []OptionSupport{
		native(OptionVoice, TypeString, "Voice", "audio.output.voice", "https://platform.openai.com/docs/guides/realtime"),
		native(OptionTurnDetection, TypeBool, "Turn detection", "audio.input.turn_detection", "https://platform.openai.com/docs/guides/realtime"),
		native(OptionEndpointingMs, TypeInt, "Silence duration", "silence_duration_ms", "https://platform.openai.com/docs/guides/realtime"),
		native(OptionDetectLanguage, TypeBool, "Input transcription", "audio.input.transcription", "https://platform.openai.com/docs/guides/realtime-transcription"),
		native(OptionPromptHint, TypeString, "Input transcription prompt", "audio.input.transcription.prompt", "https://platform.openai.com/docs/guides/realtime-transcription"),
		derived(OptionKeyterms, TypeStringList, "Vocabulary terms", "Rendered into audio.input.transcription.prompt when no explicit prompt hint is set.", "https://platform.openai.com/docs/guides/realtime-transcription"),
		native(OptionContextPrompt, TypeString, "Context prompt", "instructions", "https://platform.openai.com/docs/guides/realtime"),
		native(OptionReasoningEffort, TypeString, "Reasoning effort", "reasoning.effort", "https://platform.openai.com/docs/guides/realtime-models-prompting"),
		unsupported(OptionLanguageHints, TypeStringList, "Language hints", "OpenAI Realtime language hints are not exposed through the current SpeechKit adapter."),
		unsupported(OptionResume, TypeBool, "Session resume", "OpenAI Realtime resumable reconnect is not exposed through the current SpeechKit adapter."),
		unsupported(OptionPrivacyRedaction, TypeBool, "PII redaction", "OpenAI Realtime PII redaction is not exposed through the current SpeechKit adapter."),
		unsupported(OptionVoiceFocus, TypeBool, "Voice focus", "OpenAI Realtime has no AssemblyAI-style voice_focus switch."),
		unsupported(OptionMedicalDomain, TypeBool, "Medical domain", "OpenAI Realtime medical-domain routing is not exposed through the current SpeechKit adapter."),
		unsupported(OptionTranslation, TypeBool, "Translation", "Realtime translation is not exposed through the current SpeechKit OpenAI adapter."),
		unsupported(OptionTranscriptionOnly, TypeBool, "Transcription only", "OpenAI transcription-only Realtime sessions are not exposed through the current SpeechKit adapter."),
	})
}

func manifest(provider, label, modality string, profileIDs []string, options []OptionSupport) ProviderOptionManifest {
	all := make([]OptionSupport, 0, len(options)+1)
	all = append(all, options...)
	all = append(all, noStoreSupport(provider, modality))
	return ProviderOptionManifest{
		Schema:     SchemaProviderOptions,
		Updated:    ManifestUpdated,
		Provider:   provider,
		Label:      label,
		Modality:   modality,
		ProfileIDs: profileIDs,
		Options:    all,
	}
}

// noStoreSupport states how a provider surface can be kept from retaining
// request content, verified against vendor documentation on 2026-09-04.
//
// It is keyed by provider and modality because the answer is a property of the
// concrete API, not of the vendor: Google Cloud Speech-to-Text and Gemini Live
// are different products under different terms, and a flag SpeechKit sends on
// one surface says nothing about a surface where it does not send it.
//
// The three shapes that exist:
//
//   - native: a per-request flag SpeechKit actually sends.
//   - provider_default: the surface does not retain request content in its
//     default configuration, so there is nothing to send. A runtime on the
//     user's own machine is the trivial case.
//   - unsupported: the posture is an account or project setting, is not
//     verified, or is available but not yet wired on this surface. A retention
//     policy must read this as "cannot assert" and refuse the provider rather
//     than assume the safe answer.
func noStoreSupport(provider, modality string) OptionSupport {
	const (
		label       = "Exclude from training and retention"
		deepgramMIP = "https://developers.deepgram.com/docs/the-deepgram-model-improvement-partnership-program"
	)
	switch provider {
	case "local", "vps", "ollama", "piper", "sherpa_piper":
		return providerDefault(OptionNoStore, TypeBool, label,
			"Runs on this device or on a host the user operates, so no request content reaches a vendor.", "")
	case "deepgram":
		// SpeechKit sends mip_opt_out=true on every Deepgram request that
		// carries customer audio or text — Listen (batch, streaming, Flux),
		// both speak legs, the Voice Agent Settings message and text
		// summarization — regardless of the no_store option. The option
		// therefore stays as an always-on provider default for Deepgram: a
		// caller asking for no_store always gets it, and not asking no
		// longer turns the opt-out off. Opted-out requests are billed at
		// list price without the programme discount.
		return support(OptionNoStore, TypeBool, label, SupportNative, "mip_opt_out", deepgramMIP,
			"Always sent as mip_opt_out=true on every Deepgram request carrying customer content (query parameter; a top-level Settings field for the Voice Agent API), whether or not no_store was requested.")
	case "google":
		if modality == ModalitySTT {
			return providerDefault(OptionNoStore, TypeBool, label,
				"Cloud Speech-to-Text logs no audio or transcripts unless the project opts in to data logging, which is a project setting rather than a request field.",
				"https://docs.cloud.google.com/speech-to-text/docs/v1/data-logging")
		}
		return unsupported(OptionNoStore, TypeBool, label,
			"Gemini Live and Cloud Text-to-Speech carry their own terms; no no-store position is verified for this surface.")
	case "openai":
		return accountLevel(OptionNoStore, TypeBool, label,
			"Zero Data Retention is granted per account and is not a field on the request. /v1/audio/transcriptions is ZDR-eligible; without the grant, abuse-monitoring logs are kept for up to 30 days. The store parameter exists on /v1/responses and /v1/chat/completions, not on these surfaces.",
			"https://developers.openai.com/api/docs/guides/your-data")
	case "assemblyai":
		return accountLevel(OptionNoStore, TypeBool, label,
			"Transcripts are kept until DELETE /v2/transcript/{id} is called, and the model-improvement opt-out is an account setting. SpeechKit could emulate no-store by deleting each transcript after reading it; that is not implemented, so the capability is not claimed.",
			"https://www.assemblyai.com/docs/faq/can-i-delete-the-transcripts-i-have-created-using-the-api")
	default:
		return unsupported(OptionNoStore, TypeBool, label,
			"No per-request no-store flag is verified for this provider.")
	}
}

func native(id OptionID, typ OptionType, label, nativeKey, evidence string) OptionSupport {
	return support(id, typ, label, SupportNative, nativeKey, evidence, "")
}

// languageOption declares a provider's natively supported language option.
//
// It exists because the native key alone does not say how the provider
// expresses MULTILANGUAGE, and that differs per vendor: Deepgram takes a
// literal "multi", whisper.cpp needs "auto" because its default is English,
// and the OpenAI-compatible adapters express it by omitting the field. The
// notes carry that, verified against vendor documentation 2026-08-11.
func languageOption(nativeKey, evidence, multilanguageNotes string) OptionSupport {
	return support(OptionLanguage, TypeString, "Language", SupportNative, nativeKey, evidence, multilanguageNotes)
}

func derived(id OptionID, typ OptionType, label, notes, evidence string) OptionSupport {
	return support(id, typ, label, SupportDerived, "", evidence, notes)
}

func unsupported(id OptionID, typ OptionType, label, notes string) OptionSupport {
	return support(id, typ, label, SupportUnsupported, "", "", notes)
}

// providerDefault declares an option the provider already satisfies without
// being asked, so SpeechKit sends nothing and the guarantee still holds.
func providerDefault(id OptionID, typ OptionType, label, notes, evidence string) OptionSupport {
	return support(id, typ, label, SupportProviderDefault, "", evidence, notes)
}

// accountLevel declares an option that exists at the vendor but only as an
// account or project setting, so a request cannot assert it. It is
// deliberately reported as unsupported: a policy that must guarantee no-store
// has to refuse the provider rather than trust an unverifiable setting.
func accountLevel(id OptionID, typ OptionType, label, notes, evidence string) OptionSupport {
	return support(id, typ, label, SupportUnsupported, "", evidence, notes)
}

func support(id OptionID, typ OptionType, label string, status SupportStatus, nativeKey, evidence, notes string) OptionSupport {
	return OptionSupport{
		ID:          id,
		Status:      status,
		NativeKey:   nativeKey,
		Implemented: true,
		EvidenceURL: evidence,
		Notes:       notes,
		Definition: OptionDefinition{
			ID:       id,
			Label:    label,
			Type:     typ,
			Advanced: id != OptionLanguage,
		},
	}
}
