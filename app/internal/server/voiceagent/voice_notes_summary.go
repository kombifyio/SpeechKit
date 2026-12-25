//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

// First-class Voice Agent notes (workspace notes route) and dialogue summaries (the Companion chat of the session),
// per D-2026-12-20-02. The conversation itself is written turn by turn (spoken_turns.go), so a session's end has
// nothing left to store.
const (
	nativeSaveNoteTool            = "save_note"
	nativeSaveDialogueSummaryTool = "save_dialogue_summary"

	maxVoiceNoteResponseBytes = 8 << 10
	voiceSummarySaveTimeout   = 8 * time.Second
)

func (cfg LiveConfigFrame) notesToolAvailable() bool {
	return cfg.NotesEndpoint != "" && cfg.DirectEndpoint == nil && cfg.AgentTargetID != "" && cfg.AgentEndpoint != ""
}

func (cfg LiveConfigFrame) summaryToolAvailable() bool {
	return cfg.DirectEndpoint == nil && cfg.AgentTargetID != "" && cfg.AgentEndpoint != ""
}

func notesAndSummaryToolDefinitions(behavior string, hasNotes, hasCompanion bool) []ToolDefinitionFrame {
	var tools []ToolDefinitionFrame
	if hasNotes {
		tools = append(tools, ToolDefinitionFrame{
			Name:        nativeSaveNoteTool,
			Description: "Save a spoken note directly into the user's notes workspace. Runs in parallel without pausing the conversation.",
			ParametersJSONSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":         map[string]any{"type": "string", "description": "Short note title (max 160 chars)."},
					"body_markdown": map[string]any{"type": "string", "description": "Note contents formatted as clean Markdown."},
					"space_id":      map[string]any{"type": "string", "description": "Optional notes space ID; omit for the user's primary space."},
				},
				"required": []string{"title", "body_markdown"},
			},
			Behavior: behavior,
		})
	}
	if hasCompanion {
		tools = append(tools, ToolDefinitionFrame{
			Name:        nativeSaveDialogueSummaryTool,
			Description: "Save a concise summary of this voice conversation (key decisions, facts, open tasks) as a message in the user's Companion chat.",
			ParametersJSONSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"summary":      map[string]any{"type": "string", "description": "Concise structured summary, in the language of the conversation."},
					"action_items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional follow-up items mentioned in the dialogue."},
				},
				"required": []string{"summary"},
			},
			Behavior: behavior,
		})
	}
	return tools
}

