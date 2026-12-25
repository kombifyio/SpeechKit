// Package a2a adapts a registered A2A agent to SpeechKit's cascaded voice
// pipeline. SpeechKit retains STT/TTS custody; the remote endpoint owns agent
// semantics, memory, tools and authorization.
//
// Stability: Experimental — may change in any release.
package a2a

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
)

const maxErrorBody = 8 * 1024

// RequestContext identifies the exact registered-agent turn for a header
// provider that mints short-lived authorization or a signed delegation.
type RequestContext struct {
	TargetAgentID string
	SessionID     string
	RequestBody   []byte
}

// HeaderProvider supplies per-turn headers. It is deliberately generic: a
// self-hosted deployment may use a bearer key while a hosted connector can
// mint a capability lease and signed delegation without exposing either to
// SpeechKit clients.
type HeaderProvider func(context.Context, RequestContext) (http.Header, error)

// Config describes the registered A2A agent an [Agent] talks to. Endpoint,
// TargetAgentID and SessionID are required.
type Config struct {
	// Endpoint is the agent's A2A JSON-RPC URL. It must use HTTPS; plain
	// HTTP is accepted only for loopback hosts.
	Endpoint string
	// TargetAgentID names the registered agent; it is sent in the request
	// metadata and in every [RequestContext].
	TargetAgentID string
	// SessionID is the A2A contextId every turn is sent under, so the
	// remote agent can keep per-session memory.
	SessionID string
	// HTTPClient sends the turns; nil uses a client with a 60 s timeout.
	HTTPClient *http.Client
	// TurnTimeout bounds the complete request and streamed answer, including
	// custom HTTP clients. Zero uses 60 seconds. Turns are never replayed.
	TurnTimeout time.Duration
	// Headers optionally mints per-turn headers; nil adds none.
	Headers HeaderProvider
	// Conversation is an optional host-bound capability; the remote agent's
	// ordinary tool loop owns mode changes and canonical history selection.
	Conversation *ConversationSession
	// TimeZone is the user's IANA zone (e.g. "Europe/Berlin"). It is sent in
	// the request metadata so the agent reads "tomorrow at ten" as the user
	// means it. Empty sends none.
	TimeZone string
}

// Agent implements [cascaded.Agent] by forwarding each utterance to a
// registered A2A agent and returning the text parts of its answer. Build it
// with [New]; it holds no per-turn state and is safe for concurrent use.
type Agent struct {
	// OnDispatchAcknowledged reports successful HTTP response headers only.
	OnDispatchAcknowledged func(string)
	endpoint               string
	targetAgentID          string
	sessionID              string
	client                 *http.Client
	headers                HeaderProvider
	turnTimeout            time.Duration
	conversation           *ConversationSession
	timeZone               string
	conversationTurn       chan struct{}
	speechWaiter           chan struct{}
	panelRequests          map[string]struct{}
	timingMu               sync.Mutex
	lastTiming             map[string]int64
	lastTimingTurn         string
	completionMu           sync.Mutex
	completedTurn          string
	// previousMessageID is the message id of the last utterance turn this
	// agent dispatched. The remote agent may use it to continue from the
	// transcript it holds after that turn instead of reading it back; it is a
	// hint only and authorizes nothing.
	previousMu        sync.Mutex
	previousMessageID string
}

// VerifiedCompletion is true only for a matching explicit completed A2A status.
func (a *Agent) VerifiedCompletion(turnID string) bool {
	a.completionMu.Lock()
	defer a.completionMu.Unlock()
	return turnID != "" && a.completedTurn == turnID
}

// New validates config and returns an [Agent]. It fails when Endpoint is
// missing or not HTTPS (HTTP is allowed only on loopback), or when
// TargetAgentID or SessionID is blank.
func New(config Config) (*Agent, error) {
	endpoint, err := validateEndpoint(config.Endpoint)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(config.TargetAgentID) == "" {
		return nil, errors.New("speechkit a2a: target agent id is required")
	}
	if strings.TrimSpace(config.SessionID) == "" {
		return nil, errors.New("speechkit a2a: session id is required")
	}
	client := config.HTTPClient
	if client == nil {
		client = netsec.NewClient(netsec.ClientOptions{Timeout: 60 * time.Second})
	}
	// Delegated headers authorize one bound endpoint. A redirect must not
	// forward them to another endpoint, even with a host-injected HTTP client.
	safeClient := *client
	safeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	turnTimeout := config.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = 60 * time.Second
	}
	return &Agent{
		endpoint:         endpoint,
		targetAgentID:    strings.TrimSpace(config.TargetAgentID),
		sessionID:        strings.TrimSpace(config.SessionID),
		client:           &safeClient,
		headers:          config.Headers,
		turnTimeout:      turnTimeout,
		conversation:     config.Conversation,
		timeZone:         strings.TrimSpace(config.TimeZone),
		panelRequests:    make(map[string]struct{}),
		conversationTurn: make(chan struct{}, 1),
		speechWaiter:     make(chan struct{}, 1),
	}, nil
}

