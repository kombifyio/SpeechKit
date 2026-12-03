// Package live exposes the low-level Voice Agent realtime-protocol types.
//
// This is the public-API surface for building custom realtime providers
// (Gemini Live, OpenAI Realtime, or a third-party WebSocket model) and
// for libraries that drive a SpeechKit session directly without going
// through the higher-level [Service] in the parent package.
//
// Most embedders use the parent [voiceagent] package or
// [github.com/kombifyio/SpeechKit/pkg/speechkit/agentkit] instead;
// reach for this package only when you need to plug in your own provider
// or read the raw [LiveMessage] stream.
//
// Stability: Stable — no breaking change without a minor version bump and a changelog callout.
package live

import (
	"context"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
)

// LiveAgentMessageInjector lets a host inject an agent message into a live
// session.
type LiveAgentMessageInjector interface {
	InjectAgentMessage(text, behavior string) error
}

// State represents the current state of a Voice Agent session.
type State string

// Session states as reported through [Callbacks.OnStateChange]. A session
// starts and ends in [StateInactive].
const (
	// StateInactive means no session is running.
	StateInactive State = "inactive"
	// StateConnecting means Start is dialing the provider.
	StateConnecting State = "connecting"
	// StateListening means the session waits for user speech or text.
	StateListening State = "listening"
	// StateProcessing means the user turn ended and the model has not yet
	// produced audio.
	StateProcessing State = "processing"
	// StateSpeaking means model audio is being delivered to the host.
	StateSpeaking State = "speaking"
	// StateRecovering means the provider announced a session end (GoAway)
	// and a reconnect is in progress.
	StateRecovering State = "recovering"
	// StateDeactivating means Stop or error cleanup is closing the provider.
	StateDeactivating State = "deactivating"
)

// ThinkingLevel controls how much deliberate reasoning a provider should spend.
type ThinkingLevel string

// Thinking levels for [ThinkingPolicy], from no deliberate reasoning (off)
// to the most (high).
const (
	ThinkingLevelOff    ThinkingLevel = "off"
	ThinkingLevelLow    ThinkingLevel = "low"
	ThinkingLevelMedium ThinkingLevel = "medium"
	ThinkingLevelHigh   ThinkingLevel = "high"
)

// StartSensitivity controls how aggressively automatic activity detection commits speech start.
type StartSensitivity string

// Start sensitivities for [ActivityDetectionPolicy]: high commits a speech
// start earliest (OpenAI Realtime maps it to the lowest VAD threshold), low
// latest.
const (
	StartSensitivityLow    StartSensitivity = "low"
	StartSensitivityMedium StartSensitivity = "medium"
	StartSensitivityHigh   StartSensitivity = "high"
)

// EndSensitivity controls how aggressively automatic activity detection commits speech end.
type EndSensitivity string

// End sensitivities for [ActivityDetectionPolicy]: high commits a speech end
// soonest after the user pauses, low waits longest.
const (
	EndSensitivityLow    EndSensitivity = "low"
	EndSensitivityMedium EndSensitivity = "medium"
	EndSensitivityHigh   EndSensitivity = "high"
)

// ActivityHandling controls what the provider should do when new activity starts.
type ActivityHandling string

// Activity handling values for [ActivityDetectionPolicy].
const (
	// ActivityHandlingUnspecified keeps the provider default.
	ActivityHandlingUnspecified ActivityHandling = ""
	// ActivityHandlingNoInterrupt lets model playback finish even when the
	// user starts speaking (barge-in disabled).
	ActivityHandlingNoInterrupt ActivityHandling = "no_interrupt"
	// ActivityHandlingStartOfActivityInterrupts stops model playback as soon
	// as user activity starts (barge-in).
	ActivityHandlingStartOfActivityInterrupts ActivityHandling = "start_of_activity_interrupts"
)

// TurnCoverage controls how the live API builds a user turn from incoming activity.
type TurnCoverage string

