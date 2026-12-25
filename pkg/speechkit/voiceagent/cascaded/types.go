// Package cascaded implements a turn-based STT -> LLM -> TTS voice agent
// provider. It is the self-hosted-friendly alternative to real-time
// native realtime providers and Moshi.
//
// The package is platform-neutral pure Go. [LiveProvider] adapts it to the
// realtime [live.LiveProvider] contract so in-process hosts can drive it
// through a [live.Session]; the speechkit-server wraps it with its own
// WebSocket adapter.
//
// Turn detection uses energy-based silence detection (RMS of the 16 kHz S16
// PCM stream). Callers that want tighter control can send an audio_end
// frame which triggers immediate processing regardless of the silence
// heuristic.
//
// Stability: Stable — no breaking change without a minor version bump and a changelog callout.
package cascaded

import "github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"

// SpeakerStreamer is the optional realtime speaker attribution add-on.
type SpeakerStreamer = speaker.StreamingProvider

// SessionConfig is the minimal per-session configuration the cascaded
// provider needs. Adapters such as [LiveProvider] translate their richer
// config types into this when calling Connect / UpdateInstructions.
type SessionConfig struct {
	Locale           string
	Voice            string
	SystemPrompt     string
	RefinementPrompt string
	Speaker          speaker.Options
	// Keyterms bias speech recognition (live and batch) towards the session's
	// vocabulary; nil sends none.
	Keyterms []string
	// Prompt carries a transcript-style vocabulary hint for prompt-biased
	// STT providers (for example Whisper-family models); empty sends none.
	Prompt string
	// NormalizeTranscript optionally rewrites finalized user transcripts
	// (post-STT synonym/substitution rules) before they are emitted and
	// sent to the agent. Nil leaves transcripts unchanged.
	NormalizeTranscript func(string) string
}

// AgentInput is the request passed to the Agent (LLM) for one turn. It mirrors
// the kernel's agent-flow input; embedders building a custom Agent fill these
// fields from the conversation.
type AgentInput struct {
	Utterance         string `json:"utterance"`
	Locale            string `json:"locale,omitempty"`
	Selection         string `json:"selection,omitempty"`
	LastTranscription string `json:"lastTranscription,omitempty"`
	SystemPrompt      string `json:"systemPrompt,omitempty"`
}

// AgentOutput is the Agent's response for one turn.
type AgentOutput struct {
	Text   string `json:"text"`
	Action string `json:"action"` // "paste", "display", "silent"
}

// Message is the subset of voice-agent message fields the cascaded path
// emits. Adapters wrap this into their richer LiveMessage type when
// forwarding to clients.
type Message struct {
	Audio                  []byte
	InputTranscript        string
	InputTranscriptDone    bool
	InputSpeakerLabel      string
	InputPersonID          string
	InputDisplayName       string
	InputSpeakerConfidence float64
	OutputTranscript       string
	OutputTranscriptDone   bool
	// ErrorCode reports a failed turn: "stt_failed", "turn_failed",
	// "internal_panic", or a recognized agent reason (see [SafeFailureCode]).
	// ErrorMessage is safe public guidance. Neither is transcript text;
	// adapters forward them as an error, never as agent speech.
	ErrorCode    string
	ErrorMessage string
	// Interrupted signals that caller speech cut across an active reply.
	Interrupted bool
	// Done marks completion of a successful turn after all its audio.
	Done bool
	// NotUnderstood marks the Done of a reply that only asked the person to say
	// it again: they clearly spoke and no recogniser found words. No
	// InputTranscript came before it. Keep listening for the repeat, and do not
	// count the turn as an answer.
	NotUnderstood bool
	// Metadata is diagnostic data a message may carry. The closing message of a
	// turn carries the turn's phase durations in milliseconds ("stt_ms",
	// "agent_first_delta_ms", "first_audio_ms", "total_ms", ...); never text.
	Metadata map[string]any
	// turnSeq tags audio chunks with the turn that produced them so Receive can
	// discard stale audio from cancelled turns without racing producers.
	turnSeq uint64
}

// CodedError is an [Agent] error that names why the turn failed with a
// stable machine code, for example "quota_exhausted" for used-up AI credits.
// The pipeline reports recognized public outcomes (see [SafeFailureCode]);
// unknown reasons become "turn_failed" without exposing diagnostic text.
type CodedError interface {
	error
	Code() string
}