// runSaveNoteTool posts a note to the Gateway's voice notes endpoint
// (`POST /v1/speechkit/voiceagent/notes`) with a fresh body-bound turn proof.
func (p *registeredNativeProvider) runSaveNoteTool(ctx context.Context, cfg LiveConfigFrame, call ToolCall) map[string]any {
	failure := func(code string) map[string]any { return map[string]any{"error": code} }
	secret := ""
	if p.sessions != nil && p.sessions.signingSecret != nil {
		secret = strings.TrimSpace(p.sessions.signingSecret())
	}
	if !cfg.notesToolAvailable() || secret == "" {
		return failure("notes_unavailable")
	}
	title := stringArg(call.Args, "title")
	bodyMarkdown := stringArg(call.Args, "body_markdown")
	if title == "" || bodyMarkdown == "" {
		return failure("notes_arguments_invalid")
	}
	payload := map[string]any{
		"title":           title,
		"body_markdown":   bodyMarkdown,
		"idempotency_key": "voice-note:" + firstNonBlank(call.ID, cfg.VoiceSessionID),
	}
	if spaceID := stringArg(call.Args, "space_id"); spaceID != "" {
		payload["space_id"] = spaceID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return failure("notes_arguments_invalid")
	}
	signed := cfg
	signed.AgentEndpoint = cfg.NotesEndpoint
	headers, err := registeredAgentHeaders(signed, secret)(ctx, a2a.RequestContext{
		TargetAgentID: cfg.AgentTargetID,
		SessionID:     firstNonBlank(cfg.AISessionID, cfg.VoiceSessionID),
		RequestBody:   body,
	})
	if err != nil {
		if errors.Is(err, errAuthorizationExpired) {
			return failure("auth_expired")
		}
		return failure("notes_unavailable")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.NotesEndpoint, bytes.NewReader(body))
	if err != nil {
		return failure("notes_unavailable")
	}
	request.Header = headers.Clone()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := p.wikiHTTPClient().Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return failure("notes_timeout")
		}
		return failure("notes_unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return failure("permission_denied")
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return failure("notes_unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxVoiceNoteResponseBytes+1))
	if err != nil || len(data) > maxVoiceNoteResponseBytes {
		return map[string]any{"saved": true, "title": title}
	}
	var decoded map[string]any
	if json.Unmarshal(data, &decoded) == nil && decoded != nil {
		return decoded
	}
	return map[string]any{"saved": true, "title": title}
}

func (p *registeredNativeProvider) sendNativeToolResult(call ToolCall, result map[string]any) {
	p.mu.Lock()
	ctx, closed := p.ctx, p.closed
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	if closed || ctx == nil || ctx.Err() != nil || !ok {
		return
	}
	frame := ToolResponseFrame{ID: call.ID, Name: call.Name, Response: result}
	if p.provider == "gemini" {
		frame.Scheduling = string(live.ToolResponseSchedulingWhenIdle)
	}
	_ = responder.SendToolResponse(frame)
}

func (p *registeredNativeProvider) answerSaveNote(call ToolCall) {
	p.mu.Lock()
	baseCtx, closed, cfg := p.ctx, p.closed, p.binding
	p.mu.Unlock()
	if closed || baseCtx == nil {
		return
	}
	runCtx, cancel := context.WithTimeout(baseCtx, 8*time.Second)
	p.registerDelegationCancel(call.ID, cancel)
	defer func() {
		cancel()
		p.unregisterDelegationCancel(call.ID)
	}()
	result := p.runSaveNoteTool(runCtx, cfg, call)
	p.sendNativeToolResult(call, result)
}

// answerSaveDialogueSummary writes the summary the person asked for into the chat, as the Companion's answer to that
// request.
func (p *registeredNativeProvider) answerSaveDialogueSummary(call ToolCall) {
	summary := dialogueSummaryText(call.Args)
	if summary == "" {
		p.sendNativeToolResult(call, map[string]any{"error": "summary_required"})
		return
	}
	p.mu.Lock()
	session, closed, cfg := p.ctx, p.closed, p.binding
	p.mu.Unlock()
	if closed || session == nil {
		return
	}
	target := spokenTurnURL(cfg)
	if target == "" {
		p.sendNativeToolResult(call, map[string]any{"error": "summary_destination_unavailable"})
		return
	}
	// A summary asked for in the last sentence is still written when the person hangs up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(session), voiceSummarySaveTimeout)
	defer cancel()
	ended, complete, request := p.spoken.takeRequest()
	if complete {
		p.writeSpokenTurn(session, ended)
	}
	if err := p.chatWrite(cfg, target, spokenTurn{user: request, answer: summary})(ctx); err != nil {
		slog.Warn("voiceagent: dialogue summary not written to the chat", "session_id", cfg.VoiceSessionID, "err", err)
		p.sendNativeToolResult(call, map[string]any{"error": "summary_persistence_failed"})
		return
	}
	p.sendNativeToolResult(call, map[string]any{"saved": true, "destination": "companion_chat"})
}

func dialogueSummaryText(args map[string]any) string {
	summary := stringArg(args, "summary")
	if summary == "" {
		return ""
	}
	var items strings.Builder
	rawItems, _ := args["action_items"].([]any)
	for _, item := range rawItems {
		if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
			items.WriteString("\n- " + strings.TrimSpace(text))
		}
	}
	if items.Len() == 0 {
		return summary
	}
	return summary + "\n" + items.String()
}