// Turn coverage values for [ActivityDetectionPolicy]. They follow the Google
// Live API vocabulary and are honoured only by providers that expose the
// setting.
const (
	// TurnCoverageUnspecified keeps the provider default.
	TurnCoverageUnspecified TurnCoverage = ""
	// TurnCoverageTurnIncludesOnlyActivity builds the user turn from detected
	// activity only, dropping the silence around it.
	TurnCoverageTurnIncludesOnlyActivity TurnCoverage = "turn_includes_only_activity"
	// TurnCoverageTurnIncludesAllInput builds the user turn from all input
	// since the previous turn, silence included.
	TurnCoverageTurnIncludesAllInput TurnCoverage = "turn_includes_all_input"
	// TurnCoverageTurnIncludesAudioActivity restricts the user turn to
	// detected audio activity.
	TurnCoverageTurnIncludesAudioActivity TurnCoverage = "turn_includes_audio_activity"
)

// ThinkingPolicy defines optional provider thinking behavior.
type ThinkingPolicy struct {
	Enabled         bool
	IncludeThoughts bool
	ThinkingBudget  int32
	ThinkingLevel   ThinkingLevel
}

// ContextCompressionPolicy defines how the live API should compress long sessions.
type ContextCompressionPolicy struct {
	Enabled       bool
	TriggerTokens int64
	TargetTokens  int64
}

// ActivityDetectionPolicy defines server-side VAD/session turn behavior.
type ActivityDetectionPolicy struct {
	Automatic         bool
	StartSensitivity  StartSensitivity
	EndSensitivity    EndSensitivity
	PrefixPaddingMs   int32
	SilenceDurationMs int32
	ActivityHandling  ActivityHandling
	TurnCoverage      TurnCoverage
}

// ProactivityPolicy configures proactive model responses in a live session.
// ProactiveVideo requires ProactiveAudio to be enabled.
type ProactivityPolicy struct {
	ProactiveAudio bool
	ProactiveVideo bool
}

// TranslationPolicy configures live speech-to-speech translation sessions.
type TranslationPolicy struct {
	// TargetLanguage is the BCP-47 target language code (e.g. "de", "es").
	// When empty, providers derive the target from LiveConfig.Locale.
	TargetLanguage string
	// EchoTargetLanguage controls whether speech already in the target language
	// is echoed back; nil keeps the provider default (native echo suppression).
	EchoTargetLanguage *bool
}

// LivePolicies configures Google Live API features that shape Voice Agent behavior.
type LivePolicies struct {
	EnableInputAudioTranscription  bool
	EnableOutputAudioTranscription bool
	EnableAffectiveDialog          bool
	Thinking                       ThinkingPolicy
	ContextCompression             ContextCompressionPolicy
	ActivityDetection              ActivityDetectionPolicy
	Proactivity                    ProactivityPolicy
	Translation                    TranslationPolicy
}

// ToolBehavior controls whether the model waits for a tool result.
type ToolBehavior string

// Tool behaviours for [ToolDefinition].
const (
	// ToolBehaviorUnspecified keeps the provider default.
	ToolBehaviorUnspecified ToolBehavior = ""
	// ToolBehaviorBlocking makes the model wait for the [ToolResponse] before
	// it continues the turn.
	ToolBehaviorBlocking ToolBehavior = "blocking"
	// ToolBehaviorNonBlocking lets the model keep talking; the result is
	// reintroduced according to [ToolResponse.Scheduling].
	ToolBehaviorNonBlocking ToolBehavior = "non_blocking"
)

// ToolResponseScheduling controls how a non-blocking tool result is reintroduced into the conversation.
type ToolResponseScheduling string

// Scheduling values for the result of a non-blocking tool.
const (
	// ToolResponseSchedulingUnspecified keeps the provider default.
	ToolResponseSchedulingUnspecified ToolResponseScheduling = ""
	// ToolResponseSchedulingSilent adds the result to the conversation
	// without prompting a response.
	ToolResponseSchedulingSilent ToolResponseScheduling = "silent"
	// ToolResponseSchedulingWhenIdle delivers the result once the model has
	// finished its current output.
	ToolResponseSchedulingWhenIdle ToolResponseScheduling = "when_idle"
	// ToolResponseSchedulingInterrupt interrupts the current output to
	// deliver the result immediately.
	ToolResponseSchedulingInterrupt ToolResponseScheduling = "interrupt"
)

// ToolDefinition exposes a host-side action the Voice Agent may call.
type ToolDefinition struct {
	Name                 string
	Description          string
	ParametersJSONSchema map[string]any
	ResponseJSONSchema   map[string]any
	Behavior             ToolBehavior
}

