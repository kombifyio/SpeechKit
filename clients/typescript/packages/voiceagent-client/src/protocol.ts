// Frame types for the SpeechKit Voice Agent WebSocket.
//
// Source of truth: the Go structs in app/internal/server/voiceagent/protocol.go
// (the producer). docs/server/fixtures/voiceagent.v1.json is the interchange
// artifact all consumers verify against (here: protocol.fixture.test.ts);
// docs/server/asyncapi.v1.yaml documents the channel.
// Field guarantees: additive within v1; no rename/removal without v2.

// ── Client → server frames ───────────────────────────────────────────────

export interface ActivityDetectionFrame {
  automatic: boolean;
  start_sensitivity?: "" | "low" | "medium" | "high";
  end_sensitivity?: "" | "low" | "medium" | "high";
  prefix_padding_ms?: number;
  silence_duration_ms?: number;
  activity_handling?: "" | "no_interrupt" | "start_of_activity_interrupts";
  turn_coverage?:
    | ""
    | "turn_includes_only_activity"
    | "turn_includes_all_input"
    | "turn_includes_audio_activity";
}

/**
 * Speaker diarization / identification options for the session. Mirrors
 * `speaker.Options` on the server; field names are camelCase there, unlike
 * the snake_case frame fields around them.
 */
export interface SpeakerOptions {
  enabled?: boolean;
  diarization?: boolean;
  identification?: boolean;
  attribution?: boolean;
  providerProfileId?: string;
  model?: string;
  diarizationModel?: string;
  language?: string;
  speakersExpected?: number;
  minSpeakersExpected?: number;
  maxSpeakersExpected?: number;
  speakerType?: string;
  knownValues?: string[];
  knownSpeakers?: Array<{ id?: string; displayName?: string; [key: string]: unknown }>;
  preferStreaming?: boolean;
  allowProviderMapping?: boolean;
}

export interface StartFrame {
  type: "start";
  persona_id?: string;
  role_id?: string;
  sequence_id?: string;
  /**
   * Selects the realtime backend for THIS session, e.g. "openai",
   * "deepgram", "assemblyai", "cascaded", or the opt-in BYOK "gemini"
   * (only when the server operator configured Google). Empty uses the
   * server's configured default. An unknown or unconfigured provider is
   * rejected at start with a provider_unavailable error.
   */
  provider?: string;
  /** Native media backend for an authorized registered-agent voice session. */
  media_provider?: "assemblyai" | "deepgram" | "gemini" | "openai" | "gpt-live" | "xai";
  /** AssemblyAI native speech recognition profile; unsupported by other providers. */
  transcription_mode?: "balanced" | "min_latency" | "max_accuracy";
  /**
   * Who reasons on a native Deepgram or AssemblyAI session: `managed` (default,
   * the vendor's own model) or `platform` (the owner's platform model mode, with
   * the Companion and wiki as tools). Speech-to-speech providers reject `platform`
   * with `unsupported_think_mode`.
   */
  think_mode?: "managed" | "platform";
  /**
   * Where microphone and model audio move. `websocket` (default) keeps the
   * v1 binary-frame audio path; `livekit` keeps this WebSocket as the
   * control channel and moves audio through the LiveKit room minted by
   * `POST /v1/voiceagent/sessions`.
   */
  media_transport?: "websocket" | "livekit";
  voice?: string;
  locale?: string;
  model?: string;
  thinking?: "off" | "low" | "medium" | "high";
  activity_detection?: ActivityDetectionFrame;
  /** Speaker diarization / identification for this session. */
  speaker?: SpeakerOptions;
  system_prompt_override?: string;
  /** Opt into agent-owned conversation commands; supported registered roots only. */
  conversation_control?: { version: 1; mode: "oneshot" };
  /**
   * Opt a plain realtime session into spoken mode commands and Companion
   * requests (conversation_mode and route_switch receipts). Older servers
   * ignore the field; unknown routes are ignored. Mode "conversation" opens a
   * Voice Agent conversation (the person tapped); without it the session is
   * Assist: single answers, at most three rounds.
   */
  front_door?: { version: 1; routes?: string[]; mode?: "oneshot" | "conversation" };
  /**
   * Two-stage wake word: the device's low-cutoff detection. The server
   * answers state "verifying"; send the pre-roll and following speech at
   * once, then expect wake_verified or wake_rejected. Set silent when the
   * device gave no sign of listening yet: only a silent candidate is rejected,
   * every other one goes on.
   */
  wake?: { phrase: string; score?: number; preroll_ms?: number; silent?: boolean };
}

