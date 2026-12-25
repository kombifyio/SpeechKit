package deepgram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// agentURL is the Voice Agent endpoint of a session: the EU endpoint for every
// account. Under the EU data profile the think model must stay in the EU too:
// Deepgram routes its managed OpenAI and Google think models through their EU
// infrastructure there, other managed think providers have no EU route, and a
// bring-your-own think endpoint has no regional guarantee, so such a session
// is refused.
func (p *Provider) agentURL(ctx context.Context) (string, error) {
	if !netsec.DataProfileEU(ctx) {
		return deepgramAgentURL, nil
	}
	if err := netsec.EUVoiceProfileError(ctx); err != nil {
		return "", err
	}
	route, err := p.thinkRoute()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(p.ThinkEndpointURL) != "" {
		return "", fmt.Errorf("a bring-your-own think endpoint has no EU route")
	}
	if !DeepgramEUThinkProvider(route.provider) {
		return "", fmt.Errorf("think provider %q has no EU route", route.provider)
	}
	return deepgramAgentURL, nil
}

// DeepgramEUThinkProvider reports whether Deepgram serves a managed think
// provider type through EU infrastructure on its EU endpoint.
func DeepgramEUThinkProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "open_ai", "google":
		return true
	}
	return false
}

// Connect dials the Deepgram Voice Agent WebSocket and sends the initial
// Settings message describing listen/think/speak and the audio formats. The
// SettingsApplied acknowledgement is consumed asynchronously by Receive().
func (p *Provider) Connect(ctx context.Context, cfg live.LiveConfig) error {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return fmt.Errorf("deepgram agent: %w", live.ErrMissingAPIKey)
	}
	// The think route is explicit: refuse before dialing when none is set.
	if _, err := p.thinkRoute(); err != nil {
		return fmt.Errorf("deepgram agent: %w", err)
	}

	agentURL, err := p.agentURL(ctx)
	if err != nil {
		return fmt.Errorf("deepgram agent: %w", err)
	}
	header := http.Header{}
	header.Set("Authorization", "Token "+cfg.APIKey)
	dial := &websocket.DialOptions{HTTPHeader: header}
	if netsec.DataProfileEU(ctx) {
		// The upgrade must not follow a redirect off the EU host.
		dial.HTTPClient = netsec.EUVoiceClient(http.DefaultClient)
	}
	conn, dialResp, err := websocket.Dial(ctx, agentURL, dial)
	if dialResp != nil && dialResp.Body != nil {
		_ = dialResp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("deepgram agent: dial: %w", err)
	}
	conn.SetReadLimit(deepgramAgentReadLimit)

	cfgCopy := cfg
	// closed/closeErr belong to closeMu — Close guards them with it. Take
	// closeMu first and mu inside it, the same order Close uses; reversing the
	// two would deadlock against a concurrent Close, and resetting them under
	// mu alone (as this did) races a reconnect against a teardown.
	p.closeMu.Lock()
	p.mu.Lock()
	p.conn = conn
	p.lastConfig = &cfgCopy
	p.mu.Unlock()
	p.closed = false
	p.closeErr = nil
	p.closeMu.Unlock()
	p.turnMu.Lock()
	p.ready = false
	p.pendingUtterance = ""
	p.turnAttempts = 0
	p.turnEffectful = false
	p.reasking = false
	p.reaskEcho = ""
	p.turnMu.Unlock()

	if err := p.sendSettings(ctx, cfgCopy); err != nil {
		_ = conn.Close(websocket.StatusInternalError, "settings failed")
		return fmt.Errorf("deepgram agent: settings: %w", err)
	}
	// The keepalive loop is detached: it runs for the whole session (until
	// Close), so it deliberately does not inherit Connect's request context.
	p.startKeepAlive() //nolint:contextcheck // detached session-lifetime keepalive; must outlive Connect's ctx
	return nil
}

// SendAudio forwards a 16 kHz PCM16 mic chunk as a binary frame. Deepgram
// accepts the mic rate directly (declared in the Settings input config), so no
// resample is needed. Empty chunks are no-ops.
func (p *Provider) SendAudio(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	return conn.Write(context.Background(), websocket.MessageBinary, chunk)
}