// ToolCall is a host-side action request emitted by the Voice Agent runtime.
type ToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// ToolResponse resolves a previously emitted tool call.
type ToolResponse struct {
	ID       string
	Name     string
	Response map[string]any

	Scheduling   ToolResponseScheduling
	WillContinue *bool
	// FollowUpInstructions, when set, constrain the response a Realtime
	// provider requests after the result (response.create instructions), so
	// the follow-up is not a free generation. Empty keeps the session
	// instructions.
	FollowUpInstructions string
}

// ContinuousDuplexProvider is implemented by a [LiveProvider] whose protocol
// has no turn boundaries at all: a full-duplex voice layer streams audio and
// transcript fragments without a turn-done event. The session then settles
// each turn on its speaking timer as the normal path rather than as a
// provider fault.
type ContinuousDuplexProvider interface {
	ContinuousDuplex() bool
}

// LiveProvider abstracts a real-time audio-to-audio model connection.
type LiveProvider interface {
	// Connect establishes a WebSocket session to the real-time model.
	Connect(ctx context.Context, cfg LiveConfig) error

	// SendAudio streams PCM audio chunks to the model.
	// Format: 16-bit signed int, little-endian, mono, 16kHz.
	SendAudio(chunk []byte) error

	// SendAudioStreamEnd signals that microphone input for the current turn ended.
	SendAudioStreamEnd() error

	// Receive blocks until the next server message arrives.
	// Returns audio chunks and/or text from the model.
	Receive(ctx context.Context) (*LiveMessage, error)

	// SendText injects a text prompt into the session (for idle reminders).
	SendText(text string) error

	// SendToolResponse sends the result of a host-side tool invocation back to the model.
	SendToolResponse(response ToolResponse) error

	// Close terminates the WebSocket session.
	Close() error

	// Name returns the provider identifier.
	Name() string
}

// LiveInstructionUpdater is optionally implemented by providers that can
// refresh active host instructions without treating the update as a user turn.
type LiveInstructionUpdater interface {
	UpdateInstructions(ctx context.Context, cfg LiveConfig) error
}

// LiveVideoInput is optionally implemented by multimodal realtime providers
// that accept live video or image frames (for example JPEG frames for visual
// grounding and proactive video).
type LiveVideoInput interface {
	SendVideo(mimeType string, data []byte) error
}

// LiveReconnector is an optional interface for providers that support session reconnection.
type LiveReconnector interface {
	Reconnect(ctx context.Context) error
}

// LiveConfig configures a real-time session.
type LiveConfig struct {
	Provider  string // e.g. "deepgram", "assemblyai", "openai", "google"
	ProfileID string // e.g. "realtime.openai.gpt-realtime-2"
	Model     string // provider-specific realtime model id
	// StoredAgentID binds an AssemblyAI stored agent prepared by the host.
	// It is mutually exclusive with inline session configuration. The host
	// owns provisioning, authorization and durable deletion/reconciliation.
	StoredAgentID string
	// TranscriptionMode selects AssemblyAI native speed versus accuracy.
	// Empty preserves the provider default; other providers do not map it.
	TranscriptionMode TranscriptionMode
	// FallbackModel is tried when the primary Model's Connect fails. Empty
	// disables the fallback. Typical pairing in 2026: a preview model as
	// Model + the last GA model as FallbackModel, so transient preview
	// outages don't take down a Voice Agent deployment.
	FallbackModel string
	APIKey        string
	// BearerToken mints a short-lived bearer token for the connection when
	// the host authenticates with an identity provider (Microsoft Entra on
	// Foundry) instead of a static key. Providers that support it call it at
	// dial time and send "Authorization: Bearer <token>"; when set it wins
	// over APIKey, and providers that require a credential accept either.
	// The framework never acquires tokens itself.
	BearerToken func(ctx context.Context) (string, error)
	// Endpoint overrides the provider's default WebSocket base URL. Providers
	// that speak a shared wire protocol from different hosts use it — e.g.
	// Microsoft Foundry serves the OpenAI Realtime protocol from
	// wss://<account-host>/openai/v1/realtime. Empty keeps the provider's
	// built-in default endpoint. The model/deployment query parameter is
	// appended by the provider; do not include it here.
	Endpoint         string
	Voice            string // Voice name
	FrameworkPrompt  string
	RefinementPrompt string
	VocabularyHint   string
	Locale           string
	// Region is the Google Cloud region the caller's API key / project is
	// pinned to (e.g. "europe-west3", "us-central1"). Only the opt-in Gemini
	// Live provider reads it; other providers ignore it. For Gemini Live (as
	// of May 2026) the API
	// exposes a single global WebSocket endpoint, so this field does NOT
	// redirect traffic — it is logged at connect time for compliance evidence
	// (byok.key_updated audit event) and reserved for future regional routing
	// once Google publishes per-region hostnames. Data residency is controlled
	// at the Google Cloud project level; both the project region AND this field
	// must agree for audit records to be accurate.
	// See docs/compliance/byok-gemini-region-pinning.md.
	Region          string
	Policies        LivePolicies
	Tools           []ToolDefinition
	Workflow        *WorkflowConfig
	Speaker         speaker.Options
	Options         provideropts.Values
	ProviderOptions provideropts.Values
}