export interface ConversationModeFrame {
  type: "conversation_mode";
  version: 1;
  mode: "oneshot" | "conversation";
  request_id: string;
}

export interface VoiceModeReceipt {
  version: 1;
  mode: "oneshot" | "conversation";
  voice_session_id: string;
  conversation_session_id: string;
  request_id: string;
  status: "accepted" | "rejected";
  code?: string;
  session_projection?: { status: "ready" | "pending"; code?: string };
}

export interface TextFrame {
  type: "text";
  text: string;
}

export interface ToolResponseFrame {
  type: "tool_response";
  id: string;
  name: string;
  response: Record<string, unknown>;
}

export interface AdvanceStepFrame {
  type: "advance_step";
  step_id?: string;
  reason?: string;
}

/**
 * Body-less client control frames.
 *
 * `cancel` is tap-to-interrupt: it stops the CURRENT agent reply's downlink
 * audio. It is idempotent and always acknowledged with an `interrupted`
 * frame, even when nothing was playing, so client playback state converges.
 * Whether the reply also stops generating upstream is provider-dependent;
 * the server suppresses its downlink either way.
 */
export interface SimpleClientFrame {
  type: "audio_end" | "ping" | "stop" | "cancel";
}

export type ClientFrame =
  | StartFrame
  | TextFrame
  | ToolResponseFrame
  | AdvanceStepFrame
  | ConversationModeFrame
  | SimpleClientFrame;

// ── Server → client frames ───────────────────────────────────────────────

export type AgentState =
  | "connecting"
  | "verifying"
  | "listening"
  | "processing"
  | "speaking"
  | "recovering"
  | "deactivating"
  | "inactive";

/** SpeechKit-normalized live event meaning attached to server frames. */
export type LiveEventType =
  | "session_ready"
  | "input_partial"
  | "input_final"
  | "output_audio"
  | "output_text"
  | "tool_call"
  | "tool_result_ack"
  | "interrupted"
  | "turn_end"
  | "session_resumable"
  | "session_end"
  | "conversation_mode"
  | "route_switch";

/**
 * Optional event metadata carried by server frames (additive within v1).
 * `provider_metadata` exposes provider-native event details for
 * diagnostics and advanced hosts.
 */
export interface ServerFrameMeta {
  ai_session_id?: string;
  event_type?: LiveEventType;
  event_types?: LiveEventType[];
  provider_metadata?: Record<string, unknown>;
}

export interface StateFrame extends ServerFrameMeta {
  type: "state";
  state: AgentState;
  /**
   * Realtime backend actually serving this session. Present on the
   * `session_ready` frame only, after the server resolved
   * `start.provider` → voice preference → server default.
   */
  provider?: string;
  /** Media transport actually applied. Present on `session_ready` only. */
  media_transport?: "websocket" | "livekit";
}

export interface TranscriptFrame extends ServerFrameMeta {
  type: "input_transcript" | "output_transcript";
  /**
   * Streaming granularity is provider-dependent within v1: some backends
   * send the CUMULATIVE turn text on every frame, others send deltas.
   * Hosts that need cumulative text (e.g. teleprompter turn views) should
   * normalize with {@link accumulateTranscript} instead of assuming one
   * form.
   */
  text: string;
  done: boolean;
  /**
   * Diarization label for the voice this text came from, e.g. `S1`. Present
   * only when the session started with speaker options and the provider
   * returned an attribution.
   */
  speaker_label?: string;
  /** Identified person behind `speaker_label`, when identification ran. */
  person_id?: string;
  /** Human-readable name for `person_id`. */
  display_name?: string;
  /** Confidence in the attribution, 0..1. */
  speaker_confidence?: number;
}

/**
 * Normalizes streaming transcript text to the cumulative form regardless
 * of whether the provider streams cumulative snapshots or deltas: feed
 * every frame's `text` through it with the previous accumulated value.
 * Reset the accumulator to "" when a frame arrives with `done: true`.
 */
