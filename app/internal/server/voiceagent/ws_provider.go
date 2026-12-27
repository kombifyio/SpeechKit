//go:build linux

package voiceagent

import (
	"context"
	"errors"

	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/responses"
)

// ProviderFactory builds a Framework kernel voice-agent provider on demand.
// Each WebSocket session gets its own provider instance so concurrent
// sessions don't share realtime-provider state.
//
// The concrete production implementation returns a provider-specific adapter;
// tests supply a fake that records frames and replies with canned audio.
type ProviderFactory interface {
	NewProvider() LiveProviderAdapter
}

// ProviderConfigAdapter is implemented by a provider factory whose provider
// must see a session config of its own instead of the one another provider
// resolved: after a failover the successor needs its own API key and a voice
// its catalogue holds for the session locale, never the failed provider's.
// A factory without it receives the session config unchanged.
type ProviderConfigAdapter interface {
	AdaptConfig(cfg LiveConfigFrame) LiveConfigFrame
}

// LiveProviderAdapter is the minimal slice of the kernel's LiveProvider
// interface the Server-Target adapter needs. Keeping it narrow makes it
// trivial for tests to stub without pulling in provider SDK types.
type LiveProviderAdapter interface {
	Connect(ctx context.Context, cfg LiveConfigFrame) error
	SendAudio(chunk []byte) error
	SendAudioStreamEnd() error
	SendText(text string) error
	Receive(ctx context.Context) (*LiveMessage, error)
	Close() error
	Name() string
}

type LiveAgentMessageInjector interface {
	InjectAgentMessage(text, behavior string) error
}

// LiveInstructionUpdater is implemented by providers that can update their
// active host instructions without treating the update as a user turn.
type LiveInstructionUpdater interface {
	UpdateInstructions(ctx context.Context, cfg LiveConfigFrame) error
}

// LiveSpeakLanguageSwitcher is implemented by providers whose voice speaks a
// single language (Deepgram Aura). SwitchSpeakLanguage moves the session to a
// voice of the locale's language mid-session, keeping the voice's gender,
// adds instruction to the model's instructions and returns the voice now
// speaking. It fails with ErrSpeakLanguageUnsupported when no voice of the
// provider speaks that language.
type LiveSpeakLanguageSwitcher interface {
	SwitchSpeakLanguage(ctx context.Context, locale, instruction string) (voice string, err error)
}

// ErrSpeakLanguageUnsupported reports that no voice of the session's provider
// speaks the requested language.
var ErrSpeakLanguageUnsupported = errors.New("voiceagent: no voice speaks this language")

// LiveSelfToolProvider is implemented by providers that run their own tools
// (for example a remote agent that owns tool execution). The adapter skips the
// server tool bridge for them: no manifest fetch and no bridge events.
type LiveSelfToolProvider interface {
	HandlesOwnTools() bool
}

// LiveToolResponder is implemented by providers that accept host-side tool
// results from the client.
type LiveToolResponder interface {
	SendToolResponse(ToolResponseFrame) error
}

// LiveResponseCanceller is implemented by providers whose realtime protocol
// has a client-initiated cancel for the in-flight agent response (OpenAI
// Realtime: `response.cancel`). Deepgram Voice Agent and AssemblyAI Voice
// Agent expose no such client message — interruption there
// is speech-driven server-side — so their sessions rely on the adapter
// suppressing downlink audio until the current turn ends (see MsgCancel).
type LiveResponseCanceller interface {
	CancelResponse() error
}

// LivePendingResponse exposes a registered request before media begins. The
// adapter uses the same CancelResponse port without muting a future idle reply.
type LivePendingResponse interface {
	ResponsePending() bool
}