// LiveEventType is the provider-neutral meaning of a [LiveMessage]. Providers
// set it when translating native frames; [InferLiveEventTypes] derives it
// from the populated fields otherwise.
type LiveEventType string

// Event types carried in [LiveMessage.EventType] and [LiveMessage.EventTypes].
const (
	// LiveEventSessionReady announces that the session is configured and
	// accepts input. The built-in providers do not emit it; speechkit-server
	// surfaces it on its WebSocket protocol.
	LiveEventSessionReady LiveEventType = "session_ready"
	// LiveEventInputPartial carries an interim user transcript.
	LiveEventInputPartial LiveEventType = "input_partial"
	// LiveEventInputFinal carries a final user transcript segment.
	LiveEventInputFinal LiveEventType = "input_final"
	// LiveEventOutputAudio carries a chunk of agent audio.
	LiveEventOutputAudio LiveEventType = "output_audio"
	// LiveEventOutputText carries agent text or an output transcript.
	LiveEventOutputText LiveEventType = "output_text"
	// LiveEventToolCall carries host-side tool calls.
	LiveEventToolCall LiveEventType = "tool_call"
	// LiveEventToolResultAck confirms that a tool result reached the model;
	// speechkit-server emits it for server-executed tools.
	LiveEventToolResultAck LiveEventType = "tool_result_ack"
	// LiveEventInterrupted reports user barge-in.
	LiveEventInterrupted LiveEventType = "interrupted"
	// LiveEventTurnEnd marks the end of a model turn.
	LiveEventTurnEnd LiveEventType = "turn_end"
	// LiveEventTurnFailed reports a failed turn without ending the session.
	LiveEventTurnFailed LiveEventType = "turn_failed"
	// LiveEventSessionResumable reports that the session can be resumed after
	// a reconnect.
	LiveEventSessionResumable LiveEventType = "session_resumable"
	// LiveEventSessionEnd reports that the provider is ending the session.
	LiveEventSessionEnd LiveEventType = "session_end"
)

// HostPromptKind identifies a trusted, locally generated text turn. These
// prompts are distinct from user audio and let hosts open an explicit playback
// generation instead of treating arbitrary out-of-turn model audio as an idle
// response.
type HostPromptKind string

// Host prompt kinds. The idle kinds are raised by [IdleTimer].
const (
	// HostPromptIdleReminder asks the model to check in with a user who has
	// been silent for [IdleConfig.ReminderAfter].
	HostPromptIdleReminder HostPromptKind = "idle_reminder"
	// HostPromptIdleDeactivate asks the model to say goodbye before the
	// session is stopped after [IdleConfig.DeactivateAfter].
	HostPromptIdleDeactivate HostPromptKind = "idle_deactivate"
	// HostPromptAgentProgress carries progress from a long-running host-side
	// tool (e.g. the external coding agent bridge) back into the dialogue.
	// Hosts deliver it only while the session is listening, so it never
	// collides with user speech or model playback.
	HostPromptAgentProgress HostPromptKind = "agent_progress"
	// HostPromptToolOutput carries output produced by an external tool (see
	// [Session.SendUntrustedToolOutput]). Its payload is untrusted data framed
	// by the host, not a trusted host instruction; it shares the listening-
	// only delivery rule of HostPromptAgentProgress.
	HostPromptToolOutput HostPromptKind = "tool_output"
)

// HostPromptEventType is the phase of a host prompt reported in a
// [HostPromptEvent].
type HostPromptEventType string