export function accumulateTranscript(previous: string, next: string): string {
  if (!previous) return next;
  if (!next) return previous;
  if (next.startsWith(previous)) return next; // cumulative stream
  if (previous.endsWith(next)) return previous; // duplicate tail
  return previous + next; // delta stream
}

export interface ToolCallFrame extends ServerFrameMeta {
  type: "tool_call";
  id: string;
  name: string;
  args?: Record<string, unknown>;
}

export interface SequenceStepFrame {
  type: "sequence_step";
  sequence_id?: string;
  step_id: string;
  step_index?: number;
  status: "entered" | "completed" | "sequence_completed";
  reason?: string;
}

/** Provider event frame without a more specific v1 mapping. */
export interface EventFrame extends ServerFrameMeta {
  type: "event";
  event_type: LiveEventType;
  /** A turn_end may explicitly hand the conversation back to the caller. */
  expects_reply?: boolean;
  conversation?: VoiceModeReceipt;
  /** route_switch receipt: continue on the registered Companion route and replay `utterance` as the first text frame. */
  route?: {
    version: 1;
    to: "agent";
    voice_session_id: string;
    request_id: string;
    reason: "explicit_companion" | "model_handoff";
    utterance?: string;
  };
}

export interface InterruptedFrame extends ServerFrameMeta {
  type: "interrupted";
}

export interface ErrorFrame {
  /** Absent/false is a recoverable turn error; true ends the session. */
  fatal?: boolean;
  type: "error";
  code: string;
  message: string;
  /**
   * Short machine-friendly hint on how to unblock the denied capability
   * (additive, optional).
   */
  remediation?: string;
  /**
   * Gateway/server correlation id for support and tracing (additive,
   * optional).
   */
  request_id?: string;
}

export interface SessionEndFrame extends ServerFrameMeta {
  type: "session_end";
  reason:
    | "idle"
    | "go_away"
    | "client"
    | "error"
    | "shutdown"
    | "max_duration"
    | "authorization_expired"
    | "wake_rejected";
}

/** Second-stage verdict on a start frame's wake candidate. */
export interface WakeResultFrame {
  type: "wake_verified" | "wake_rejected";
  phrase?: string;
  /** On wake_verified: whether the phrase was found in the audio. */
  matched?: boolean;
}

export interface PongFrame {
  type: "pong";
}

export type ServerFrame =
  | StateFrame
  | TranscriptFrame
  | ToolCallFrame
  | SequenceStepFrame
  | EventFrame
  | InterruptedFrame
  | ErrorFrame
  | SessionEndFrame
  | PongFrame
  | WakeResultFrame;

// ── Audio constants ──────────────────────────────────────────────────────

/** Sample rate clients must send at: 16 kHz signed-int16 mono PCM. */
export const CLIENT_SAMPLE_RATE = 16_000;

/** Sample rate the server emits at: 24 kHz signed-int16 mono PCM. */
export const SERVER_SAMPLE_RATE = 24_000;

// ── Session ticket ───────────────────────────────────────────────────────

/**
 * Prefix of the WebSocket subprotocol carrying the upgrade ticket:
 * `Sec-WebSocket-Protocol: ticket.<ticket>`. The server authenticates the
 * upgrade exclusively through this subprotocol; tickets never belong in
 * URLs.
 */
export const TICKET_SUBPROTOCOL_PREFIX = "ticket.";

export interface SessionTicket {
  session_id: string;
  ai_session_id?: string;
  /** Isolated voice, without private chat, tools, device actions or renewal. */
  media_only?: boolean;
  ticket: string;
  ws_url?: string;
  /**
   * WebSocket subprotocol value to pass during upgrade, e.g.
   * `ticket.<ticket>`. When absent, derive it with
   * `TICKET_SUBPROTOCOL_PREFIX + ticket`.
   */
  ws_subprotocol?: string;
  expires_at?: string;
  /** Voice budget deadline, distinct from the WebSocket ticket expiry. */
  budget_expires_at?: string;
  /**
   * Registered-agent session with a signed chat only: the effective session
   * deadline, the earlier of the budget and the delegated authorization. A
   * host that renews schedules the renewal before this time when present.
   */
  session_expires_at?: string;
}
