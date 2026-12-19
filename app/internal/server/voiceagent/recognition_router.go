//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
)

// DictationStreamStarter is the part of the STT router that opens provider-native live
// recognition. The router picks the provider and endpoint by the same configuration as
// streaming Dictation, so a Voice Agent turn never uses a provider or region Dictation would not.
type DictationStreamStarter interface {
	StartDictationStream(ctx context.Context, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) (speechkit.DictationStream, error)
	HasDictationStreaming() bool
}

// voiceEndpointingMs is how long the recogniser waits after the speaker stops before it commits
// the utterance. It equals the silence timer the turn used before (800 ms), so turn-taking does not change:
// at 500 ms the live journey split one spoken question into two turns (run 39820854939, a pause inside the
// sentence), which costs a user more than the 300 ms it saves. Only a turn whose words the session calls
// complete (an Assist home command, home_direct.go) ends sooner: after a short pause the cascaded provider asks
// the recogniser for the words so far (Flush), and complete words end the turn after its early-commit silence.
const voiceEndpointingMs = 800

// NewRouterRecognizer streams a registered-agent turn's speech to the router's live recognition.
// profileID is the server's Dictation primary profile: streaming Dictation pins it, and without it
// the router opens its first streaming provider in registration order (OpenAI before Deepgram in
// the hosted configuration), whose stream could not be finished for a voice turn, so every hosted
// turn fell back to batch recognition (finish_failed). It returns nil when the router has no
// provider that streams, so callers keep the batch path.
func NewRouterRecognizer(router DictationStreamStarter, profileID string) cascaded.RecognitionStreamer {
	if router == nil || !router.HasDictationStreaming() {
		return nil
	}
	return routerRecognizer{router: router, profileID: strings.TrimSpace(profileID)}
}

type routerRecognizer struct {
	router    DictationStreamStarter
	profileID string
}

func (r routerRecognizer) OpenRecognition(ctx context.Context, opts cascaded.RecognitionOptions, onFinal func()) (cascaded.Recognition, error) {
	stream, err := r.router.StartDictationStream(ctx, speechkit.DictationStreamOptions{
		Language:          strings.TrimSpace(opts.Locale),
		EndpointingMs:     voiceEndpointingMs,
		ProviderProfileID: r.profileID,
		// The session's vocabulary (product terms and custom domain words):
		// without it live recognition hears coined terms as ordinary words.
		Keyterms:   opts.Keyterms,
		PromptHint: opts.Prompt,
	}, speaker.AudioFormat{Encoding: speaker.AudioEncodingLinear16, SampleRateHz: 16000, Channels: 1})
	if err != nil {
		return nil, err
	}
	rec := &routerRecognition{stream: stream, complete: opts.Complete, done: make(chan struct{})}
	go rec.read(ctx, onFinal)
	if _, ok := stream.(streamFlusher); ok {
		return flushingRecognition{rec}, nil
	}
	return rec, nil
}

type routerRecognition struct {
	stream   speechkit.DictationStream
	complete func(text string) bool
	done     chan struct{}
	mu       sync.Mutex
	finals   []string
	err      error
	once     sync.Once
}

// streamFlusher is a live stream that recognises the audio it has received so far without ending (Deepgram's
// Finalize): its answer arrives as a draft of the current utterance marked Flushed, empty when nothing more was said.
type streamFlusher interface {
	Flush(ctx context.Context) error
}

// flushingRecognition is the recognition of a stream that can flush (cascaded.RecognitionFlusher). A stream that
// cannot gets the plain routerRecognition, so the provider never waits for a flush answer that cannot come.
type flushingRecognition struct{ *routerRecognition }

func (r flushingRecognition) Flush(ctx context.Context) error {
	return r.stream.(streamFlusher).Flush(ctx)
}

// read collects the recogniser's committed utterances until it closes or the turn ends. The answer to a flush
// goes to complete with the words of the turn so far; the provider decides what it ends, and the turn's text stays
// the finals.
func (r *routerRecognition) read(ctx context.Context, onFinal func()) {
	defer close(r.done)
	for {
		event, err := r.stream.Receive(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.mu.Lock()
				r.err = err
				r.mu.Unlock()
			}
			return
		}
		text := strings.TrimSpace(event.Text)
		if !event.IsFinal {
			if r.complete == nil || !event.Flushed {
				continue
			}
			r.mu.Lock()
			heard := strings.TrimSpace(strings.Join(append(append([]string(nil), r.finals...), text), " "))
			r.mu.Unlock()
			if heard != "" {
				r.complete(heard)
			}
			continue
		}
		if text == "" {
			continue
		}
		r.mu.Lock()
		r.finals = append(r.finals, text)
		r.mu.Unlock()
		if onFinal != nil {
			onFinal()
		}
	}
}

func (r *routerRecognition) SendPCM(ctx context.Context, pcm []byte) error {
	return r.stream.SendPCM(ctx, pcm)
}

// Finish asks the recogniser to flush and waits until it has closed, so the text holds every
// utterance of the turn.
func (r *routerRecognition) Finish(ctx context.Context) (string, error) {
	if err := r.stream.Finalize(ctx); err != nil {
		return "", err
	}
	select {
	case <-r.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return "", r.err
	}
	return strings.Join(r.finals, " "), nil
}

func (r *routerRecognition) Close() error {
	var err error
	r.once.Do(func() { err = r.stream.Close() })
	return err
}
