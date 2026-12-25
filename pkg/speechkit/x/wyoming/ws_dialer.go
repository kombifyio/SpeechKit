package wyoming

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	wsDialTimeout        = 10 * time.Second
	wsWriteTimeout       = 5 * time.Second
	maxOutputTurnBytes   = 64 * 1024
	defaultSpeechKitPort = "8080"
)

// WebSocketDialer connects satellites to a SpeechKit server's voiceagent.v1
// REST mint + WebSocket endpoint, supporting ordered failover across multiple
// server URLs (e.g. local LAN server first, remote fallback).
type WebSocketDialer struct {
	// ServerURLs is an ordered list of base SpeechKit URLs (e.g. "http://127.0.0.1:8080").
	ServerURLs []string
	// BasePath defaults to "/v1" when empty and is appended to any path prefix on ServerURL.
	BasePath string
	// BearerToken is sent in Authorization on session mint when non-empty.
	// Plaintext http/ws transport with a bearer token is permitted only for
	// loopback or RFC 1918 private LAN addresses unless AllowInsecureTokenTransport is true.
	BearerToken                 string
	AllowInsecureTokenTransport bool
	// Provider optionally selects a backend on the StartFrame.
	Provider string
	// Mode is "oneshot" (Assist) or "conversation" (Voice Agent). Defaults to "oneshot".
	Mode string
	// HTTPClient overrides the default HTTP client used for ticket minting and WS upgrade.
	HTTPClient *http.Client
}

type mintTicketResponse struct {
	SessionID     string `json:"session_id"`
	Ticket        string `json:"ticket"`
	WSSubprotocol string `json:"ws_subprotocol"`
}