// Host prompt phases. Started is delivered synchronously before the prompt is
// sent and may be rejected through [Callbacks.OnHostPrompt]; exactly one of
// Sent or SendFailed follows for an accepted prompt.
const (
	HostPromptStarted    HostPromptEventType = "started"
	HostPromptSent       HostPromptEventType = "sent"
	HostPromptSendFailed HostPromptEventType = "send_failed"
)

// HostPromptEvent correlates the synchronous authorization opening with a
// possible provider send failure. IDs are session-local and never reused.
type HostPromptEvent struct {
	ID   uint64
	Kind HostPromptKind
	Type HostPromptEventType
}

// LiveMessage is a message received from the real-time model.
type LiveMessage struct {
	EventType        LiveEventType   // Provider-neutral event type for hosts that need precise routing.
	EventTypes       []LiveEventType // All provider-neutral event meanings when a provider combines multiple events in one frame.
	ProviderMetadata map[string]any  // Optional provider-native metadata for debugging and advanced hosts.

	Audio []byte // PCM audio chunk (24kHz 16-bit mono)
	Text  string // Text transcript (may be partial or empty)
	Done  bool   // True when the model's turn is complete
	// TurnError reports a failed turn while leaving the session usable. It must
	// contain only safe public guidance; transport/session failures are returned
	// from Receive instead. Hosts may inspect a Code() string method for routing.
	TurnError error

	// Transcription fields (populated when transcription is enabled).
	InputTranscript        string  // User speech transcribed by server
	InputTranscriptDone    bool    // True when input transcription segment is final
	InputSpeakerLabel      string  // Optional diarized speaker label for input transcript segments
	InputPersonID          string  // Optional known person id for input transcript segments
	InputDisplayName       string  // Optional known display name for input transcript segments
	InputSpeakerConfidence float64 // Optional speaker-label confidence
	OutputTranscript       string  // Model speech transcribed by server
	OutputTranscriptDone   bool    // True when output transcription segment is final

	ToolCalls               []ToolCall
	ToolCallCancellationIDs []string
	Interrupted             bool // True when user interrupted model (barge-in)
	GoAway                  bool // True when server signals imminent session end
	SessionResumable        bool // True when the provider indicates reconnect/resume is possible.
}

// Callbacks are event handlers for UI integration with a low-level Session.
//
// This is the rich Callbacks struct used by the low-level Session runtime.
// The higher-level [voiceagent.Callbacks] in the parent package carries
// only the three most-common handlers (OnAudio, OnText, OnError) and is
// the right shape for the embedded [voiceagent.Service]; reach for this
// struct only when wiring a custom realtime host.
type Callbacks struct {
	OnStateChange func(state State)
	OnAudio       func(audio []byte) // Audio chunk to play
	OnText        func(text string)  // Text for display (speech bubble)
	OnError       func(err error)    // Terminal session failure, followed by cleanup.
	// OnTurnError reports a recoverable turn failure. The session returns to
	// listening and remains available for the next turn; OnError is not called.
	OnTurnError            func(err error)
	OnInputTranscript      func(text string, done bool) // User speech transcribed
	OnOutputTranscript     func(text string, done bool) // Model speech transcribed
	OnToolCall             func(call ToolCall)
	OnToolCallCancellation func(ids []string)
	// OnHostPrompt may reject a Started event by returning false. Sent and
	// SendFailed are correlated terminal phases for an accepted prompt; their
	// return values are ignored.
	OnHostPrompt  func(event HostPromptEvent) bool
	OnInterrupted func() // User interrupted model (barge-in)
	OnSessionEnd  func() // Session ended (error, GoAway failure, or deactivation)
}

// IdleConfig configures the idle timer behavior.
type IdleConfig struct {
	ReminderAfter   time.Duration // Default: 5 minutes
	DeactivateAfter time.Duration // Default: 15 minutes
}

// WorkflowConfig describes a deterministic, step-based Voice Agent behavior
// sequence. Durations are intentionally expressed as turns instead of wall
// clock time so tests and local installs can exercise long moderation flows
// quickly.
type WorkflowConfig struct {
	SequenceID string
	Completion string
	MaxTurns   int
	BasePrompt string
	Steps      []WorkflowStep
	// InitialStep selects the first active step. Out-of-range values fall
	// back to zero.
	InitialStep int
}

// WorkflowStep describes one stage in a Voice Agent workflow.
type WorkflowStep struct {
	ID           string
	Instruction  string
	ExitCriteria string
	RequireTools []string
	MaxTurns     int
}
