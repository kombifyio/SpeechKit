package config

// Device/Local-Target configuration types: general app, audio, UI, store,
// vocabulary, customization, speech defaults, assist, and shortcuts.

type StoreConfig struct {
	Backend    string `toml:"backend"` // "sqlite" | "postgres" | registered name
	SQLitePath string `toml:"sqlite_path"`
	// DataRoot pins the directory user content (database, recordings,
	// snapshots, wake-word clips) lives in. Empty means the platform
	// default: %LOCALAPPDATA%\SpeechKit on Windows installs, <exe>\data for
	// portable bundles. A network path is refused. The machine policy pin
	// Storage\DataRoot targets this field.
	DataRoot    string `toml:"data_root"`
	PostgresDSN string `toml:"postgres_dsn"`
	// PostgresRuntimeRole marks a server that serves as a runtime role: no migration at start, the schema must already be current, and
	// the server refuses to start unless its role is NOSUPERUSER and
	// NOBYPASSRLS, owns nothing and holds no DDL, TRUNCATE or SET ROLE. The
	// governed `speechkit-server migrate` step applies the schema with the
	// migration role. Off (the default), a self-hosted server migrates its
	// own database at start.
	PostgresRuntimeRole bool `toml:"postgres_runtime_role"`
	// PostgresEnforceDBContext fails closed on runtime-role Postgres queries
	// that do not carry a verified database context token. Default false
	// during Phase 1/2 expand rollout; enable once the edge proxy issues tokens
	// for 100% of hosted requests and Phase 3 forced RLS is applied.
	PostgresEnforceDBContext bool `toml:"postgres_enforce_db_context"`
	SaveAudio                bool `toml:"save_audio"`
	AudioRetentionDays       int  `toml:"audio_retention_days"`
	MaxAudioStorageMB        int  `toml:"max_audio_storage_mb"`
	// MeetingRetentionDays discards finished meetings older than this many
	// days. Zero, the default, keeps them: a meeting is work someone did, not
	// a by-product, so nothing is thrown away unless it is asked for. Pinned
	// meetings are kept either way.
	MeetingRetentionDays int `toml:"meeting_retention_days"`
	// TranscriptRetentionDays discards dictation and Assist transcripts,
	// Voice Agent conversations and dictation recording sessions (with their
	// audio) older than this many days. Zero, the default, keeps them.
	// Pinned transcripts are kept either way.
	TranscriptRetentionDays int `toml:"transcript_retention_days"`
}

type GeneralConfig struct {
	Language                       string `toml:"language"`
	Hotkey                         string `toml:"hotkey"` // Deprecated: legacy single-hotkey field kept for config file compat. Use DictateHotkey.
	DictateHotkey                  string `toml:"dictate_hotkey"`
	AssistHotkey                   string `toml:"assist_hotkey"`
	VoiceAgentHotkey               string `toml:"voice_agent_hotkey"`
	DictateHotkeyBehavior          string `toml:"dictate_hotkey_behavior"`
	AssistHotkeyBehavior           string `toml:"assist_hotkey_behavior"`
	VoiceAgentHotkeyBehavior       string `toml:"voice_agent_hotkey_behavior"`
	DictateEnabled                 bool   `toml:"dictate_enabled"`
	AssistEnabled                  bool   `toml:"assist_enabled"`
	VoiceAgentEnabled              bool   `toml:"voice_agent_enabled"`
	AutoStartOnLaunch              bool   `toml:"auto_start_on_launch"`
	StartAtLogin                   bool   `toml:"start_at_login"`
	EagerWarmup                    bool   `toml:"eager_warmup"`
	AgentHotkey                    string `toml:"agent_hotkey"`
	AgentMode                      string `toml:"agent_mode"`  // "assist" or "voice_agent" — determines what agent_hotkey triggers
	ActiveMode                     string `toml:"active_mode"` // legacy compat
	HotkeyMode                     string `toml:"hotkey_mode"` // legacy compat for single behavior setting
	AutoStopSilenceMs              int    `toml:"auto_stop_silence_ms"`
	FastModeSilenceMs              int    `toml:"fast_mode_silence_ms"`              // silence threshold for Quick Capture auto-stop
	DictateSilenceTimeoutSec       int    `toml:"dictate_silence_timeout_sec"`       // total silence in seconds before dictate auto-stops; 0 disables
	MaxRecordingSeconds            int    `toml:"max_recording_seconds"`             // hard cap on one dictation/Assist capture, speech or not; <= 0 uses the default (600). Meetings and Quick Notes are not capped.
	DictationIntermediateSegmentMs int    `toml:"dictation_intermediate_segment_ms"` // minimum utterance size before live dictation emits a pause-bounded segment
	DictationProcessingMode        string `toml:"dictation_processing_mode"`         // auto | final_full | segment_batch | provider_stream
	DictationLiveCommit            string `toml:"dictation_live_commit"`             // immediate | phrase | passage. passage waits ~2 sentences before field inject.
	ModelDownloadDir               string `toml:"model_download_dir"`                // Default directory for downloaded local model files
	// AcceptSyntheticHotkeyInput lets input another process synthesised
	// (Windows SendInput, macOS CGEventPost) drive the hotkeys: Voice
	// Access, Voice Control, Switch Control, on-screen keyboards,
	// remote-control sessions and remappers that re-post events. Off by
	// default, because with it on any process of the user can start and stop
	// a recording. config.toml only.
	AcceptSyntheticHotkeyInput bool `toml:"accept_synthetic_hotkey_input"`
}