// Dial mints a ticket against the first healthy SpeechKit server in ServerURLs,
// upgrades the WebSocket using the `ticket.<t>` subprotocol, and sends the
// initial StartFrame carrying device capabilities and room context.
func (d *WebSocketDialer) Dial(ctx context.Context, opts StartOptions) (UpstreamSession, error) {
	if len(d.ServerURLs) == 0 {
		return nil, errors.New("wyoming: at least one SpeechKit server URL is required")
	}
	var lastErr error
	for _, rawBase := range d.ServerURLs {
		base := strings.TrimSpace(rawBase)
		if base == "" {
			continue
		}
		sess, err := d.dialOne(ctx, base, opts)
		if err == nil {
			return sess, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("wyoming: no valid SpeechKit server URLs")
	}
	return nil, lastErr
}

func (d *WebSocketDialer) dialOne(ctx context.Context, rawBaseURL string, opts StartOptions) (UpstreamSession, error) {
	parsedBase, err := validateBaseURL(rawBaseURL, strings.TrimSpace(d.BearerToken) != "", d.AllowInsecureTokenTransport)
	if err != nil {
		return nil, err
	}
	basePath := strings.TrimSpace(d.BasePath)
	if basePath == "" {
		basePath = "/v1"
	}
	if !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	basePath = strings.TrimRight(basePath, "/")

	client := d.safeHTTPClient()
	dialCtx, dialCancel := context.WithTimeout(ctx, wsDialTimeout)
	defer dialCancel()

	mintURL := deriveMintURL(parsedBase, basePath)
	req, err := http.NewRequestWithContext(dialCtx, http.MethodPost, mintURL, bytes.NewReader([]byte(`{"media_transport":"websocket"}`)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(d.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wyoming: mint session failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("wyoming: mint session HTTP %d", resp.StatusCode)
	}
	var ticket mintTicketResponse
	if err := json.Unmarshal(body, &ticket); err != nil {
		return nil, fmt.Errorf("wyoming: parse mint ticket: %w", err)
	}
	if ticket.SessionID == "" || ticket.Ticket == "" {
		return nil, errors.New("wyoming: mint response missing session_id or ticket")
	}
	subproto := "ticket." + ticket.Ticket
	if ticket.WSSubprotocol != "" && ticket.WSSubprotocol != subproto {
		return nil, errors.New("wyoming: mint subprotocol mismatch")
	}

	wsURL, err := deriveWSURL(parsedBase, basePath, ticket.SessionID)
	if err != nil {
		return nil, err
	}
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient:   client,
		Subprotocols: []string{subproto},
	})
	if err != nil {
		return nil, fmt.Errorf("wyoming: websocket dial failed: %w", err)
	}
	conn.SetReadLimit(512 * 1024)

	mode := strings.TrimSpace(d.Mode)
	if mode == "" {
		mode = "oneshot"
	}
	duplex := strings.TrimSpace(opts.Duplex)
	if duplex == "" {
		duplex = "half_duplex"
	}
	actions := opts.Actions
	if actions == nil {
		actions = []string{}
	}
	maxTimers := opts.MaxLocalTimers
	if maxTimers < 0 {
		maxTimers = 0
	}
	startFrame := map[string]any{
		"type":            "start",
		"media_transport": "websocket",
		"front_door": map[string]any{
			"version": 1,
			"mode":    mode,
		},
		"device_capabilities": map[string]any{
			"audio_in": map[string]any{
				"codec":       "pcm16",
				"sample_rate": SpeechKitUplinkRate,
				"channels":    1,
			},
			"audio_out": map[string]any{
				"codec":       "pcm16",
				"sample_rate": SpeechKitDownlinkRate,
				"channels":    1,
			},
			"duplex":           duplex,
			"actions":          actions,
			"max_local_timers": maxTimers,
		},
	}
	if d.Provider != "" {
		startFrame["provider"] = d.Provider
	}
	if opts.Locale != "" {
		startFrame["locale"] = opts.Locale
	}
	if opts.DeviceID != "" {
		startFrame["device_id"] = opts.DeviceID
	}
	if opts.AreaID != "" {
		startFrame["area_id"] = opts.AreaID
	}
	if opts.RoomName != "" {
		startFrame["room_name"] = opts.RoomName
	}
	if opts.WakePhrase != "" {
		wake := map[string]any{"phrase": opts.WakePhrase}
		if opts.WakeScore > 0 {
			wake["score"] = opts.WakeScore
		}
		if opts.PrerollMs > 0 {
			wake["preroll_ms"] = opts.PrerollMs
		}
		if opts.DeviceID != "" {
			wake["device_id"] = opts.DeviceID
		}
		if opts.RMSDB != nil {
			wake["rms_db"] = *opts.RMSDB
		}
		if opts.SNRDB != nil {
			wake["snr_db"] = *opts.SNRDB
		}
		if opts.SilentWake {
			wake["silent"] = true
		}
		startFrame["wake"] = wake
	}
	rawStart, err := json.Marshal(startFrame)
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "marshal_start")
		return nil, err
	}
	if err := conn.Write(dialCtx, websocket.MessageText, rawStart); err != nil {
		_ = conn.Close(websocket.StatusInternalError, "write_start")
		return nil, err
	}

	readCtx, readCancel := context.WithCancel(ctx)
	ws := &wsUpstreamSession{
		conn:   conn,
		events: make(chan UpstreamEvent, 64),
		cancel: readCancel,
	}
	go ws.readLoop(readCtx)
	return ws, nil
}

// safeHTTPClient clones the configured client (or constructs a fresh one) with
// redirect following disabled so Bearer tokens and ticket subprotocols are
// never forwarded across origins.
func (d *WebSocketDialer) safeHTTPClient() *http.Client {
	var base http.Client
	if d.HTTPClient != nil {
		base = *d.HTTPClient
	}
	if base.Timeout <= 0 {
		base.Timeout = wsDialTimeout
	}
	base.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &base
}

type wsUpstreamSession struct {
	conn      *websocket.Conn
	events    chan UpstreamEvent
	cancel    context.CancelFunc
	writeMu   sync.Mutex
	closeOnce sync.Once
}