// LiveConfigFrame is the subset of configuration the adapter derives from a
// StartFrame and the persona/role resolver. Kept as a separate type so the
// test double doesn't need to depend on the kernel's concrete LiveConfig
// (which may embed provider-specific types).
type LiveConfigFrame struct {
	KnowledgeBriefing string
	KnowledgeKeyterms []string
	WikiEndpoint      string
	DefaultSpaceSlug  string
	// HomeEndpoint is the Gateway voice home route an Assist turn runs a direct home command through (home_direct.go).
	HomeEndpoint string
	// NotesEndpoint is the Gateway voice notes route for saving spoken notes (D-2026-12-20-02).
	NotesEndpoint string
	// OnDeviceAction emits a structured device_action event frame to the connected client (timers, volume, mute)
	// and returns true only when the frame was delivered to a live session.
	OnDeviceAction func(action string, payload map[string]any) bool `json:"-"`
	// OnDeviceActionAlive reports whether the session owning OnDeviceAction is still connected.
	OnDeviceActionAlive func() bool `json:"-"`
	// DeviceCapabilities advertises client audio format, duplex mode, local actions, and timer cap.
	DeviceCapabilities *DeviceCapabilities `json:"device_capabilities,omitempty"`
	// Timezone is the user's IANA zone and SessionClock the local date and time at the session's start, both for a
	// session with a registered agent: neither the voice model nor the agent can know them otherwise.
	Timezone     string `json:"-"`
	SessionClock string `json:"-"`
	// DeviceID, AreaID, and RoomName identify the speaking device's location for room-aware routing.
	DeviceID string `json:"device_id,omitempty"`
	AreaID   string `json:"area_id,omitempty"`
	RoomName string `json:"room_name,omitempty"`
	// ThinkMode is "" or "managed" (the vendor's own model) or "platform" (the owner's platform mode reasons
	// through the Gateway; Deepgram and AssemblyAI only).
	ThinkMode             string                              `json:"think_mode,omitempty"`
	TurnReceiptStart      func(context.Context, string) error `json:"-"`
	TurnReceiptDispatched func(string)                        `json:"-"`
	TurnReceiptDone       func(string)                        `json:"-"`
	AnonymousGrant        string                              `json:"-"`
	PersonaID             string
	RoleID                string
	// Sequence metadata is internal runtime state derived from the
	// persona/role resolver. It lets the WebSocket adapter report and advance
	// workflow steps without coupling to the persona package.
	SequenceID         string
	SequenceCompletion string
	SequenceMaxTurns   int
	StepID             string
	StepIndex          int
	StepCount          int
	StepInstruction    string
	StepExitCriteria   string
	StepMaxTurns       int

	Model             string
	TranscriptionMode string
	StoredAgentID     string `json:"-"`
	NativeLLMBaseURL  string `json:"-"`
	NativeLLMToken    string `json:"-"`
	// NativeLLMHeaders are extra headers the vendor sends on its callback to
	// NativeLLMBaseURL (the deployment's routing hint, never a credential).
	NativeLLMHeaders map[string]string
	NativeLLMModel   string             `json:"-"`
	NativeConsent    NativeVoiceConsent `json:"-"`

	// NativeClientDelegation asks a GPT-Live bridge for client delegation:
	// the vendor hands every turn to the host, which answers it with the
	// registered agent, and no backend Responses model reasons or runs tools.
	NativeClientDelegation bool `json:"-"`

	// FallbackModel is forwarded to providers that support same-provider
	// fallback (when a provider supports a same-provider retry after the primary
	// connect fails). Empty disables the fallback.
	FallbackModel    string
	APIKey           string
	Voice            string
	SystemPrompt     string
	RefinementPrompt string
	Locale           string
	// Raw activity-detection passthrough; adapter translates to the
	// kernel's internal types.
	Automatic         bool
	StartSensitivity  string
	EndSensitivity    string
	PrefixPaddingMs   int32
	SilenceDurationMs *int32 // nil defers to the actual provider, including a failover
	ActivityHandling  string
	TurnCoverage      string
	// Thinking, affective dialog, context compression and proactivity
	// settings resolved from [voice_agent], persona role and start.thinking.
	EnableAffectiveDialog           bool
	ProactiveAudio                  bool
	ProactiveVideo                  bool
	ThinkingEnabled                 bool
	IncludeThoughts                 bool
	ThinkingBudget                  int32
	ThinkingLevel                   string
	ContextCompressionEnabled       bool
	ContextCompressionTriggerTokens int64
	ContextCompressionTargetTokens  int64
	Speaker                         speaker.Options
	// Keyterms bias the provider's input transcription towards the
	// session's vocabulary (see VocabularyResolver); providers without a
	// keyterm field ignore them.
	Keyterms []string
	// VocabularyPrompt carries a transcript-style vocabulary hint for
	// prompt-biased transcription providers (OpenAI Realtime input
	// transcription, Whisper-family cascaded STT).
	VocabularyPrompt string
	// VocabularyHint carries a model-facing recognition/response vocabulary
	// hint for native Voice Agents that accept system/context instructions.
	VocabularyHint string
	// NormalizeTranscript rewrites finalized user transcripts with the
	// session's post-STT synonym/substitution rules on cascaded pipelines.
	NormalizeTranscript func(string) string `json:"-"`
	// Tools are server-executed control tool definitions merged in by the
	// adapter (server_tools.go). Provider bridges that support
	// session tools map these onto the kernel's LiveConfig.Tools; providers
	// without tool support ignore them.
	Tools []ToolDefinitionFrame
	// Registered-agent fields are trusted session state captured at mint time,
	// never values accepted from the WebSocket start frame.
	AgentTargetID       string
	AgentEndpoint       string
	AgentInstanceAuth   string
	CapabilityLease     string
	CredentialExpiresAt int64
	VoiceSessionID      string
	AISessionID         string
	OwnerUserID         string
	OwnerOrgID          string
	OwnerPlan           string
	// OboSubjectToken is the short-lived delegated AI session credential
	// captured at mint time. It is never the owner's raw login JWT.
	OboSubjectToken   string
	DirectEndpoint    *responses.Context
	EndpointBinding   string
	EndpointSignature string
	// ModeBinding/ModeSignature/ModeEndpoint/ModeExpiresAt carry the verified
	// platform-mode binding (middleware.VoiceAgentBinding): the proof that this
	// session may run its think turns in its owner's default model mode.
	ModeBinding   string
	ModeSignature string
	ModeEndpoint  string
	ModeExpiresAt int64
	// ModeAdmission is "plain" or "consented" (middleware.VoiceAgentBinding.ModeAdmission).
	ModeAdmission string
	// ServerToolRunner executes one server tool (the front door's hand-over) a
	// mode turn asked for, in-process. It is set only for a session reasoning
	// in its owner's default mode; handled is false for a tool it does not own.
	ServerToolRunner func(context.Context, ToolCall) (response map[string]any, handled bool) `json:"-"`
	// Mode is the session's renewable platform-mode binding; ModeBinding and its siblings are the
	// mint snapshot. Read the current pair through ModeNow.
	Mode *wssession.ModeAuthority `json:"-"`
	// Agent is the session's renewable registered-agent delegation; CapabilityLease, OboSubjectToken,
	// CredentialExpiresAt and AgentInstanceAuth are the snapshot taken when the conversation started. Read the
	// current delegation through agentDelegation, so a Gateway renewal reaches every later turn.
	Agent        *wssession.AgentAuthority `json:"-"`
	Conversation *a2a.ConversationSession
}

