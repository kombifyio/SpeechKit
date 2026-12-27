package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/pcmresample"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// UpdateInstructions sends a fresh session.update with new instructions/tools.
// Implements live.LiveInstructionUpdater so the kernel can refresh persona prompts
// without forcing a reconnect.
func (p *Provider) UpdateInstructions(ctx context.Context, cfg live.LiveConfig) error {
	p.mu.Lock()
	if p.conn == nil {
		p.mu.Unlock()
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	cfgCopy := cfg
	if cfgCopy.Model == "" && p.lastConfig != nil {
		cfgCopy.Model = p.lastConfig.Model
	}
	p.lastConfig = &cfgCopy
	p.mu.Unlock()
	return p.sendSessionUpdate(ctx, cfgCopy)
}

// micTail tracks only trailing digital silence at the 16 kHz microphone rate.
// Never carry a release across reconnects or infer speech from an RMS threshold.
type micTail struct {
	conn  *websocket.Conn
	quiet int // consecutive zero samples after the last nonzero sample
}

const (
	samplesPerMs = pcmresample.MicSampleRate / 1000
	maxTailMs    = 2100
)

func (m *micTail) record(conn *websocket.Conn, pcm []byte) {
	samples := len(pcm) / 2
	for i := samples - 1; i >= 0; i-- {
		if pcm[i*2] != 0 || pcm[i*2+1] != 0 {
			m.conn = conn
			m.quiet = min(samples-1-i, maxTailMs*samplesPerMs)
			return
		}
	}
	if m.conn == conn {
		m.quiet = min(m.quiet+samples, maxTailMs*samplesPerMs)
	}
}

// A toggle-talk device can stop sending samples on the last phoneme. Supply
// the missing silence in one append so server_vad can finish without a timer.
// Allow a small guard for frame alignment and the detector's speech tail.
// Bound the allocation even for an unreasonable client override.
func (m micTail) missingMs(silenceMs int32) int {
	if silenceMs <= 0 {
		silenceMs = 500 // Realtime server_vad default
	}
	const guardMs = 100
	return max(0, min(int(silenceMs), maxTailMs-guardMs)+guardMs-m.quiet/samplesPerMs)
}

// SendAudio resamples a 16 kHz mic chunk to 24 kHz and forwards it as a
// base64-encoded input_audio_buffer.append event. Empty chunks are no-ops.
func (p *Provider) SendAudio(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	if err := appendPCM(conn, chunk, true); err != nil {
		return err
	}
	if p.BuildSession == nil {
		p.input.record(conn, chunk)
	}
	return nil
}

func appendPCM(conn *websocket.Conn, pcm []byte, upsample bool) error {
	body, err := pcmresample.AudioAppendEvent("input_audio_buffer.append", pcm, upsample)
	if err != nil {
		return fmt.Errorf("openai realtime: marshal frame: %w", err)
	}
	return conn.Write(context.Background(), websocket.MessageText, body)
}

// SendAudioStreamEnd finishes a released microphone. Never commit manually
// with server VAD. Racing its automatic commit can terminate the session
// with input_audio_buffer_commit_empty. Other Realtime dialects retain their
// own endpointing semantics.
func (p *Provider) SendAudioStreamEnd() error {
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	p.mu.RLock()
	conn, cfg := p.conn, p.lastConfig
	p.mu.RUnlock()
	if conn == nil {
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	tail := p.input
	p.input = micTail{}
	if p.BuildSession == nil && tail.conn != conn {
		return nil // silence only, already ended, or audio from an old socket
	}
	activity := sessionActivity(cfg)
	if activity.Automatic {
		if p.BuildSession != nil {
			return nil
		}
		if ms := tail.missingMs(activity.SilenceDurationMs); ms > 0 {
			return appendPCM(conn, make([]byte, ms*(openaiInputSampleRate/1000)*2), false)
		}
		return nil
	}
	if err := p.sendJSON(conn, map[string]any{"type": "input_audio_buffer.commit"}); err != nil {
		return err
	}
	return p.sendJSON(conn, map[string]any{"type": "response.create"})
}

func sessionActivity(cfg *live.LiveConfig) live.ActivityDetectionPolicy {
	if cfg == nil {
		return live.ActivityDetectionPolicy{}
	}
	resolved := live.ResolveLiveOptions("openai", "realtime.openai.gpt-realtime-2", *cfg, nil, nil)
	return ResolveActivityDetection(cfg.Policies.ActivityDetection, resolved)
}

// CancelResponse cancels the in-progress model response with the Realtime
// `response.cancel` client event (tap-to-interrupt). The server truncates
// generation and answers with `response.done`, which Receive maps to a turn
// end. A cancel that races an already-finished response yields the non-fatal
// `response_cancel_not_active` error event, which parseEvent swallows.
func (p *Provider) CancelResponse() error {
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	return p.sendJSON(conn, map[string]any{"type": "response.cancel"})
}

// SendText injects a text-only user turn and triggers a response.
func (p *Provider) SendText(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	if err := p.sendJSON(conn, map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": text},
			},
		},
	}); err != nil {
		return err
	}
	return p.sendJSON(conn, map[string]any{"type": "response.create"})
}