func (s *wsUpstreamSession) SendAudio(ctx context.Context, pcm16k []byte) error {
	// Chunk cleanly inside SendAudio so every caller (Wyoming bridge or
	// standalone satellite) stays below SpeechKit's 64 KiB frame cap.
	n := len(pcm16k) - (len(pcm16k) % 2)
	for off := 0; off < n; off += maxWSBinaryChunk {
		end := off + maxWSBinaryChunk
		if end > n {
			end = n
		}
		wCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
		s.writeMu.Lock()
		err := s.conn.Write(wCtx, websocket.MessageBinary, pcm16k[off:end])
		s.writeMu.Unlock()
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *wsUpstreamSession) SendAudioEnd(ctx context.Context) error {
	return s.sendJSON(ctx, map[string]any{"type": "audio_end"})
}

func (s *wsUpstreamSession) SendCancel(ctx context.Context) error {
	return s.sendJSON(ctx, map[string]any{"type": "cancel"})
}

func (s *wsUpstreamSession) sendJSON(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	wCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.Write(wCtx, websocket.MessageText, raw)
}

func (s *wsUpstreamSession) Events() <-chan UpstreamEvent {
	return s.events
}

// Close cancels the read loop and closes the underlying WebSocket immediately
// without waiting for a close handshake or any stalled write mutex.
func (s *wsUpstreamSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.cancel()
		err = s.conn.CloseNow()
	})
	return err
}

func frameHasEventType(frame map[string]any, want string) bool {
	if stringField(frame, "event_type") == want {
		return true
	}
	rawTypes, ok := frame["event_types"].([]any)
	if !ok {
		return false
	}
	for _, item := range rawTypes {
		if str, ok := item.(string); ok && str == want {
			return true
		}
	}
	return false
}