// LiveMessage is the subset of pkg/speechkit/voiceagent/live.LiveMessage the
// adapter relays to the client. Matching field names keep the translation
// trivial.
type LiveMessage struct {
	EventType               string
	EventTypes              []string
	ProviderMetadata        map[string]any
	Audio                   []byte
	Done                    bool
	NotUnderstood           bool // see cascaded.Message.NotUnderstood
	OutputTranscript        string
	OutputTranscriptDone    bool
	InputTranscript         string
	InputTranscriptDone     bool
	InputSpeakerLabel       string
	InputPersonID           string
	InputDisplayName        string
	InputSpeakerConfidence  float64
	ToolCalls               []ToolCall
	ToolCallCancellationIDs []string
	Interrupted             bool
	GoAway                  bool
	SessionResumable        bool
	// ErrorCode reports a failed turn (cascaded pipeline); the adapter sends
	// it as an error frame with ErrorMessage, never as transcript text.
	ErrorCode    string
	ErrorMessage string
	// TurnID is the authoritative native turn ID bound to this exact event
	// at receive time (a2a.FinalTurnBinding), carried through the output
	// queue so the pump never re-reads a mutable provider sequence.
	TurnID string
}

type ToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// SessionVocabulary bundles the resolved vocabulary artifacts for one Voice
// Agent session: canonical keyterms for native keyterm providers (Deepgram,
// AssemblyAI, cascaded STT), a transcript-style prompt for prompt-biased
// transcription (OpenAI Realtime, Whisper-class STT), an instruction-level
// hint for native Voice Agents (Gemini Live, GPT-Live, xAI Grok Voice, OpenAI
// Realtime), and an optional post-STT transcript normalizer for cascaded turns.
type SessionVocabulary struct {
	Keyterms  []string
	Prompt    string
	Hint      string
	Normalize func(string) string
}

// VocabularyResolver returns the resolved vocabulary for one session: the
// deployment's customization (builtin templates, operator vocabulary and the
// owner's own words) for the session owner, narrowed by the signed vocabulary
// preference captured at session mint. Database-context rejections are returned
// so HTTP session mint fails closed.
type VocabularyResolver func(ctx context.Context, userID, orgID string, prefs VoicePrefs, locale string) (SessionVocabulary, error)

// PersonaResolver derives a LiveConfigFrame from a StartFrame. The server's
// persona registry implements this in M5; for M4 a stub resolver is used
// that echoes the StartFrame through with sensible defaults.
type PersonaResolver interface {
	Resolve(StartFrame) (LiveConfigFrame, error)
}