type AudioConfig struct {
	Backend        string `toml:"backend"`
	InputSource    string `toml:"input_source"` // microphone | system_loopback | mic_and_system
	DeviceID       string `toml:"device_id"`
	DeviceName     string `toml:"device_name"`
	OutputDeviceID string `toml:"output_device_id"`
	SampleRate     int    `toml:"sample_rate"`
	Channels       int    `toml:"channels"`
	FrameSizeMs    int    `toml:"frame_size_ms"`
	LatencyHint    string `toml:"latency_hint"`
	// KeepDeviceWarm keeps the microphone device opened between recordings so
	// a recording starts as soon as the hotkey is pressed; opening a WASAPI
	// device otherwise costs most of a second. An opened device without a
	// running stream uses no CPU and does not count as microphone use.
	KeepDeviceWarm bool `toml:"keep_device_warm"`
}

// VADConfig tunes the level-based dictation voice-activity detector (the
// production fallback while the Silero binding is disabled). Zero values use
// the built-in defaults. RMS levels are normalised to [0,1] against int16
// full scale; typical desktop values: ~0.005 room silence, 0.01-0.03 speech
// on a moderately-gained microphone.
type VADConfig struct {
	SilenceBelow float64 `toml:"silence_below"` // RMS at/below this is silence
	SpeechAbove  float64 `toml:"speech_above"`  // RMS at/above this is speech
	HangoverMs   int     `toml:"hangover_ms"`   // hold speech verdict this long after the last speech frame
}

type VocabularyConfig struct {
	Dictionary string `toml:"dictionary"`
}

type CustomizationConfig struct {
	ActiveTemplateIDs []string `toml:"active_template_ids"`
	// Terms is the operator vocabulary of this deployment: terms the
	// recognizers should know and the mishearings that resolve back to them.
	// They form the "operator-terms" template and are activated with it.
	Terms []CustomizationTerm `toml:"terms"`
	// VocabularyRef is a second name of the operator vocabulary: a signed
	// vocabulary preference naming it (or "operator-terms") keeps the terms
	// active; the preference "none" drops them for that request.
	VocabularyRef string `toml:"vocabulary_ref"`
}

// CustomizationTerm is one [[customization.terms]] entry.
type CustomizationTerm struct {
	Term       string   `toml:"term"`
	SoundsLike []string `toml:"sounds_like"`
	Language   string   `toml:"language"`
}

// SpeechDefaultsConfig holds provider-neutral voice defaults that can be
// projected into STT, TTS, and Voice Agent provider adapters when supported.
type SpeechDefaultsConfig struct {
	Language string `toml:"language"`
	// MainLanguage is the user's own locale the overlay language switch
	// rotates back to after English. Distinct from Language, which is the
	// current pin (including the multilanguage sentinel).
	MainLanguage string `toml:"main_language"`
	// LanguageSource records who set Language: LanguageSourceUser for a
	// choice made in Settings or with the overlay language switch, which is
	// never rewritten, and LanguageSourceDefault for a value SpeechKit chose.
	// Only a default migrates when the shipped default changes.
	LanguageSource string  `toml:"language_source"`
	DetectLanguage bool    `toml:"detect_language"`
	Punctuation    bool    `toml:"punctuation"`
	SmartFormat    bool    `toml:"smart_format"`
	VocabularyBias bool    `toml:"vocabulary_bias"`
	Timestamps     bool    `toml:"timestamps"`
	EndpointingMs  int     `toml:"endpointing_ms"`
	TurnDetection  bool    `toml:"turn_detection"`
	Voice          string  `toml:"voice"`
	Speed          float64 `toml:"speed"`
	AudioFormat    string  `toml:"audio_format"`
	// LowConfidenceThreshold flags recognized words whose provider-reported
	// acoustic confidence is below this value (0..1) so the host can surface
	// likely-misrecognized terms. 0 disables the check. Only Deepgram and
	// AssemblyAI expose per-word confidence today.
	LowConfidenceThreshold float64 `toml:"low_confidence_threshold"`
}

