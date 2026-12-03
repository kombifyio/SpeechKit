package gemini

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// overlapSession records whether two writes were ever in flight at once; the
// real genai session writes to a gorilla WebSocket, which panics on that.
type overlapSession struct {
	inFlight atomic.Int32
	overlap  atomic.Bool
}

func (s *overlapSession) write() error {
	if s.inFlight.Add(1) > 1 {
		s.overlap.Store(true)
	}
	time.Sleep(time.Millisecond)
	s.inFlight.Add(-1)
	return nil
}
func (s *overlapSession) SendRealtimeInput(genai.LiveRealtimeInput) error       { return s.write() }
func (s *overlapSession) SendToolResponse(genai.LiveToolResponseInput) error    { return s.write() }
func (s *overlapSession) SendContextUpdate(genai.LiveClientContextUpdate) error { return s.write() }
func (s *overlapSession) Receive() (*genai.LiveServerMessage, error)            { select {} }
func (s *overlapSession) Close() error                                          { return nil }

// Regression: tool responses, context updates and video frames sent from their
// own goroutines must not write concurrently with streamed audio.
func TestSessionWritesAreSerialised(t *testing.T) {
	session := &overlapSession{}
	p := &Provider{session: session, lastConfig: &live.LiveConfig{Model: "gemini-4-live"}}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch idx % 4 {
			case 0:
				_ = p.SendAudio([]byte{0, 0})
			case 1:
				_ = p.SendToolResponse(live.ToolResponse{ID: "call", Name: "tool"})
			case 2:
				_ = p.UpdateInstructions(context.Background(), live.LiveConfig{FrameworkPrompt: "updated"})
			case 3:
				_ = p.SendVideo("image/jpeg", []byte{0xff, 0xd8})
			}
		}(i)
	}
	wg.Wait()
	if session.overlap.Load() {
		t.Fatal("concurrent session writes reached the WebSocket")
	}
}