// SendAudioStreamEnd ends the user's turn when the microphone stream ends
// (push-to-talk release). A Flux listen leg accepts ForceEndTurn (Agent API,
// September 2026), so the agent answers at once instead of waiting for its own
// end-of-turn detection; the Nova listen leg has no client-side commit, so it
// stays a no-op there and Deepgram's server-side endpointing decides.
func (p *Provider) SendAudioStreamEnd() error {
	if !deepgramModelUsesFlux(dgFirst(p.ListenModel, deepgramListenModelDefault)) {
		return nil
	}
	conn := p.snapshotConn()
	if conn == nil {
		return nil
	}
	return p.sendJSON(conn, map[string]any{"type": "ForceEndTurn"})
}

// SendText injects a text user turn (e.g. an idle reminder) and lets the agent
// respond. Empty text is a no-op.
func (p *Provider) SendText(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	return p.sendJSON(conn, map[string]any{"type": "InjectUserMessage", "content": text})
}

func (p *Provider) InjectAgentMessage(content, behavior string) error {
	if behavior == "" {
		behavior = "queue"
	}
	switch behavior {
	case "default", "queue", "interrupt":
	default:
		return fmt.Errorf("deepgram agent: invalid injection behavior")
	}
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	return p.sendJSON(conn, map[string]any{"type": "InjectAgentMessage", "content": content, "behavior": behavior})
}

// SendToolResponse returns a host-side function result to the agent.
func (p *Provider) SendToolResponse(response live.ToolResponse) error {
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	output := response.Response
	if output == nil {
		output = map[string]any{}
	}
	raw, err := json.Marshal(output)
	if err != nil {
		return fmt.Errorf("deepgram agent: marshal tool response: %w", err)
	}
	return p.sendJSON(conn, map[string]any{
		"type":    "FunctionCallResponse",
		"id":      response.ID,
		"name":    response.Name,
		"content": string(raw),
	})
}

// UpdateInstructions refreshes the agent's system prompt without a reconnect.
// Implements live.LiveInstructionUpdater.
func (p *Provider) UpdateInstructions(ctx context.Context, cfg live.LiveConfig) error {
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	prompt := composeDeepgramPrompt(cfg)
	if prompt == "" {
		return nil
	}
	// Write directly with the caller's ctx (rather than sendJSON's detached
	// background context) so an UpdatePrompt honors the request deadline.
	body, err := json.Marshal(map[string]any{"type": "UpdatePrompt", "prompt": prompt})
	if err != nil {
		return fmt.Errorf("deepgram agent: marshal UpdatePrompt: %w", err)
	}
	return conn.Write(ctx, websocket.MessageText, body)
}

// Close terminates the WebSocket and stops the keepalive loop. Idempotent.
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
	stop := p.keepAliveStop
	p.keepAliveStop = nil
	p.mu.Unlock()

	if stop != nil {
		close(stop)
	}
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
		return fmt.Errorf("deepgram agent: marshal frame: %w", err)
	}
	return conn.Write(context.Background(), websocket.MessageText, body)
}

func (p *Provider) snapshotConn() *websocket.Conn {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.conn
}

// sendSettings writes the Voice Agent Settings message: audio formats plus the
// listen/think/speak providers and the system prompt.
func (p *Provider) sendSettings(ctx context.Context, cfg live.LiveConfig) error {
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}

	writeCtx, cancel := context.WithTimeout(ctx, deepgramAgentWriteTimeout)
	defer cancel()
	settings := p.buildSettings(cfg)
	body, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}
	// The session's own voice comes back when a language switch returns to its language.
	agent, _ := settings["agent"].(map[string]any)
	p.mu.Lock()
	p.sessionSpeak = agent["speak"]
	p.mu.Unlock()
	return conn.Write(writeCtx, websocket.MessageText, body)
}

func (p *Provider) startKeepAlive() {
	stop := make(chan struct{})
	p.mu.Lock()
	p.keepAliveStop = stop
	p.mu.Unlock()

	go func() {
		ticker := time.NewTicker(deepgramAgentKeepAlive)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				conn := p.snapshotConn()
				if conn == nil {
					return
				}
				if err := p.sendJSON(conn, map[string]any{"type": "KeepAlive"}); err != nil {
					return
				}
			}
		}
	}()
}