// Run sends one user turn as a JSON-RPC "message/stream" request and returns
// the agent's text answer with Action "display". It fails closed: a blank
// utterance, a [HeaderProvider] error (reported before any network call), a
// non-2xx status, a JSON-RPC error object (also inside an SSE stream; a
// [*TurnError] carrying the agent's typed reason), or an answer without text
// parts is an error. Streamed answers concatenate the
// text of every result event.
func (a *Agent) Run(ctx context.Context, input cascaded.AgentInput) (cascaded.AgentOutput, error) {
	return a.Stream(ctx, input, nil)
}

// Stream sends the same authorized turn as Run and emits each answer delta as
// it arrives. Returning an error from emit aborts the request without replay.
func (a *Agent) Stream(ctx context.Context, input cascaded.AgentInput, emit func(string) error) (cascaded.AgentOutput, error) {
	return a.StreamTurn(ctx, input, "", emit)
}

// StreamTurn supplies the host's canonical native final-transcript identity.
// Empty keeps the historical generated request identity. The host must bind
// turnID to one observed final utterance and never replay uncertain execution.
func (a *Agent) StreamTurn(ctx context.Context, input cascaded.AgentInput, turnID string, emit func(string) error) (cascaded.AgentOutput, error) {
	return a.streamTurn(ctx, input, turnID, emit, nil)
}

