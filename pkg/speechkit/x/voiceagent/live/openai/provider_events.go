package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// Receive translates the next server event into a live.LiveMessage. Server
// events that don't map to live.LiveMessage fields (session.created/updated,
// rate-limit telemetry, etc.) are swallowed and the loop fetches the next
// frame so callers see an aligned event stream.
func (p *Provider) Receive(ctx context.Context) (*live.LiveMessage, error) {
	conn := p.snapshotConn()
	if conn == nil {
		return nil, fmt.Errorf("openai realtime: %w", live.ErrNotConnected)
	}
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, fmt.Errorf("openai realtime: ws read: %w", err)
		}
		if typ != websocket.MessageText {
			// OpenAI Realtime is JSON-only; binary frames are unexpected.
			continue
		}
		msg, swallow, err := p.parseEvent(data)
		if err != nil {
			return nil, err
		}
		if swallow {
			continue
		}
		return msg, nil
	}
}

// parseEvent translates one OpenAI Realtime server event into the kernel's
// live.LiveMessage shape. Returns (nil, true, nil) when the event should be
// swallowed (status events, rate-limit telemetry, session lifecycle).
func (p *Provider) parseEvent(data []byte) (*live.LiveMessage, bool, error) {
	var env struct {
		Type    string `json:"type"`
		EventID string `json:"event_id"`
		ItemID  string `json:"item_id"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, false, fmt.Errorf("openai realtime: decode event: %w", err)
	}
	if p.ParseEvent != nil {
		if msg, handled, err := p.ParseEvent(env.Type, data); handled || err != nil {
			return msg, msg == nil && err == nil, err
		}
	}
	switch env.Type {
	case "session.created":
		// Server has accepted the connection. We sent session.update from
		// Connect(); the canonical "ready" trigger is session.updated below.
		return nil, true, nil
	case "session.updated":
		p.markSessionReady()
		return live.NormalizeMessageEvents(&live.LiveMessage{EventType: live.LiveEventSessionReady}, env.Type), false, nil
	case "input_audio_buffer.speech_started":
		// User started speaking — used by the kernel state machine for
		// barge-in / interruption detection.
		msg := live.NormalizeMessageEvents(&live.LiveMessage{EventType: live.LiveEventInterrupted, Interrupted: true}, env.Type)
		if env.ItemID != "" {
			msg.ProviderMetadata["item_id"] = env.ItemID
		}
		return msg, false, nil
	case "input_audio_buffer.speech_stopped":
		return nil, true, nil
	case "conversation.item.input_audio_transcription.delta":
		var ev struct {
			Delta string `json:"delta"`
		}
		_ = json.Unmarshal(data, &ev)
		msg := live.NormalizeMessageEvents(&live.LiveMessage{
			EventType:       live.LiveEventInputPartial,
			InputTranscript: ev.Delta,
		}, env.Type)
		if env.ItemID != "" {
			msg.ProviderMetadata["item_id"] = env.ItemID
		}
		return msg, false, nil
	case "conversation.item.input_audio_transcription.completed":
		var ev struct {
			Transcript string `json:"transcript"`
		}
		_ = json.Unmarshal(data, &ev)
		msg := live.NormalizeMessageEvents(&live.LiveMessage{
			EventType:           live.LiveEventInputFinal,
			InputTranscript:     ev.Transcript,
			InputTranscriptDone: true,
		}, env.Type)
		if env.ItemID != "" {
			msg.ProviderMetadata["item_id"] = env.ItemID
		}
		return msg, false, nil
	case "response.audio.delta", "response.output_audio.delta":
		var ev struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			return nil, false, fmt.Errorf("openai realtime: decode audio.delta: %w", err)
		}
		audio, err := base64.StdEncoding.DecodeString(ev.Delta)
		if err != nil {
			return nil, false, fmt.Errorf("openai realtime: decode audio bytes: %w", err)
		}
		return live.NormalizeMessageEvents(&live.LiveMessage{EventType: live.LiveEventOutputAudio, Audio: audio}, env.Type), false, nil
	case "response.audio.done", "response.output_audio.done":
		// End-of-audio for this response — the server still owes us a
		// response.done, which is where we signal turn completion to the
		// kernel. Swallow audio.done to avoid double-fire.
		return nil, true, nil
	case "response.audio_transcript.delta", "response.output_audio_transcript.delta":
		var ev struct {
			Delta string `json:"delta"`
		}
		_ = json.Unmarshal(data, &ev)
		if ev.Delta != "" {
			p.transcriptStreamed = true
		}
		return live.NormalizeMessageEvents(&live.LiveMessage{
			EventType:        live.LiveEventOutputText,
			OutputTranscript: ev.Delta,
		}, env.Type), false, nil
	case "response.audio_transcript.done", "response.output_audio_transcript.done":
		var ev struct {
			Transcript string `json:"transcript"`
		}
		_ = json.Unmarshal(data, &ev)
		// The done event repeats the whole transcript; after streamed
		// deltas it only ends the text, or the reply would appear twice.
		transcript := ev.Transcript
		if p.transcriptStreamed {
			transcript = ""
		}
		p.transcriptStreamed = false
		return live.NormalizeMessageEvents(&live.LiveMessage{
			EventType:            live.LiveEventOutputText,
			OutputTranscript:     transcript,
			OutputTranscriptDone: true,
		}, env.Type), false, nil
	case "response.text.delta", "response.output_text.delta":
		var ev struct {
			Delta string `json:"delta"`
		}
		_ = json.Unmarshal(data, &ev)
		if ev.Delta != "" {
			p.textStreamed = true
		}
		return live.NormalizeMessageEvents(&live.LiveMessage{
			EventType:        live.LiveEventOutputText,
			Text:             ev.Delta,
			OutputTranscript: ev.Delta,
		}, env.Type), false, nil
	case "response.output_text.done":
		var ev struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(data, &ev)
		text := ev.Text
		if p.textStreamed {
			text = ""
		}
		p.textStreamed = false
		return live.NormalizeMessageEvents(&live.LiveMessage{
			EventType:            live.LiveEventOutputText,
			Text:                 text,
			OutputTranscript:     text,
			OutputTranscriptDone: true,
		}, env.Type), false, nil
	case "response.function_call_arguments.done":
		var ev struct {
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			return nil, false, fmt.Errorf("openai realtime: decode function_call.done: %w", err)
		}
		args := map[string]any{}
		if strings.TrimSpace(ev.Arguments) != "" {
			if err := json.Unmarshal([]byte(ev.Arguments), &args); err != nil {
				p.log().Warn("openai realtime: function call arguments not valid JSON", "name", ev.Name, "raw_len", len(ev.Arguments))
			}
		}
		return live.NormalizeMessageEvents(&live.LiveMessage{
			EventType: live.LiveEventToolCall,
			ToolCalls: []live.ToolCall{{
				ID:   ev.CallID,
				Name: ev.Name,
				Args: args,
			}},
		}, env.Type), false, nil
	case "response.done":
		p.transcriptStreamed, p.textStreamed = false, false
		return live.NormalizeMessageEvents(&live.LiveMessage{EventType: live.LiveEventTurnEnd, Done: true}, env.Type), false, nil
	case "error":
		var ev struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &ev)
		if ev.Error.Code == "response_cancel_not_active" {
			// A `response.cancel` raced a response that had already finished.
			// OpenAI keeps the session fully usable after this event, so
			// treating it as fatal would tear down the whole voice session
			// for a harmless no-op cancel. Swallow it.
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("openai realtime: server error %s/%s: %s",
			ev.Error.Type, ev.Error.Code, ev.Error.Message)
	default:
		// Many events (rate_limits.updated, response.output_item.added, etc.)
		// are observability-only. Forward-compatible swallow.
		return nil, true, nil
	}
}
