package cascaded

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/tts"
)

var (
	// ErrNotConfigured is returned by Connect when a required dependency
	// (STT or Agent) was not supplied to New.
	ErrNotConfigured = errors.New("cascaded: dependency not configured")
	// ErrClosed is returned by Receive once the provider has been closed.
	ErrClosed = errors.New("cascaded: provider closed")
)

// Provider is a turn-based STT -> LLM -> TTS voice agent. It implements
// the small contract documented on this type's methods; [LiveProvider]
// wraps it into the richer [live.LiveProvider] interface realtime session
// hosts expect.
type Provider struct {
	stt             STT
	recognizer      RecognitionStreamer
	complete        func(text, locale string) bool
	onSpeechStart   func()
	liveTurn        *liveTurn
	agent           Agent
	tts             TTS
	speakerStreamer speaker.StreamingProvider
	cfg             Config
	logger          *slog.Logger

	// Per-session live config from Connect()
	locale              string
	voice               string
	systemPrompt        string
	refinement          string
	speaker             speaker.Options
	keyterms            []string
	prompt              string
	normalizeTranscript func(string) string
	sessionCtx          context.Context
	sessionCancel       context.CancelFunc

	// Turn state
	pendingSTT         int64
	sttStreamed        bool
	sttNoted           bool
	mu                 sync.Mutex
	buffer             []byte
	pendingTexts       []pendingTextTurn
	lastVoiceAt        time.Time
	lastSoundAt        time.Time // like lastVoiceAt, also for sounds too quiet for a voice; zero: the buffer holds only the room
	heardFrom          int       // where in the buffer the first sound begins, while lastSoundAt is set
	voicedUntil        int       // where in the buffer the last voiced chunk ended, while lastVoiceAt is set
	soundedUntil       int       // where in the buffer the last audible chunk ended, while lastSoundAt is set
	voiceScanned       int       // byte offset into buffer already scanned in 10 ms windows
	roomScanned        int       // byte offset into buffer already fed to room.hear (always even)
	quietRun           int       // consecutive windows of a possible quiet syllable after a clear voice
	quietUntil         int       // its end in the current turn, never a new onset
	voiceRun           int       // consecutive 10 ms windows above voice level during trailing silence
	soundRun           int       // consecutive 10 ms windows above sound level during trailing silence
	pendingSince       time.Time // wall time the current unconfirmed trailing sound began; zero when none
	pendingUntil       int       // buffer end of the latest unconfirmed or quiet trailing sound (invalidates stale early/flush)
	confirmTimer       *time.Timer
	confirmGen         uint64
	confirmAt          time.Time
	lastChunkAt        time.Time // time of last audio when a device drains its backlog and then stops
	liveFrom           int       // where in the buffer the live turn begins, while there is one
	endRequested       bool      // the client ended the audio: the buffer is a turn whatever it holds
	wake               *wakeTurn // the wake turn being spoken (StartWake)
	wakePreroll        int       // bytes of the device's pre-roll still to arrive: they join the buffer, never the room
	room               roomLevel
	history            []conversationTurn
	activeTurnSeq      uint64
	latestSubmittedSeq uint64
	cancelledThrough   uint64
	pendingAudioChunks int
	activeTurnCancel   context.CancelFunc
	turnActive         bool
	turnOutputting     bool // the agent works on the active turn or speaks its reply
	replyBegan         bool // the active turn's reply can be heard (its first sound left)
	bargeVoicedMs      int64
	notUnderstood      int // turns in a row answered with "not understood"; processor loop only
	// For the turn-commit log line: when the first chunk of the turn being buffered arrived, and how many chunks it
	// took. Diagnostics only; they decide nothing.
	turnFirstChunkAt time.Time
	turnChunks       int

	// Processing channels
	messages  chan *Message
	triggers  chan struct{}
	closeOnce sync.Once
	closedCh  chan struct{}

	speakerStreamMu     sync.Mutex
	speakerStream       speaker.SpeakerStream
	speakerStreamCancel context.CancelFunc
}

// STT is the STT surface the provider uses. In production this is the
// same *stt.Router that serves /v1/dictation/transcribe.
type STT interface {
	Route(ctx context.Context, audio []byte, audioDurationSecs float64, opts stt.TranscribeOpts) (*stt.Result, error)
}

// Agent is the LLM surface the provider uses. In production this is the
// Genkit agent flow defined by flows.DefineAgentFlow.
type Agent interface {
	Run(ctx context.Context, input AgentInput) (AgentOutput, error)
}

// TTS is the TTS surface the provider uses. Optional; nil drops audio
// frames and keeps OutputTranscript-only emission.
type TTS interface {
	Synthesize(ctx context.Context, text string, opts tts.SynthesizeOpts) (*tts.Result, error)
}

// Deps bundles everything the bootstrap hands to the provider.
type Deps struct {
	STT STT
	// Recognizer is optional. When set, speech is recognised while the user is
	// still speaking and the turn ends as soon as the recogniser hears the
	// speaker stop; STT stays the fallback for every turn the stream cannot serve.
	Recognizer RecognitionStreamer
	// CompleteUtterance is optional and needs Recognizer. When the user pauses, the provider asks a recognition that
	// can ([RecognitionFlusher]) for the words so far and CompleteUtterance is asked about them, on the recognition's
	// goroutine (locale is the turn's language); it must answer at once, without I/O. Words it calls complete (a
	// spoken command that needs nothing more) end the turn after the short silence that follows the recogniser's own
	// end of an utterance, instead of the longer silence timer. Every other turn waits as before.
	CompleteUtterance func(text, locale string) bool
	// OnSpeechStart is optional. It runs, on its own goroutine, when a user starts speaking after a pause (the first
	// voiced chunk after at least a second of silence), so a host can prepare the agent leg that follows the turn.
	OnSpeechStart   func()
	Agent           Agent
	TTS             TTS
	SpeakerStreamer speaker.StreamingProvider
	Config          Config
	// Logger receives the provider's diagnostics. Nil falls back to
	// slog.Default() at log time.
	Logger *slog.Logger
}

// NewProvider constructs a provider without starting background work.
// Connect() initializes the goroutine that performs turn processing.
func NewProvider(deps Deps) *Provider {
	cfg := deps.Config.WithDefaults()
	return &Provider{
		stt:             deps.STT,
		recognizer:      deps.Recognizer,
		complete:        deps.CompleteUtterance,
		onSpeechStart:   deps.OnSpeechStart,
		agent:           deps.Agent,
		tts:             deps.TTS,
		speakerStreamer: deps.SpeakerStreamer,
		cfg:             cfg,
		logger:          deps.Logger,
		messages:        make(chan *Message, 16),
		triggers:        make(chan struct{}, 4),
		closedCh:        make(chan struct{}),
	}
}

// Bridging a host's LLM flow to Agent is the host's job so this public package
// carries no AI-runtime dependency; SpeechKit's own server does it in
// app/internal/ai/flowadapt.NewCascadedAgent. Embedders supply their own Agent.