func (a *Agent) streamTurn(ctx context.Context, input cascaded.AgentInput, turnID string, emit func(string) error, command *VoiceModeCommand) (cascaded.AgentOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.turnTimeout)
	defer cancel()
	if a.conversation != nil {
		if command != nil {
			waitCtx, stopWaiting := context.WithTimeout(ctx, 2*time.Second)
			select {
			case a.conversationTurn <- struct{}{}:
			case <-waitCtx.Done():
				stopWaiting()
				// Nothing was dispatched or consumed. This is distinguishable
				// from an uncertain failure after the HTTP effect.
				return cascaded.AgentOutput{}, ErrConversationBusy
			}
			waitErr := waitCtx.Err()
			stopWaiting()
			if waitErr != nil {
				<-a.conversationTurn
				return cascaded.AgentOutput{}, ErrConversationBusy
			}
		} else {
			select {
			case a.conversationTurn <- struct{}{}:
			default:
				// Retain one observed utterance during a short mode effect. The
				// existing turn deadline/cancellation bounds this session-local wait.
				select {
				case a.speechWaiter <- struct{}{}:
				default:
					return cascaded.AgentOutput{}, ErrConversationBusy
				}
				select {
				case a.conversationTurn <- struct{}{}:
					<-a.speechWaiter
				case <-ctx.Done():
					<-a.speechWaiter
					return cascaded.AgentOutput{}, ctx.Err()
				}
			}
		}
		defer func() { <-a.conversationTurn }()
	}
	if err := ctx.Err(); err != nil {
		return cascaded.AgentOutput{}, err
	}
	if command != nil {
		if _, consumed := a.panelRequests[command.RequestID]; consumed {
			return cascaded.AgentOutput{}, errors.New("speechkit a2a: conversation command already consumed")
		}
		a.panelRequests[command.RequestID] = struct{}{}
	}
	utterance := strings.TrimSpace(input.Utterance)
	if utterance == "" && command == nil {
		return cascaded.AgentOutput{}, errors.New("speechkit a2a: utterance is required")
	}
	requestID := "speechkit-" + fmt.Sprint(time.Now().UnixNano())
	if turnID != "" {
		requestID = turnID
	}
	sessionID := a.sessionID
	speechkit := map[string]any{"targetAgentId": a.targetAgentID, "sessionId": sessionID, "locale": input.Locale}
	if a.timeZone != "" {
		speechkit["timeZone"] = a.timeZone
	}
	if a.conversation != nil {
		capability := a.conversation.Snapshot()
		if command != nil {
			requestID = voiceModeTransportID(capability.VoiceSessionID, command.RequestID)
		}
		sessionID = capability.ConversationSessionID
		speechkit["sessionId"] = sessionID
		speechkit["conversation_control"] = capability
	}
	if command == nil {
		a.previousMu.Lock()
		if a.previousMessageID != "" {
			speechkit["previousMessageId"] = a.previousMessageID
		}
		// Recorded before the request is sent: a turn that may have reached
		// the agent is the previous one for the next turn, whatever its outcome.
		a.previousMessageID = requestID
		a.previousMu.Unlock()
	}
	parts := []map[string]any{{"kind": "text", "text": utterance}}
	if command != nil {
		parts = []map[string]any{{"kind": "data", "data": command}}
	}
	wire := map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"method":  "message/stream",
		"params": map[string]any{
			"message": map[string]any{
				"kind":      "message",
				"role":      "user",
				"messageId": requestID,
				"contextId": sessionID,
				"parts":     parts,
			},
			"metadata": map[string]any{
				"speechkit": speechkit,
			},
		},
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return cascaded.AgentOutput{}, fmt.Errorf("speechkit a2a: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(body))
	if err != nil {
		return cascaded.AgentOutput{}, fmt.Errorf("speechkit a2a: build request: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "text/event-stream, application/json")
	if a.headers != nil {
		headers, headerErr := a.headers(ctx, RequestContext{TargetAgentID: a.targetAgentID, SessionID: sessionID, RequestBody: append([]byte(nil), body...)})
		if headerErr != nil {
			code := "permission_denied"
			var coded cascaded.CodedError
			if errors.As(headerErr, &coded) {
				code = cascaded.SafeFailureCode(coded.Code())
			}
			return cascaded.AgentOutput{}, &TurnError{code: code}
		}
		for key, values := range headers {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	}
	sent := time.Now()
	response, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return cascaded.AgentOutput{}, ctx.Err()
		}
		return cascaded.AgentOutput{}, &TurnError{code: "provider_unavailable"}
	}
	defer func() { _ = response.Body.Close() }()
	// Where a registered-agent turn spends its time: request to response
	// headers, to the first answer text, and to the end of the stream. The
	// perimeter's own Server-Timing phases ride along. Durations only.
	headerMs := time.Since(sent).Milliseconds()
	firstDeltaMs := int64(-1)
	orchestratorTimings := map[string]int64{}
	downstream := emit
	emit = func(delta string) error {
		if firstDeltaMs < 0 {
			firstDeltaMs = time.Since(sent).Milliseconds()
		}
		if downstream != nil {
			return downstream(delta)
		}
		return nil
	}
	defer func() {
		serverTiming := response.Header.Get("Server-Timing")
		if len(serverTiming) > 400 {
			serverTiming = serverTiming[:400]
		}
		a.recordTiming(turnID, headerMs, firstDeltaMs, time.Since(sent).Milliseconds(), serverTiming, orchestratorTimings)
		slog.Info("speechkit a2a turn timing", "target", a.targetAgentID, "status", response.StatusCode,
			"header_ms", headerMs, "first_delta_ms", firstDeltaMs, "total_ms", time.Since(sent).Milliseconds(), "server_timing", serverTiming,
			"orchestrator", orchestratorTimings)
	}()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var detail any
		_ = json.NewDecoder(io.LimitReader(response.Body, maxErrorBody)).Decode(&detail)
		code := rpcErrorCode(detail)
		if code == "turn_failed" {
			switch response.StatusCode {
			case http.StatusUnauthorized:
				code = "auth_required"
			case http.StatusForbidden:
				code = "permission_denied"
			case http.StatusTooManyRequests:
				code = "rate_limited"
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				// The agent's service was not reachable behind the perimeter: the turn never ran.
				code = "provider_unavailable"
			default:
				code = "provider_failed"
			}
		}
		return cascaded.AgentOutput{}, &TurnError{code: code}
	}
	if turnID != "" && a.OnDispatchAcknowledged != nil {
		a.OnDispatchAcknowledged(turnID)
	}

	var control func(any) error
	terminalSeen := false
	controlSeen := false
	if a.conversation != nil {
		control = func(envelope any) error {
			root, _ := envelope.(map[string]any)
			result, _ := root["result"].(map[string]any)
			metadata, _ := result["metadata"].(map[string]any)
			if _, exists := metadata["io.kombify.voice_mode"]; !exists {
				return nil
			}
			if root["id"] != requestID || controlSeen {
				return errors.New("speechkit a2a: conversation response binding rejected")
			}
			if command != nil {
				value, _ := metadata["io.kombify.voice_mode"].(map[string]any)
				if value["request_id"] != command.RequestID || (value["status"] == "accepted" && value["mode"] != command.Mode) {
					return errors.New("speechkit a2a: conversation command acknowledgement mismatch")
				}
			}
			controlSeen = true
			if err := a.projectConversation(ctx, envelope); err != nil {
				return err
			}
			value, _ := metadata["io.kombify.voice_mode"].(map[string]any)
			if command == nil && value["status"] == "rejected" {
				// The authoritative denial is already delivered. Do not let a
				// later model delta turn it into a spoken success promise.
				return &TurnError{code: "permission_denied"}
			}
			return nil
		}
	}
	// The agent reports its own per-hop spans (durations only) in a metadata-only result event.
	innerControl := control
	control = func(envelope any) error {
		root, _ := envelope.(map[string]any)
		result, _ := root["result"].(map[string]any)
		status, _ := result["status"].(map[string]any)
		responseID, idIsString := root["id"].(string)
		state, _ := status["state"].(string)
		// A stream belongs to this HTTP request even when an A2A event omits
		// JSON-RPC id; an explicit but different id is never evidence for it.
		if (root["id"] == nil || (idIsString && responseID == requestID)) && (state == "completed" || state == "TASK_STATE_COMPLETED") {
			terminalSeen = true
		}
		captureRunTimings(envelope, orchestratorTimings)
		if innerControl != nil {
			return innerControl(envelope)
		}
		return nil
	}
	var text string
	if command != nil {
		var envelope any
		if err = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&envelope); err == nil {
			if rpcError(envelope) {
				err = &TurnError{code: rpcErrorCode(envelope)}
			} else {
				err = control(envelope)
			}
		}
		if err == nil && !controlSeen {
			err = errors.New("speechkit a2a: conversation acknowledgement missing")
		}
	} else {
		text, err = readAnswerStreamControlled(response, emit, control)
	}
	if err != nil {
		if ctx.Err() != nil {
			return cascaded.AgentOutput{}, ctx.Err()
		}
		return cascaded.AgentOutput{}, err
	}
	if err := ctx.Err(); err != nil {
		return cascaded.AgentOutput{}, err
	}
	if terminalSeen && turnID != "" {
		a.completionMu.Lock()
		a.completedTurn = turnID
		a.completionMu.Unlock()
	}
	return cascaded.AgentOutput{Text: text, Action: "display"}, nil
}

