//go:build linux

package voiceagent

import (
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

// Wire protocol constants and shapes for the Voice Agent WebSocket.
//
// These structs are the producer of truth for the Voice Agent wire contract.
// docs/server/fixtures/voiceagent.v1.json is the interchange artifact all
// consumers verify against (pinned here by protocol_fixture_test.go, replayed
// by the TypeScript voiceagent-client and the Android net module);
// docs/server/asyncapi.v1.yaml documents the channel. Adding a message type
// without extending the fixture fails the fixture completeness test.
//
// Control frames are JSON text messages with a required "type" field.
// Audio frames are binary messages containing raw PCM 16kHz S16 mono
// (client → server) or 24kHz S16 mono (server → client, Gemini Live native
// output rate). The first frame a client sends must be a "start" message.

// Client-to-server message types.
const (
	MsgStart            = "start"
	MsgAudioEnd         = "audio_end"
	MsgText             = "text"
	MsgToolResponse     = "tool_response"
	MsgPing             = "ping"
	MsgStop             = "stop"
	MsgAdvanceStep      = "advance_step"
	MsgConversationMode = "conversation_mode"
	// MsgCancel is the client's tap-to-interrupt: stop relaying the CURRENT
	// agent reply's downlink audio. Idempotent, no payload. The server also
	// invokes the provider-native response cancel where the provider protocol
	// has one (OpenAI Realtime `response.cancel`); Gemini Live, Deepgram
	// Voice Agent, AssemblyAI Voice Agent, and the cascaded pipeline expose
	// no client-side cancel message, so for them the reply keeps generating
	// upstream and the server suppresses its downlink audio until the turn
	// ends. Every cancel — including one that arrives while nothing is
	// playing — is acknowledged with an `interrupted` event frame so client
	// playback state converges.
	MsgCancel = "cancel"
)

const (
	MediaTransportWebSocket = "websocket"
	MediaTransportLiveKit   = "livekit"
)

// Server-to-client message types.
const (
	MsgState            = "state"
	MsgInputTranscript  = "input_transcript"
	MsgOutputTranscript = "output_transcript"
	MsgToolCall         = "tool_call"
	MsgSequenceStep     = "sequence_step"
	MsgEvent            = "event"
	MsgInterrupted      = "interrupted"
	MsgError            = "error"
	MsgSessionEnd       = "session_end"
	MsgPong             = "pong"
	// MsgWakeVerified answers a start frame that carries a wake candidate:
	// the session goes on. MsgWakeRejected answers only a silent candidate
	// without the phrase: the session ends and the device stays idle.
	MsgWakeVerified = "wake_verified"
	MsgWakeRejected = "wake_rejected"
)

// Provider-neutral event types surfaced on JSON frames as event_type and
// event_types. These mirror pkg/speechkit/voiceagent/live without forcing
// WebSocket clients to understand Go package names.
const (
	EventSessionReady     = "session_ready"
	EventInputPartial     = "input_partial"
	EventInputFinal       = "input_final"
	EventOutputAudio      = "output_audio"
	EventOutputText       = "output_text"
	EventToolCall         = "tool_call"
	EventToolResultAck    = "tool_result_ack"
	EventInterrupted      = "interrupted"
	EventTurnEnd          = "turn_end"
	EventSessionResumable = "session_resumable"
	EventSessionEnd       = "session_end"
	EventDeviceAction     = "device_action"
)

// StartFrame is the mandatory first client frame. Fields marked optional
// fall back to persona/role defaults when omitted.
type StartFrame struct {
	Type       string `json:"type"` // must be "start"
	PersonaID  string `json:"persona_id,omitempty"`
	RoleID     string `json:"role_id,omitempty"`
	SequenceID string `json:"sequence_id,omitempty"`
	// Provider selects the realtime backend for THIS session, e.g. "assemblyai",
	// "deepgram", "assemblyai", "openai", or "cascaded". Empty uses the
	// server's configured default. An unknown or unconfigured provider is rejected at start with a
	// provider_unavailable error. This is what lets a tester switch backends
	// per session ("laufend wechseln") without a server redeploy.
	Provider string `json:"provider,omitempty"`
	// MediaProvider selects native conversation media for a registered-agent
	// binding: assemblyai, deepgram, openai (GPT-Live client delegation),
	// gemini or xai (one delegating function). Reasoning/tools stay with that agent.
	// Empty retains the existing registered-agent transport for older clients.
	MediaProvider string `json:"media_provider,omitempty"`
	// TranscriptionMode selects AssemblyAI native speed versus accuracy.
	// Other providers reject an explicit mode rather than silently map it.
	TranscriptionMode string `json:"transcription_mode,omitempty"`
	// ThinkMode selects who reasons on a native Deepgram or AssemblyAI session: "managed" (default, the
	// vendor's own model) or "platform" (the owner's platform model mode through the Gateway, with the
	// Companion and wiki as tools). Speech-to-speech providers reject "platform".
	ThinkMode string `json:"think_mode,omitempty"`
	// MediaTransport selects where microphone and model audio move. Empty
	// defaults to "websocket" for existing clients. "livekit" keeps this
	// WebSocket as the control channel and moves audio through LiveKit tracks.
	MediaTransport string `json:"media_transport,omitempty"`
	TurnReceipts   bool   `json:"turn_receipts,omitempty"`
	Voice          string `json:"voice,omitempty"`
	Locale         string `json:"locale,omitempty"`
	// Timezone is the user's IANA zone (e.g. "Europe/Berlin") for the
	// session's local date and time; empty or unknown uses Europe/Berlin.
	Timezone       string `json:"timezone,omitempty"`
	Model          string `json:"model,omitempty"`
	Thinking       string `json:"thinking,omitempty"` // "off" | "low" | "medium" | "high"
	ProactiveAudio bool   `json:"proactive_audio,omitempty"`
	ProactiveVideo bool   `json:"proactive_video,omitempty"`
	// Raw activity-detection policy override. Pipeline translates these to
	// the kernel's internal enums.
	ActivityDetection *ActivityDetectionFrame `json:"activity_detection,omitempty"`
	Speaker           *speaker.Options        `json:"speaker,omitempty"`
	// Optional durable instruction layered on top of the role's prompt.
	SystemPromptOverride string `json:"system_prompt_override,omitempty"`
	// ConversationControl opts this client into typed assistant mode actions.
	// Omission preserves existing clients. Session identities are server-owned.
	ConversationControl *ConversationControlStart `json:"conversation_control,omitempty"`
	// FrontDoor opts a plain session into spoken mode and Companion routing.
	FrontDoor *FrontDoorStart `json:"front_door,omitempty"`
	// Wake marks a session a device opened on a wake word candidate. The
	// device runs its detector at a low cutoff and sends its pre-roll and
	// the following speech as soon as the server reports state "verifying";
	// the server looks for the phrase in that audio. A device that cued
	// listening gets wake_verified and the session always continues: the
	// check only cuts a matched phrase off the audio the provider hears. A
	// silent candidate is cued by wake_verified and ends with wake_rejected
	// when the phrase is missing. Ignored for LiveKit media and on servers
	// without a wake verifier. A registered-agent start on WebSocket media with
	// a wake candidate, one-shot conversation_control and no provider of its
	// own is Assist: it runs on the Companion route (STT, Companion, TTS) where
	// the server has one, not on the account's Voice Agent model.
	Wake *WakeCandidate `json:"wake,omitempty"`
	// DeviceCapabilities advertises the client's audio format, duplex mode,
	// supported local device_action kinds ("timer", "volume", "mute"), and
	// local timer capacity so the server adapts negotiation and fallbacks.
	DeviceCapabilities *DeviceCapabilities `json:"device_capabilities,omitempty"`
	// DeviceID identifies the speaking edge device for multi-device wake arbitration.
	DeviceID string `json:"device_id,omitempty"`
	// AreaID is the structured room/area slug where the speaking device sits (e.g. "kitchen").
	AreaID string `json:"area_id,omitempty"`
	// RoomName is the human-readable room name where the speaking device sits (e.g. "Küche").
	RoomName string `json:"room_name,omitempty"`
}

// DeviceAudioFormat declares one audio direction's codec and PCM parameters.
type DeviceAudioFormat struct {
	Codec      string `json:"codec,omitempty"` // "pcm16" | "opus"
	SampleRate int    `json:"sample_rate,omitempty"`
	Channels   int    `json:"channels,omitempty"`
}

// DeviceCapabilities declares the connected client's hardware and local action capabilities.
type DeviceCapabilities struct {
	AudioIn        *DeviceAudioFormat `json:"audio_in,omitempty"`
	AudioOut       *DeviceAudioFormat `json:"audio_out,omitempty"`
	Duplex         string             `json:"duplex,omitempty"` // "full_aec" | "full_energy" | "half_duplex"
	Actions        []string           `json:"actions,omitempty"`
	MaxLocalTimers int                `json:"max_local_timers,omitempty"`
}

// SupportsAction reports whether the client explicitly advertised support for
// the given local device action family (e.g. "timer", "volume", "mute"). Nil
// capabilities fail closed so clients without a device_action handler never
// receive false confirmations.
func (c *DeviceCapabilities) SupportsAction(name string) bool {
	if c == nil {
		return false
	}
	needle := strings.ToLower(strings.TrimSpace(name))
	for _, a := range c.Actions {
		if strings.EqualFold(strings.TrimSpace(a), needle) {
			return true
		}
	}
	return false
}

// EffectiveTimerLimit clamps serverMax to the device's advertised local timer
// capacity when positive and lower than serverMax.
func (c *DeviceCapabilities) EffectiveTimerLimit(serverMax int) int {
	if c != nil && c.MaxLocalTimers > 0 && c.MaxLocalTimers < serverMax {
		return c.MaxLocalTimers
	}
	return serverMax
}

// sanitizeDeviceLabel trims and bounds client-supplied device/room labels and
// strips control characters so room hints stay safe in prompts and logs.
func sanitizeDeviceLabel(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	return strings.TrimSpace(strings.Join(strings.Fields(b.String()), " "))
}

// WakeCandidate is the device's stage-one detection.
type WakeCandidate struct {
	// Phrase is the device's phrase id, e.g. "hey_jarvis"; the server
	// config maps ids to the words it checks.
	Phrase string `json:"phrase"`
	// Score is the device detector's window mean, 0..1 (diagnostics only).
	Score float64 `json:"score,omitempty"`
	// PrerollMs is how much audio before the detection the device sends
	// first, so the phrase itself is in the verified audio.
	PrerollMs int `json:"preroll_ms,omitempty"`
	// Silent says that the device gave no sign of listening yet. It waits for
	// the verdict and stays idle when the phrase is missing.
	Silent bool `json:"silent,omitempty"`
	// DeviceID optionally identifies the waking satellite when omitted on StartFrame.
	DeviceID string `json:"device_id,omitempty"`
	// RMSDB is the speech energy in dBFS around detection (used for multi-device arbitration).
	RMSDB *float64 `json:"rms_db,omitempty"`
	// SNRDB is the signal-to-noise ratio in dB above ambient floor (used for multi-device arbitration).
	SNRDB *float64 `json:"snr_db,omitempty"`
}

// WakeResultFrame is wake_verified or wake_rejected. Phrase is the canonical
// id of the candidate; clients and routing may act on it.
type WakeResultFrame struct {
	Type   string `json:"type"`
	Phrase string `json:"phrase,omitempty"`
	// Matched on wake_verified says whether the phrase was found. A device
	// that tunes its own cutoff learns from it, not from the frame type.
	Matched *bool `json:"matched,omitempty"`
	// Reason optionally explains why a wake candidate was rejected (e.g. "arbitrated_to_closer_device").
	Reason string `json:"reason,omitempty"`
}

type ConversationControlStart struct {
	Version int    `json:"version"`
	Mode    string `json:"mode"`
}

// FrontDoorStart opts a plain realtime session into transcript routing
// (front_door.go). It is a top-level start field on purpose: a server that
// does not know it ignores it, so a device can send it before the server
// supports it. Routes lists the route_switch targets the client can act on
// (only "agent"; unknown entries are ignored). Without routes the client gets
// conversation_mode receipts but never a route_switch. Unavailable names the
// routes the client tried and could not open for this request (only "agent"):
// this plain session then answers in their place and says so in its first
// answer, and it offers no switch to them. Mode "conversation" opens the
// session as a Voice Agent conversation (the person tapped the assistant);
// empty or "oneshot" is Assist: single answers, at most three rounds.
type FrontDoorStart struct {
	Version     int      `json:"version"`
	Routes      []string `json:"routes,omitempty"`
	Unavailable []string `json:"unavailable,omitempty"`
	Mode        string   `json:"mode,omitempty"`
}

// ConversationModeFrame invokes the agent-owned command from a client button.
type ConversationModeFrame struct {
	Type      string `json:"type"`
	Version   int    `json:"version"`
	Mode      string `json:"mode"`
	RequestID string `json:"request_id"`
}

// ActivityDetectionFrame maps to voiceagent.ActivityDetectionPolicy.
type ActivityDetectionFrame struct {
	Automatic         bool   `json:"automatic"`
	StartSensitivity  string `json:"start_sensitivity,omitempty"`
	EndSensitivity    string `json:"end_sensitivity,omitempty"`
	PrefixPaddingMs   int32  `json:"prefix_padding_ms,omitempty"`
	SilenceDurationMs int32  `json:"silence_duration_ms,omitempty"`
	ActivityHandling  string `json:"activity_handling,omitempty"`
	TurnCoverage      string `json:"turn_coverage,omitempty"`
}

// TextFrame carries an injected text turn from the client.
type TextFrame struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

// ToolResponseFrame resolves a tool call issued by the server.
type ToolResponseFrame struct {
	Type     string         `json:"type"` // "tool_response"
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
	// Scheduling and FollowUpInstructions are host-only (never accepted from
	// a client frame): see live.ToolResponse.
	Scheduling           string `json:"-"`
	FollowUpInstructions string `json:"-"`
}

// AdvanceStepFrame asks the server-side workflow runner to move from the
// active sequence step to the next step. StepID is reserved for future direct
// jumps; v1 advances linearly through the authored sequence.
type AdvanceStepFrame struct {
	Type   string `json:"type"` // "advance_step"
	StepID string `json:"step_id,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ── server → client ─────────────────────────────────────────────────────────

type StateFrame struct {
	Type string `json:"type"` // "state"
	EventFrameFields
	State string `json:"state"`
	// Provider and MediaTransport are populated on the session_ready frame:
	// the resolved backend that actually serves THIS session (after the
	// start.provider → voice-preference → server-default precedence ran) and
	// the media transport actually applied ("websocket" | "livekit").
	// Clients gate provider-dependent behavior — e.g. sending `cancel` — on
	// these fields being present.
	Provider       string `json:"provider,omitempty"`
	MediaTransport string `json:"media_transport,omitempty"`
}

type TranscriptFrame struct {
	Type string `json:"type"` // "input_transcript" | "output_transcript"
	EventFrameFields
	Text              string  `json:"text"`
	Done              bool    `json:"done"`
	SpeakerLabel      string  `json:"speaker_label,omitempty"`
	PersonID          string  `json:"person_id,omitempty"`
	DisplayName       string  `json:"display_name,omitempty"`
	SpeakerConfidence float64 `json:"speaker_confidence,omitempty"`
}

type ToolCallFrame struct {
	Type string `json:"type"` // "tool_call"
	EventFrameFields
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type SequenceStepFrame struct {
	Type       string `json:"type"` // "sequence_step"
	SequenceID string `json:"sequence_id,omitempty"`
	StepID     string `json:"step_id"`
	StepIndex  int    `json:"step_index,omitempty"`
	Status     string `json:"status"` // "entered" | "completed" | "sequence_completed"
	Reason     string `json:"reason,omitempty"`
}

// DeviceActionReceipt carries a built-in voice/edge device utility action
// (timer_set, timer_cancel, timer_ring, volume_set, volume_delta, mute) for
// local execution on edge, desktop, and mobile clients (D-2026-12-20-02).
type DeviceActionReceipt struct {
	Action  string         `json:"action"`
	Payload map[string]any `json:"payload,omitempty"`
}

type EventFrame struct {
	Type string `json:"type"` // "event"
	EventFrameFields
	Conversation *a2a.VoiceModeReceipt   `json:"conversation,omitempty"`
	Route        *RouteSwitchReceipt     `json:"route,omitempty"`
	Turn         *store.VoiceTurnReceipt `json:"turn,omitempty"`
	DeviceAction *DeviceActionReceipt    `json:"device_action,omitempty"`
}

type InterruptedFrame struct {
	Type string `json:"type"` // "interrupted"
	EventFrameFields
}

type ErrorFrame struct {
	Type string `json:"type"` // "error"
	Code string `json:"code"`
	// Class is the user-facing reason class (cascaded.ErrorClass: limit,
	// outage, right, consent, expired). Every voice client renders its
	// localized text from it; Message is English guidance for logs and
	// integrators, never the text a surface shows. Absent for a code the
	// model leaves unclassed (credential rejections, request faults).
	Class   string `json:"class,omitempty"`
	Message string `json:"message"`
	// Fatal means this session is ending; turn failures otherwise remain usable.
	Fatal bool `json:"fatal,omitempty"`
	// Remediation is a short, machine-friendly hint on how to unblock the
	// refused capability. It is emitted for the codes ErrorRemediation
	// covers; codes whose message already is the whole story omit it.
	Remediation string `json:"remediation,omitempty"`
	// RequestID correlates this frame with the server's request log. It is
	// the id the RequestID middleware attached to the WebSocket upgrade, so
	// every error frame of one session carries the same value.
	RequestID string `json:"request_id,omitempty"`
}

// errorRemediation maps error codes to the one action that unblocks them.
// Codes absent from the map carry no remediation: their message already
// names the whole fix, or no client-side action exists.
var errorRemediation = map[string]string{
	"start_required":                "send a start frame as the first message on this socket",
	"provider_unavailable":          "start with a provider this server configured, or omit provider to use its default",
	"invalid_media_transport":       "use media_transport \"websocket\" or \"livekit\"",
	"media_transport_unsupported":   "start with a native realtime provider, or use media_transport \"websocket\"",
	"media_transport_unavailable":   "configure the LiveKit media bridge, or use media_transport \"websocket\"",
	"audio_transport_mismatch":      "send audio through the LiveKit room, not as binary WebSocket frames",
	"tool_response_unsupported":     "drop tool_response frames for this provider",
	"auth_expired":                  "start a new voice session through the authenticated session endpoint",
	"per_device_limit_exceeded":     "end a running voice conversation on this device, then start again; other devices of the account do not count",
	"global_limit_exceeded":         "try again in a moment; the hosted voice service is at its overall capacity",
	"account_device_limit_exceeded": "end a voice session on one of the account's other devices, then start again",
}

// ErrorRemediation returns the remediation hint for a wire error code, or ""
// when the code has none. Exported so the handler layer stays the only place
// that decides which codes carry guidance.
func ErrorRemediation(code string) string { return errorRemediation[code] }

type SessionEndFrame struct {
	Type string `json:"type"` // "session_end"
	EventFrameFields
	Reason string `json:"reason"` // "idle" | "go_away" | "client" | "error" | "shutdown" | "max_duration" | "authorization_expired" | "wake_rejected"
}

type PongFrame struct {
	Type string `json:"type"` // "pong"
}

type EventFrameFields struct {
	AISessionID      string         `json:"ai_session_id,omitempty"`
	EventType        string         `json:"event_type,omitempty"`
	EventTypes       []string       `json:"event_types,omitempty"`
	ProviderMetadata map[string]any `json:"provider_metadata,omitempty"`
	// ExpectsReply rides on the frame that carries a reply's turn_end: true
	// when the assistant's reply hands the turn back (a question or an
	// invitation), so a one-shot client takes one more user turn on the same
	// session. Absent when the turn had no reply text or was interrupted.
	ExpectsReply *bool `json:"expects_reply,omitempty"`
}

// envelope is a lightweight struct for peeking at incoming frames before
// fully decoding them.
type envelope struct {
	Type string `json:"type"`
}