func normalizeTranscriptCompare(text string) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r > 127 {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func accumulateTranscript(previous, next string, final bool) string {
	if next == "" {
		return previous
	}
	if previous == "" {
		return next
	}
	if strings.HasPrefix(next, previous) {
		return next
	}
	if strings.HasPrefix(previous, next) {
		return previous
	}
	prevNorm := normalizeTranscriptCompare(previous)
	nextNorm := normalizeTranscriptCompare(next)
	if prevNorm != "" && nextNorm != "" {
		if nextNorm == prevNorm || strings.HasPrefix(nextNorm, prevNorm) {
			return next
		}
		if strings.HasPrefix(prevNorm, nextNorm) {
			if final {
				return next
			}
			return previous
		}
		// Corrected final transcripts often revise punctuation/casing or an earlier
		// word while sharing the leading word(s) with the interim draft.
		if final {
			prevFirst := strings.Fields(prevNorm)
			nextFirst := strings.Fields(nextNorm)
			if len(prevFirst) > 0 && len(nextFirst) > 0 && prevFirst[0] == nextFirst[0] {
				return next
			}
		}
	}
	if len(previous)+len(next) > maxOutputTurnBytes {
		remain := maxOutputTurnBytes - len(previous)
		if remain <= 0 {
			return previous
		}
		return previous + next[:remain]
	}
	return previous + next
}

func isUserEndOfTurnFrame(frame map[string]any) bool {
	meta, ok := frame["provider_metadata"].(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"provider_event", "raw_event", "event", "type"} {
		if raw := stringField(meta, key); raw == "EagerEndOfTurn" || raw == "EndOfTurn" {
			return true
		}
	}
	return false
}

func (s *wsUpstreamSession) readLoop(ctx context.Context) {
	defer close(s.events)
	var inputTurn string
	var outputTurn string
	assistantOutputSeen := false
	for {
		msgType, data, err := s.conn.Read(ctx)
		if err != nil {
			return
		}
		if msgType == websocket.MessageBinary {
			if len(data) > 0 {
				assistantOutputSeen = true
				s.emit(ctx, UpstreamEvent{Type: "audio", Audio: data})
			}
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		ft := stringField(frame, "type")
		turnEnded := frameHasEventType(frame, "turn_end")
		var expects *bool
		if v, ok := frame["expects_reply"].(bool); ok {
			expects = &v
		}
		switch ft {
		case "input_transcript":
			text := stringField(frame, "text")
			done, _ := frame["done"].(bool)
			inputTurn = accumulateTranscript(inputTurn, text, done)
			if done {
				s.emit(ctx, UpstreamEvent{
					Type: "input_transcript",
					Text: inputTurn,
					Done: true,
				})
				inputTurn = ""
			}
		case "output_transcript":
			text := stringField(frame, "text")
			done, _ := frame["done"].(bool)
			if text != "" || done {
				assistantOutputSeen = true
			}
			outputTurn = accumulateTranscript(outputTurn, text, done)
			assistantTurnEnd := turnEnded && !isUserEndOfTurnFrame(frame)
			if done || assistantTurnEnd {
				s.emit(ctx, UpstreamEvent{
					Type:         "output_transcript",
					Text:         outputTurn,
					Done:         done,
					TurnEnded:    assistantTurnEnd,
					ExpectsReply: expects,
				})
				if done {
					outputTurn = ""
				}
				if assistantTurnEnd {
					assistantOutputSeen = false
				}
			}
		case "state":
			if turnEnded && !isUserEndOfTurnFrame(frame) && (assistantOutputSeen || expects != nil) {
				assistantOutputSeen = false
				s.emit(ctx, UpstreamEvent{Type: "turn_end", TurnEnded: true, ExpectsReply: expects})
			}
		case "interrupted":
			outputTurn = ""
			assistantOutputSeen = false
			s.emit(ctx, UpstreamEvent{Type: "interrupted", Interrupted: true})
		case "event":
			if da, ok := frame["device_action"].(map[string]any); ok {
				action := stringField(da, "action")
				payload, _ := da["payload"].(map[string]any)
				if action != "" {
					s.emit(ctx, UpstreamEvent{
						Type:          "device_action",
						DeviceAction:  action,
						DevicePayload: payload,
					})
				}
			}
			// Ignore user-speech end-of-turn signals (e.g. Deepgram EagerEndOfTurn / EndOfTurn)
			// that fire before assistant audio/output begins; only complete turns once assistant
			// output was observed or the server attached a follow-up expects_reply decision.
			if turnEnded && !isUserEndOfTurnFrame(frame) && (assistantOutputSeen || expects != nil) {
				assistantOutputSeen = false
				s.emit(ctx, UpstreamEvent{Type: "turn_end", TurnEnded: true, ExpectsReply: expects})
			}
		case "error":
			s.emit(ctx, UpstreamEvent{
				Type:         "error",
				ErrorCode:    stringField(frame, "code"),
				ErrorMessage: stringField(frame, "message"),
			})
		case "session_end":
			s.emit(ctx, UpstreamEvent{
				Type:           "session_end",
				SessionEnded:   true,
				SessionEndCode: stringField(frame, "reason"),
			})
			return
		}
	}
}

func (s *wsUpstreamSession) emit(ctx context.Context, ev UpstreamEvent) {
	select {
	case s.events <- ev:
	case <-ctx.Done():
	}
}

func validateBaseURL(raw string, hasToken, allowInsecureToken bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, errors.New("wyoming: invalid server URL")
	}
	if u.User != nil {
		return nil, errors.New("wyoming: server URL must not contain userinfo")
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		if hasToken && !allowInsecureToken && !isLocalOrPrivateHost(u.Hostname()) {
			return nil, errors.New("wyoming: refusing plaintext bearer token to non-local host")
		}
		return u, nil
	default:
		return nil, fmt.Errorf("wyoming: unsupported server scheme %q", u.Scheme)
	}
}

func isLocalOrPrivateHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".local") {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		ip = ip.Unmap()
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	// Resolve literal hostnames only via net.ParseIP check above; fail closed for unknown public DNS names.
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate()
	}
	return false
}

func joinBasePath(baseURL *url.URL, basePath, suffix string) string {
	prefix := strings.TrimRight(baseURL.Path, "/")
	if prefix == "/" {
		prefix = ""
	}
	combined := path.Clean("/" + strings.TrimLeft(prefix+basePath+suffix, "/"))
	return combined
}

func deriveMintURL(baseURL *url.URL, basePath string) string {
	u := *baseURL
	u.Path = joinBasePath(baseURL, basePath, "/voiceagent/sessions")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func deriveWSURL(baseURL *url.URL, basePath, sessionID string) (string, error) {
	u := *baseURL
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("wyoming: unsupported server scheme %q", u.Scheme)
	}
	u.Path = joinBasePath(baseURL, basePath, "/voiceagent/sessions/"+url.PathEscape(sessionID)+"/ws")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}
