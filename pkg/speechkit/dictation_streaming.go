package speechkit

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
)

// ErrUnsupportedAudioFormat is returned by a DictationStreamProvider when the
// requested speaker.AudioFormat is one its realtime API cannot accept — e.g.
// AssemblyAI's v3 streaming API exposes no channel parameter and decodes the
// socket as a single channel, so stereo would transcribe as braided garbage
// rather than fail. Providers wrap it with %w.
//
// Format support is per-provider, not a property of the format (Deepgram
// serves stereo natively), so this is deliberately not a protocol-level
// validation: the router's fallback loop treats it like any other start
// failure and tries the next candidate. Only when no provider can serve the
// format does it reach a caller, who should errors.Is it to report a format
// problem rather than invite a blind retry of the same doomed format.
var ErrUnsupportedAudioFormat = errors.New("speechkit: unsupported audio format for this dictation stream provider")

// DictationStreamOptions configures provider-native live transcription for
// Dictation and meeting transcription. It is intentionally separate from
// speaker.Options because plain dictation must not require diarization.
type DictationStreamOptions struct {
	// VocabularyHints is dictionary bias, separate from explicit PromptHint/Keyterms.
	VocabularyHints customize.RecognitionHints
	// Options and provider overrides use the same precedence as batch STT.
	RequestOptions            provideropts.Values
	Options                   provideropts.Values
	ProviderOptions           provideropts.Values
	ProviderOptionsByProvider map[string]provideropts.Values
	SessionID                 uint64
	ProviderProfileID         string
	Language                  string
	Model                     string
	InterimResults            bool
	EndpointingMs             int
	TurnDetection             bool
	Keyterms                  []string
	PromptHint                string
	Diarization               bool
	// CompleteCapture asks for one final event that transcribes the complete
	// capture after Finalize, instead of finals cut while audio still arrives.
	// A live final is the provider's first pass over a moving window and can
	// miss words that a pass over the finished recording keeps, so a caller
	// that commits once at the end sets this. Events before the final are
	// drafts, sent only with InterimResults. A provider that cannot serve it
	// returns an ordinary live stream; see [IsCompleteCaptureStream].
	CompleteCapture bool
}

// CompleteCaptureStream is implemented by a [DictationStream] whose only
// final event is the transcript of the complete capture.
type CompleteCaptureStream interface {
	CompleteCapture() bool
}

// IsCompleteCaptureStream reports whether stream's final covers the complete
// capture. The finals of any other stream are live passes: a caller that owns
// the full recording must not commit them as its transcript.
func IsCompleteCaptureStream(stream DictationStream) bool {
	complete, ok := stream.(CompleteCaptureStream)
	return ok && complete.CompleteCapture()
}

// DictationStreamProvider is implemented by STT providers that can consume
// raw PCM frames and emit draft/final transcript events without waiting for a
// completed WAV upload.
type DictationStreamProvider interface {
	StartDictationStream(ctx context.Context, opts DictationStreamOptions, format speaker.AudioFormat) (DictationStream, error)
}

// DictationStreamAvailability is implemented by a [DictationStreamProvider]
// whose live dictation depends on how it is configured — one adapter type
// that serves several vendors, only some of which stream. Providers without
// it stream whenever they implement DictationStreamProvider.
type DictationStreamAvailability interface {
	SupportsDictationStream() bool
}

// AsDictationStreamProvider returns p as a [DictationStreamProvider] when it
// can serve provider-native live dictation as configured.
func AsDictationStreamProvider(p any) (DictationStreamProvider, bool) {
	streamer, ok := p.(DictationStreamProvider)
	if !ok {
		return nil, false
	}
	if gate, gated := p.(DictationStreamAvailability); gated && !gate.SupportsDictationStream() {
		return nil, false
	}
	return streamer, true
}

// DictationStreamSink consumes provider-native live dictation events. Drafts
// are allowed to update UI state, but only final events may reach output or
// persistence.
type DictationStreamSink interface {
	HandleDictationStreamEvent(ctx context.Context, event DictationStreamEvent, opts DictationStreamSinkOptions) error
}

// DictationStreamSessionEnder is an optional [DictationStreamSink] extension.
// The recording controller calls it once when the user stops a
// provider-native session, after the stream drained and every final reached
// the sink, so a sink that held output back while the microphone was open
// can deliver it. A cancelled recording does not end its session this way.
type DictationStreamSessionEnder interface {
	EndDictationStreamSession(ctx context.Context, sessionID uint64, opts DictationStreamSinkOptions)
}

// DictationStreamSinkOptions carries host metadata needed to commit final
// provider-stream events through the same path as batch transcription.
type DictationStreamSinkOptions struct {
	// Target is the host delivery target of the final transcript; see
	// [OutputTarget]. Untyped values are accepted until the field becomes
	// OutputTarget in v0.69.0.
	Target             any
	QuickNote          bool
	QuickNoteID        int64
	Language           string
	RecordingSessionID int64
	// CaptureChannel names the capture source feeding this stream, and
	// CaptureEpoch is the wall clock the session's timeline is measured from.
	// Sinks stamp final events with the elapsed offset so parallel channels of
	// one meeting can be interleaved. A zero epoch disables the timeline.
	CaptureChannel string
	CaptureEpoch   time.Time
}

// DictationStream is a provider-neutral realtime dictation session.
type DictationStream interface {
	SendPCM(ctx context.Context, pcm []byte) error
	Finalize(ctx context.Context) error
	Receive(ctx context.Context) (DictationStreamEvent, error)
	Close() error
}

// DictationStreamEvent is the provider-neutral event emitted by
// DictationStream.Receive.
type DictationStreamEvent struct {
	Sequence       int64
	SessionID      uint64
	SegmentID      uint64
	ProviderItemID string
	Text           string
	IsFinal        bool
	// Flushed marks a stream's answer to a flush (a request to recognise the audio received so far without ending,
	// such as Deepgram's Finalize): Text holds the words of the current utterance so far and IsFinal is false,
	// because later audio continues the utterance. Streams that cannot flush never set it.
	Flushed    bool
	Language   string
	Provider   string
	Model      string
	Confidence float64
	Words      []WordConfidence
	Speakers   *speaker.DiarizationResult
}

// Transcript converts the event into a [Transcript] with the same text,
// language, provider, model, confidence and session/segment identity, and
// SegmentFinal set from IsFinal. Words are copied; Speakers is shared.
func (e DictationStreamEvent) Transcript() Transcript {
	return Transcript{
		Text:           e.Text,
		Language:       e.Language,
		Provider:       e.Provider,
		Model:          e.Model,
		Confidence:     e.Confidence,
		SessionID:      e.SessionID,
		SegmentID:      e.SegmentID,
		ProviderItemID: e.ProviderItemID,
		SegmentFinal:   e.IsFinal,
		Words:          append([]WordConfidence(nil), e.Words...),
		Speakers:       e.Speakers,
	}
}
