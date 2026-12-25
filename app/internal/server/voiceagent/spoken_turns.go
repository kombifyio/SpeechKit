//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Spoken turns in the person's chat.
//
// A live model answers ordinary conversation itself and asks the Companion only for what needs it
// (applyNativeDelegation). The Companion's run writes its own turn into the chat the session belongs to. A turn the
// live model answered is written here, so the chat holds the whole conversation and gets its name from it. The write
// goes to the Gateway's chat route as the person, with the session's current delegation, behind the conversation: it
// never delays an answer, and a failed write is logged and never spoken.

const (
	spokenTurnSource     = "speechkit-voice"
	spokenTurnMaxRunes   = 8000
	spokenTurnRetryAfter = 400 * time.Millisecond
)

type spokenTurn struct{ user, answer string }

// spokenTurns collects the words of the turn in progress, as the receive loop observes them.
type spokenTurns struct {
	mu sync.Mutex
	// user holds the finished pieces of what the person said, draft the piece still being recognized.
	user, draft string
	answer      string
	// answerCut: the last piece of the answer was complete, so the next one starts a new sentence.
	answerCut bool
	// over: the reply ended or was interrupted, so the next words of the person start the next turn.
	over bool
	// early: words of a new reply that arrived after a finished one and before the person's words it answers. A live
	// model's transcript of the question can come later than the beginning of its answer.
	early string
	// replied: over because the reply finished, not because it was interrupted.
	replied bool
	// companion: the Companion runs this turn and writes it into the chat itself.
	companion bool
	written   int
	previous  chan struct{} // closed when the write before is done, so the chat keeps the spoken order
}

// observe follows one provider message. It returns the turn before when the person starts the next one.
// finalRepeats says that the provider's final transcript repeats the partial ones.
func (s *spokenTurns) observe(message *LiveMessage, finalRepeats bool) (spokenTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if message.Interrupted && s.answer != "" {
		s.over = true
	}
	var ended spokenTurn
	complete := false
	if message.InputTranscript != "" {
		if s.over {
			early := s.early
			s.early = ""
			ended, complete = s.takeLocked()
			s.answer = early
		}
		if message.InputTranscriptDone && finalRepeats {
			s.draft = message.InputTranscript
		} else {
			s.draft += message.InputTranscript
		}
	}
	if message.InputTranscriptDone {
		s.user, s.draft = joinSpoken(s.user, s.draft), ""
	}
	if message.OutputTranscript != "" {
		if s.replied {
			s.early += message.OutputTranscript
		} else if s.answerCut {
			s.answer, s.answerCut = joinSpoken(s.answer, message.OutputTranscript), false
		} else {
			s.answer += message.OutputTranscript
		}
	}
	if message.OutputTranscriptDone || message.Done {
		s.answerCut = true
	}
	if message.Done && s.answer != "" {
		// A second whole reply without a word of the person belongs to the turn before it.
		s.answer, s.early = joinSpoken(s.answer, s.early), ""
		s.over, s.replied = true, true
	}
	return ended, complete
}

// finish ends the turn in progress with the session.
func (s *spokenTurns) finish() (spokenTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takeLocked()
}

// takeLocked empties the turn in progress and reports whether it is one to write: answered, and not by the Companion.
func (s *spokenTurns) takeLocked() (spokenTurn, bool) {
	turn := spokenTurn{user: strings.TrimSpace(joinSpoken(s.user, s.draft)), answer: strings.TrimSpace(joinSpoken(s.answer, s.early))}
	complete := turn.user != "" && turn.answer != "" && !s.companion
	s.user, s.draft, s.answer, s.early = "", "", "", ""
	s.answerCut, s.over, s.replied, s.companion = false, false, false, false
	return turn, complete
}

func (s *spokenTurns) companionTook() {
	s.mu.Lock()
	s.companion = true
	s.mu.Unlock()
}

// takeRequest hands over what the person just asked, for a message that answers it in the chat. A turn that is over
// comes back whole, to be written before that message. The request is empty when the Companion writes this turn. Words
// spoken in reply to the request then belong to no turn of their own.
func (s *spokenTurns) takeRequest() (ended spokenTurn, complete bool, request string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		ended, complete = s.takeLocked()
		return ended, complete, ""
	}
	if !s.companion {
		request = strings.TrimSpace(joinSpoken(s.user, s.draft))
		s.user, s.draft = "", ""
	}
	return spokenTurn{}, false, request
}