func validateEndpoint(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return "", errors.New("speechkit a2a: valid endpoint is required")
	}
	host := strings.ToLower(parsed.Hostname())
	local := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !local) {
		return "", errors.New("speechkit a2a: endpoint must use HTTPS (HTTP is allowed only on loopback)")
	}
	return parsed.String(), nil
}

func readAnswerStreamControlled(response *http.Response, emit func(string) error, control func(any) error) (string, error) {
	if strings.Contains(strings.ToLower(response.Header.Get("content-type")), "text/event-stream") {
		return readSSEAnswerStreamControlled(response.Body, emit, control)
	}
	var envelope any
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&envelope); err != nil {
		return "", &TurnError{code: "provider_failed"}
	}
	if rpcError(envelope) {
		return "", &TurnError{code: rpcErrorCode(envelope)}
	}
	if control != nil {
		if err := control(envelope); err != nil {
			return "", err
		}
	}
	if text := strings.TrimSpace(answerText(envelope)); text != "" {
		if len(text) > 128<<10 {
			return "", &TurnError{code: "provider_failed"}
		}
		if emit != nil {
			if err := emit(text); err != nil {
				return "", err
			}
		}
		return text, nil
	}
	return "", errors.New("speechkit a2a: agent returned no text answer")
}

// readSSEAnswerStreamControlled joins the text of every streamed result event. Events carry
// token deltas, so whitespace at a delta's edge belongs to the answer and is
// trimmed only from the joined text.
func readSSEAnswerStreamControlled(reader io.Reader, emit func(string) error, control func(any) error) (string, error) {
	// Bound the whole response, including metadata and ignored events, not
	// only individual lines. An extra byte distinguishes truncation from EOF.
	limited := &io.LimitedReader{R: reader, N: (4 << 20) + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	var answers strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var envelope any
		if json.Unmarshal([]byte(data), &envelope) == nil {
			if rpcError(envelope) {
				return "", &TurnError{code: rpcErrorCode(envelope)}
			}
			if control != nil {
				if err := control(envelope); err != nil {
					return "", err
				}
			}
			if text := answerText(envelope); text != "" {
				if answers.Len()+len(text) > 128<<10 {
					return "", &TurnError{code: "provider_failed"}
				}
				answers.WriteString(text)
				if emit != nil {
					if err := emit(text); err != nil {
						return "", err
					}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil || limited.N == 0 {
		return "", &TurnError{code: "provider_failed"}
	}
	answer := strings.TrimSpace(answers.String())
	if answer == "" {
		return "", errors.New("speechkit a2a: agent returned no text answer")
	}
	return answer, nil
}

// TurnError is a streamed turn the agent answered with a JSON-RPC error.
// It implements [cascaded.CodedError] with an allowlisted public outcome.
type TurnError struct {
	code string
}

// Code is the safe public outcome.
func (e *TurnError) Code() string { return e.code }

func (e *TurnError) Error() string {
	return cascaded.FailureMessage(e.code)
}

// rpcErrorCode reads the typed reason a JSON-RPC error carries in
// error.data.code; the numeric JSON-RPC code says nothing about why.
func rpcErrorCode(value any) string {
	root, _ := value.(map[string]any)
	errorValue, _ := root["error"].(map[string]any)
	data, _ := errorValue["data"].(map[string]any)
	code, _ := data["code"].(string)
	if code == "" {
		code, _ = errorValue["code"].(string)
	}
	if code == "" {
		result, _ := root["result"].(map[string]any)
		metadata, _ := result["metadata"].(map[string]any)
		failure, _ := metadata["io.kombify.error"].(map[string]any)
		code, _ = failure["code"].(string)
	}
	return cascaded.SafeFailureCode(code)
}

var _ cascaded.CodedError = (*TurnError)(nil)

func rpcError(value any) bool {
	root, ok := value.(map[string]any)
	if !ok {
		return false
	}
	errorValue, exists := root["error"]
	if exists && errorValue != nil {
		return true
	}
	result, _ := root["result"].(map[string]any)
	status, _ := result["status"].(map[string]any)
	state, _ := status["state"].(string)
	switch state {
	case "failed", "rejected", "canceled", "TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_CANCELED":
		return true
	}
	return false
}

func answerText(value any) string {
	root, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	if rpcError(value) {
		return ""
	}
	result, _ := root["result"].(map[string]any)
	if result == nil {
		result = root
	}
	if text := partsText(result["parts"]); text != "" {
		return text
	}
	if artifact, ok := result["artifact"].(map[string]any); ok {
		if text := partsText(artifact["parts"]); text != "" {
			return text
		}
	}
	status, _ := result["status"].(map[string]any)
	if status["state"] == "completed" || status["state"] == "TASK_STATE_COMPLETED" {
		artifacts, _ := result["artifacts"].([]any)
		var answer strings.Builder
		for _, raw := range artifacts {
			artifact, _ := raw.(map[string]any)
			if text := partsText(artifact["parts"]); text != "" {
				answer.WriteString(text)
			} else if artifact["name"] == "run_task" {
				// The generic Agent Host's existing run_task contract carries
				// the completed answer as a data artifact, not a text delta.
				parts, _ := artifact["parts"].([]any)
				for _, rawPart := range parts {
					part, _ := rawPart.(map[string]any)
					data, _ := part["data"].(map[string]any)
					if part["kind"] == "data" {
						if text, ok := data["text"].(string); ok {
							answer.WriteString(text)
						}
					}
				}
			}
		}
		if answer.Len() > 0 {
			return answer.String()
		}
	}
	if status, ok := result["status"].(map[string]any); ok {
		if message, ok := status["message"].(map[string]any); ok {
			return partsText(message["parts"])
		}
	}
	return ""
}

func partsText(value any) string {
	parts, ok := value.([]any)
	if !ok {
		return ""
	}
	var text strings.Builder
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok || part["kind"] != "text" {
			continue
		}
		if value, ok := part["text"].(string); ok {
			text.WriteString(value)
		}
	}
	return text.String()
}

var _ cascaded.Agent = (*Agent)(nil)