type AssistConfig struct {
	EnabledTools []string `toml:"enabled_tools"`

	// IncludeWindowContext controls whether the Device-Target captures the
	// foreground application name + window title and feeds them to the
	// Assist LLM as context. Window titles can be sensitive (document
	// names, chat partners, URLs), so this is an explicit opt-out. The
	// Server-Target ignores this flag — there the integrating client
	// decides whether to send the `app`/`window_title` request fields.
	// Defaults to true (see config/defaults.go).
	IncludeWindowContext bool `toml:"include_window_context"`

	// CaptureSelection controls whether the Device-Target copies the
	// foreground app's current selection (a synthetic Ctrl+C / Command-C)
	// on each Assist request and for the summarize shortcut and tool, and
	// hands it to the Assist or summary provider, which may be a cloud
	// model. The copy chord is never sent to terminals, remote-desktop
	// clients or (on Windows) IDEs with an integrated terminal, where Ctrl+C
	// is an interrupt, whatever this says. Defaults to true (see
	// config/defaults.go); set it to false so SpeechKit never copies a
	// selection — summarize then falls back to the last transcription.
	CaptureSelection bool `toml:"capture_selection"`

	// HomeAssistant configures the Home Assistant Conversation API boundary
	// used by the Voice-Companion skill catalog. Home Assistant remains the
	// sole semantic authority for recognized smart-home commands. When URL or
	// TokenEnv is missing, those commands fail closed with a terminal local
	// response; they never fall through to the general Assist model.
	HomeAssistant AssistHomeAssistantConfig `toml:"home_assistant"`
}

// AssistHomeAssistantConfig is the TOML surface for the
// [assist.home_assistant] block.
type AssistHomeAssistantConfig struct {
	// URL is the base URL of the Home Assistant instance, e.g.
	// "https://ha.kombify.io:8123". No trailing slash required —
	// the HA skill trims it.
	URL string `toml:"url"`

	// TokenEnv names the env var (resolved via app/internal/secrets) that
	// holds a Long-Lived Access Token created via HA → Profile →
	// Long-Lived Access Tokens. The value itself is NEVER stored in
	// the TOML file.
	TokenEnv string `toml:"token_env"`

	// AgentID optionally selects a Home Assistant Conversation agent. Empty
	// delegates to Home Assistant's configured default agent.
	AgentID string `toml:"agent_id"`

	// Language overrides the language sent to HA's Conversation API.
	// When empty, the user's locale is used.
	Language string `toml:"language"`
}

type ShortcutsConfig struct {
	Locale map[string]ShortcutLocaleConfig `toml:"locale"`
}

type ShortcutLocaleConfig struct {
	LeadingFillers []string `toml:"leading_fillers"`
	CopyLast       []string `toml:"copy_last"`
	InsertLast     []string `toml:"insert_last"`
	Summarize      []string `toml:"summarize"`
	QuickNote      []string `toml:"quick_note"`
}

type UIConfig struct {
	// Language is the explicit app UI language (BCP-47, for example "de").
	// Empty follows the operating system. The desktop frontend owns the
	// choice; the native tray mirrors it through the ui:locale event.
	Language                string                         `toml:"language,omitempty"`
	OverlayEnabled          bool                           `toml:"overlay_enabled"`
	OverlayPosition         string                         `toml:"overlay_position"` // "top", "bottom", "left", "right"
	OverlayMovable          bool                           `toml:"overlay_movable"`
	OverlayFreeX            int                            `toml:"overlay_free_x"`
	OverlayFreeY            int                            `toml:"overlay_free_y"`
	OverlayMonitorPositions map[string]OverlayFreePosition `toml:"overlay_monitor_positions"`
	Visualizer              string                         `toml:"visualizer"`
	Design                  string                         `toml:"design"`
	AssistOverlayMode       string                         `toml:"assist_overlay_mode"`
	VoiceAgentOverlayMode   string                         `toml:"voice_agent_overlay_mode"`
	// Voice Assistant appearance (speechkit-voice-assistant element):
	// "aura" | "waveform", "rosette" | "k" | "none", and whether the live
	// transcript renders by default.
	AssistantVariant    string `toml:"assistant_variant"`
	AssistantMark       string `toml:"assistant_mark"`
	AssistantTranscript bool   `toml:"assistant_transcript"`
	// OverlayActions is the overlay shortcut-function strip (mic, copy,
	// note, language, live, model, meeting). Omitted means the shipped default. The
	// sentinel "none" persists an empty strip.
	OverlayActions []string `toml:"overlay_actions"`
}

type OverlayFreePosition struct {
	X int `toml:"x"`
	Y int `toml:"y"`
}

// PerformanceConfig tunes Windows scheduling protection for the
// Device-Target so live capture stays reliable under CPU contention.
// All fields default to the protective setting when empty; non-Windows
// targets ignore the block entirely.
type PerformanceConfig struct {
	// ProcessPriority: "above_normal" (default) raises the desktop
	// process priority class so capture/VAD/hotkeys preempt foreign
	// NORMAL-priority load; "normal" leaves the class untouched.
	ProcessPriority string `toml:"process_priority"`
	// SubprocessPriority: "below_normal" (default) spawns CPU-heavy
	// children (local LLM, background sidecars) at BELOW_NORMAL so they
	// cannot starve live capture; "normal" spawns them unadjusted. The
	// local speech-to-text engine always runs ABOVE_NORMAL and the wake-word
	// listener at NORMAL: both must keep up under load.
	SubprocessPriority string `toml:"subprocess_priority"`
	// CaptureThreadPriority: "realtime" (default) runs the WASAPI
	// capture thread at TIME_CRITICAL; "highest" keeps malgo's default
	// THREAD_PRIORITY_HIGHEST.
	CaptureThreadPriority string `toml:"capture_thread_priority"`
}