// next numbers one write and returns the write it follows, nil for the first, and its own end.
func (s *spokenTurns) next() (number int, previous, done chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	done = make(chan struct{})
	previous, s.previous = s.previous, done
	s.written++
	return s.written, previous, done
}

func joinSpoken(before, piece string) string {
	if strings.TrimSpace(before) == "" || strings.TrimSpace(piece) == "" {
		return before + piece
	}
	return strings.TrimRight(before, " ") + " " + strings.TrimLeft(piece, " ")
}

// noteSpoken follows one message of the live model and writes the turn it ends.
func (p *registeredNativeProvider) noteSpoken(message *LiveMessage) {
	finalRepeats := p.provider != "gemini" && p.provider != "gpt-live"
	if turn, complete := p.spoken.observe(message, finalRepeats); complete {
		p.mu.Lock()
		session := p.ctx
		p.mu.Unlock()
		if session != nil {
			p.writeSpokenTurn(session, turn)
		}
	}
}

// companionTakes marks the current turn as the Companion's once its run was accepted, then calls next.
func (p *registeredNativeProvider) companionTakes(next func(string)) func(string) {
	return func(turnID string) {
		p.spoken.companionTook()
		if next != nil {
			next(turnID)
		}
	}
}

func (p *registeredNativeProvider) writeSpokenTurn(session context.Context, turn spokenTurn) {
	p.mu.Lock()
	cfg := p.binding
	p.mu.Unlock()
	target := spokenTurnURL(cfg)
	if target == "" {
		return
	}
	write := p.chatWrite(cfg, target, turn)
	go func() {
		// The words were spoken: the end of the session does not withdraw them from the person's own chat.
		if err := write(context.WithoutCancel(session)); err != nil {
			slog.Warn("voiceagent: spoken turn not written to the chat", "session_id", cfg.VoiceSessionID, "err", err)
		}
	}()
}

// chatWrite takes the next place in the chat for a turn and returns the write that fills it. The caller must run it:
// the write after waits for its end.
func (p *registeredNativeProvider) chatWrite(cfg LiveConfigFrame, target string, turn spokenTurn) func(context.Context) error {
	turn.user = p.normalizeCallerText(turn.user)
	number, previous, done := p.spoken.next()
	return func(ctx context.Context) error {
		defer close(done)
		if previous != nil {
			select {
			case <-previous:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		runID := fmt.Sprintf("voice:%s:%d", cfg.VoiceSessionID, number)
		err := p.postSpokenTurn(ctx, cfg, target, runID, turn)
		if err != nil {
			// The run and message ids make a repeated write one message.
			time.Sleep(spokenTurnRetryAfter)
			err = p.postSpokenTurn(ctx, cfg, target, runID, turn)
		}
		return err
	}
}

// spokenTurnURL is the chat's message route on the Gateway that serves the session's agent, or "" for a session
// without a chat of its own.
func spokenTurnURL(cfg LiveConfigFrame) string {
	if cfg.AISessionID == "" || cfg.VoiceSessionID == "" || cfg.AgentTargetID == "" || cfg.DirectEndpoint != nil {
		return ""
	}
	endpoint, err := url.Parse(cfg.AgentEndpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return ""
	}
	return "https://" + endpoint.Host + "/v1/ai/sessions/" + url.PathEscape(cfg.AISessionID) + "/messages"
}

func (p *registeredNativeProvider) postSpokenTurn(ctx context.Context, cfg LiveConfigFrame, target, runID string, turn spokenTurn) error {
	message := func(role, idField, text string) map[string]any {
		if runes := []rune(text); len(runes) > spokenTurnMaxRunes {
			text = string(runes[:spokenTurnMaxRunes])
		}
		return map[string]any{
			"role": role, "content": text, idField: runID + ":" + role,
			"parts":    []map[string]any{{"type": "text", "text": text}},
			"metadata": map[string]any{"role": role, "status": "succeeded"},
		}
	}
	messages := []map[string]any{message("assistant", "messageId", turn.answer)}
	if turn.user != "" {
		messages = append([]map[string]any{message("user", "clientMessageId", turn.user)}, messages...)
	}
	body, err := json.Marshal(map[string]any{
		"source": spokenTurnSource, "runId": runID, "agentId": cfg.AgentTargetID, "messages": messages,
		"metadata": map[string]any{"surface": "voice", "status": "succeeded"},
	})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.agentDelegation().Credential)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Idempotency-Key", runID)
	response, err := p.wikiHTTPClient().Do(request)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("chat route answered %d", response.StatusCode)
	}
	return nil
}