// SendToolResponse delivers the host-side tool result back to the model and
// triggers a follow-up response.
func (p *Provider) SendToolResponse(response live.ToolResponse) error {
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	output := response.Response
	if output == nil {
		output = map[string]any{}
	}
	rawOutput, err := json.Marshal(output)
	if err != nil {
		return fmt.Errorf("openai realtime: marshal tool response: %w", err)
	}
	item := map[string]any{
		"type":    "function_call_output",
		"call_id": response.ID,
		"output":  string(rawOutput),
	}
	if err := p.sendJSON(conn, map[string]any{
		"type": "conversation.item.create",
		"item": item,
	}); err != nil {
		return err
	}
	if response.Scheduling == live.ToolResponseSchedulingSilent {
		// The result joins the conversation without prompting a response.
		return nil
	}
	create := map[string]any{"type": "response.create"}
	if instructions := strings.TrimSpace(response.FollowUpInstructions); instructions != "" {
		create["response"] = map[string]any{"instructions": instructions}
	}
	return p.sendJSON(conn, create)
}

// Close terminates the WebSocket. Idempotent.
func (p *Provider) Close() error {
	p.closeMu.Lock()
	defer p.closeMu.Unlock()
	if p.closed {
		return p.closeErr
	}
	p.closed = true

	p.mu.Lock()
	conn := p.conn
	p.conn = nil
	p.mu.Unlock()
	if conn == nil {
		return nil
	}
	err := conn.Close(websocket.StatusNormalClosure, "client close")
	p.closeErr = err
	return err
}

// ── internal helpers ────────────────────────────────────────────────────────

func (p *Provider) sendJSON(conn *websocket.Conn, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("openai realtime: marshal frame: %w", err)
	}
	return conn.Write(context.Background(), websocket.MessageText, body)
}

func (p *Provider) snapshotConn() *websocket.Conn {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.conn
}

func (p *Provider) resetSessionReady() {
	p.sessionReadyMu.Lock()
	defer p.sessionReadyMu.Unlock()
	p.sessionReady = make(chan struct{})
}

func (p *Provider) markSessionReady() {
	p.sessionReadyMu.Lock()
	ch := p.sessionReady
	p.sessionReadyMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
		// already closed
	default:
		close(ch)
	}
}

// sendSessionUpdate writes the configured instructions/voice/tools/turn-detection
// to the live session. It does NOT block on the session.updated ack — that
// arrives asynchronously through Receive() and the kernel session loop is the
// canonical reader.
func (p *Provider) sendSessionUpdate(ctx context.Context, cfg live.LiveConfig) error {
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}

	resolved := live.ResolveLiveOptions("openai", "realtime.openai.gpt-realtime-2", cfg, nil, nil)
	instructions := strings.TrimSpace(cfg.FrameworkPrompt)
	if refinement := strings.TrimSpace(cfg.RefinementPrompt); refinement != "" {
		if instructions == "" {
			instructions = refinement
		} else {
			instructions = instructions + "\n\n" + refinement
		}
	}
	instructions = live.AppendContextPrompt(instructions, resolved.ContextPrompt)

	session := p.buildSession(cfg, resolveOpenAIRealtimeModel(cfg.Model), instructions)

	frame := map[string]any{
		"type":    "session.update",
		"session": session,
	}

	// Use a bounded write context so a stuck server doesn't pin Connect forever.
	writeCtx, cancel := context.WithTimeout(ctx, openaiSessionUpdateTimeout)
	defer cancel()
	body, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("marshal session.update: %w", err)
	}
	if err := conn.Write(writeCtx, websocket.MessageText, body); err != nil {
		return fmt.Errorf("write session.update: %w", err)
	}
	return nil
}
