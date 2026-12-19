// Package gemini adapts the Google Gemini Live API (via the
// google.golang.org/genai SDK) to [live.LiveProvider]. It is an opt-in
// provider that SpeechKit never selects by default. [New] connects through the
// Gemini API with the caller's own Google AI API key in the [live.LiveConfig];
// [NewVertex] connects through Vertex AI in the caller's Google Cloud project
// with OAuth credentials, so that project's Cloud Billing account pays.
//
// Stability: Beta — API-checked; may change with a changelog callout.
package gemini

import (
	"context"
	"errors"
	"fmt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"log/slog"
	"strings"
	"sync"

	"google.golang.org/genai"
)

type geminiLiveSession interface {
	SendRealtimeInput(input genai.LiveRealtimeInput) error
	SendToolResponse(input genai.LiveToolResponseInput) error
	SendContextUpdate(input genai.LiveClientContextUpdate) error
	Receive() (*genai.LiveServerMessage, error)
	Close() error
}

var (
	_ live.LiveInstructionUpdater = (*Provider)(nil)
	_ live.LiveVideoInput         = (*Provider)(nil)
)

// Provider implements live.LiveProvider using the Google GenAI Live API.
type Provider struct {
	mu sync.RWMutex
	// writeMu serialises every write to the session: the genai Live session
	// writes to a gorilla WebSocket, which panics on concurrent writes, and
	// audio, text and tool responses are sent from different goroutines.
	writeMu    sync.Mutex
	vertex     *Vertex // nil: Gemini API with cfg.APIKey; set by NewVertex: Vertex AI
	client     *genai.Client
	session    geminiLiveSession
	resume     *live.ResumeHandle // live.Session resumption handle: DPAPI-at-rest on Windows, TTL-bounded everywhere.
	lastConfig *live.LiveConfig   // Stored for reconnection

	// Streaming transcript state tracked on the single Receive loop: Gemini Live
	// streams partial InputTranscription/OutputTranscription deltas that often
	// omit Finished=true and instead close at ModelTurn/TurnComplete/Interrupted.
	inputTranscriptOpen  bool
	outputTranscriptOpen bool

	// Logger receives this provider's diagnostics. Nil falls back to
	// slog.Default() at log time.
	Logger *slog.Logger
}

// log returns the provider's logger, or the default logger when none is set.
func (g *Provider) log() *slog.Logger { return logutil.Resolve(g.Logger) }

// defaultGeminiLiveModel resolves the default Gemini Live model from the
// canonical SpeechKit model registry (catalog.DefaultModelRegistry via
// live.DefaultLiveConfigForProvider) so future model bumps happen in one place.
// The fallback literal is only reached if the catalog entry is ever stripped.
func defaultGeminiLiveModel() string {
	if def, ok := live.DefaultLiveConfigForProvider("google"); ok {
		if model := strings.TrimSpace(def.Model); model != "" {
			return model
		}
	}
	return "gemini-live-1"
}

// New creates a Gemini Live provider.
func New() *Provider {
	return &Provider{
		resume: live.NewResumeHandle(),
	}
}

// openLive opens the Live session and ends with ctx. The genai SDK ignores the
// context while it dials and waits for the setup answer, so a silent endpoint
// would hold the caller for good; a session that opens too late is closed.
func openLive(ctx context.Context, client *genai.Client, model string, cfg *genai.LiveConnectConfig) (*genai.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type opened struct {
		session *genai.Session
		err     error
	}
	done := make(chan opened, 1)
	go func() {
		session, err := client.Live.Connect(ctx, model, cfg)
		done <- opened{session, err}
	}()
	select {
	case o := <-done:
		return o.session, o.err
	case <-ctx.Done():
		go func() {
			if o := <-done; o.err == nil {
				_ = o.session.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// Connect opens a Gemini Live session for cfg, trying cfg.FallbackModel when
// the primary model fails to connect. It implements [live.LiveProvider].
func (g *Provider) Connect(ctx context.Context, cfg live.LiveConfig) error {
	// Under the EU data profile only Vertex AI in an EU location may serve the
	// session; the Gemini API transport has no regional guarantee.
	if err := netsec.EUVoiceProfileError(ctx); err != nil {
		return fmt.Errorf("gemini live: %w", err)
	}
	if netsec.DataProfileEU(ctx) && !g.InEU() {
		return errors.New("gemini live: the EU data profile needs Vertex AI in an EU location")
	}
	requested := resolvedGeminiLiveModel(cfg)
	cfg = g.withServedModels(cfg)
	if err := validateGeminiLiveConfig(cfg); err != nil {
		return err
	}

	client, err := g.newClient(ctx, cfg)
	if err != nil {
		return fmt.Errorf("gemini live: create client: %w", err)
	}
	g.client = client

	// Build the candidate list: primary model first, then optional fallback.
	// live.ShouldTryFallback decides whether the fallback is distinct enough from
	// the primary to be worth attempting; the function is tested in isolation
	// because the genai SDK is awkward to mock end-to-end.
	primary := resolvedGeminiLiveModel(cfg)
	candidates := []string{primary}
	if fallback := strings.TrimSpace(cfg.FallbackModel); live.ShouldTryFallback(primary, fallback) {
		candidates = append(candidates, fallback)
	}

	var lastErr error
	for i, model := range candidates {
		connectCfg := buildGeminiLiveConnectConfigForModel(cfg, model)
		session, err := openLive(ctx, client, model, connectCfg)
		if err == nil {
			connectedCfg := cfg
			connectedCfg.Model = model
			g.mu.Lock()
			g.session = session
			g.lastConfig = &connectedCfg
			g.inputTranscriptOpen = false
			g.outputTranscriptOpen = false
			g.mu.Unlock()
			if i == 0 {
				g.log().Info("Gemini Live connected",
					"model", model,
					"requested_model", requested,
					"transport", g.Transport(),
					"vertex_location", g.vertexLocation(),
					"voice", connectCfg.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName,
					// configured_region is logged for compliance evidence only.
					// On the Gemini API transport it does NOT redirect traffic
					// (one global endpoint; data residency follows the Google
					// Cloud project). On Vertex, vertex_location decides where
					// the session runs. See docs/compliance/byok-gemini-region-pinning.md.
					"configured_region", cfg.Region,
				)
			} else {
				g.log().Warn("Gemini Live connected via fallback model",
					"primary", candidates[0],
					"fallback", model,
					"primary_err", lastErr,
					"transport", g.Transport(),
					"voice", connectCfg.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName,
					"configured_region", cfg.Region,
				)
			}
			return nil
		}
		lastErr = err
		if i+1 < len(candidates) {
			g.log().Warn("Gemini Live primary connect failed; trying fallback",
				"primary", model,
				"err", err,
			)
		}
	}
	return fmt.Errorf("gemini live: connect to %v: %w", candidates, lastErr)
}

// SendAudio streams one 16 kHz S16 mono PCM chunk to the session.
func (g *Provider) SendAudio(chunk []byte) error {
	g.mu.RLock()
	session := g.session
	g.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}

	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return session.SendRealtimeInput(genai.LiveRealtimeInput{
		Audio: &genai.Blob{
			MIMEType: "audio/pcm;rate=16000",
			Data:     chunk,
		},
	})
}

// SendAudioStreamEnd tells the model the current audio stream has ended.
func (g *Provider) SendAudioStreamEnd() error {
	g.mu.RLock()
	session := g.session
	g.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}

	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return session.SendRealtimeInput(genai.LiveRealtimeInput{
		AudioStreamEnd: true,
	})
}

// Receive blocks for the next server message and maps it to a
// [live.LiveMessage].
func (g *Provider) Receive(ctx context.Context) (*live.LiveMessage, error) {
	g.mu.RLock()
	session := g.session
	g.mu.RUnlock()
	if session == nil {
		return nil, fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}

	// genai.Session.Receive() blocks until a message arrives.
	// Context cancellation is handled by the caller closing the session/WebSocket.
	resp, err := session.Receive()
	if err != nil {
		return nil, fmt.Errorf("gemini live: receive: %w", err)
	}

	msg := &live.LiveMessage{}

	if resp.ServerContent != nil {
		if resp.ServerContent.ModelTurn != nil {
			for _, part := range resp.ServerContent.ModelTurn.Parts {
				if part.InlineData != nil && len(part.InlineData.Data) > 0 {
					msg.Audio = append(msg.Audio, part.InlineData.Data...)
				}
				if part.Text != "" {
					msg.Text += part.Text
				}
			}
		}
		msg.Done = resp.ServerContent.TurnComplete

		// Transcription fields.
		if resp.ServerContent.InputTranscription != nil {
			msg.InputTranscript = resp.ServerContent.InputTranscription.Text
			msg.InputTranscriptDone = resp.ServerContent.InputTranscription.Finished
			if msg.InputTranscript != "" {
				g.inputTranscriptOpen = !msg.InputTranscriptDone
			} else if msg.InputTranscriptDone {
				g.inputTranscriptOpen = false
			}
		}
		if resp.ServerContent.OutputTranscription != nil {
			msg.OutputTranscript = resp.ServerContent.OutputTranscription.Text
			msg.OutputTranscriptDone = resp.ServerContent.OutputTranscription.Finished
			if msg.OutputTranscript != "" {
				g.outputTranscriptOpen = !msg.OutputTranscriptDone
			} else if msg.OutputTranscriptDone {
				g.outputTranscriptOpen = false
			}
		}

		// Barge-in: user interrupted model.
		if resp.ServerContent.Interrupted {
			msg.Interrupted = true
		}

		// Synthesize missing Finished markers when the turn transitions so
		// server turn accounting and clients never glue consecutive turns.
		if g.inputTranscriptOpen && (resp.ServerContent.ModelTurn != nil || resp.ServerContent.OutputTranscription != nil || resp.ServerContent.TurnComplete || resp.ServerContent.Interrupted) {
			msg.InputTranscriptDone = true
			g.inputTranscriptOpen = false
		}
		if g.outputTranscriptOpen && (resp.ServerContent.TurnComplete || resp.ServerContent.Interrupted) {
			msg.OutputTranscriptDone = true
			g.outputTranscriptOpen = false
		}
	}

	if resp.ToolCall != nil {
		if g.inputTranscriptOpen {
			msg.InputTranscriptDone = true
			g.inputTranscriptOpen = false
		}
		for _, call := range resp.ToolCall.FunctionCalls {
			if call == nil {
				continue
			}
			msg.ToolCalls = append(msg.ToolCalls, live.ToolCall{
				ID:   call.ID,
				Name: call.Name,
				Args: call.Args,
			})
		}
	}

	if resp.ToolCallCancellation != nil {
		msg.ToolCallCancellationIDs = append(msg.ToolCallCancellationIDs, resp.ToolCallCancellation.IDs...)
	}

	// GoAway: server signals imminent session end.
	if resp.GoAway != nil {
		msg.GoAway = true
		g.log().Warn("Gemini Live GoAway received — session will end soon")
	}

	// live.Session resumption: store handle for reconnection.
	// The handle is kept in a DPAPI-protected container with a TTL so a stale
	// memory dump cannot replay old sessions indefinitely.
	if resp.SessionResumptionUpdate != nil && resp.SessionResumptionUpdate.NewHandle != "" {
		g.resume.SetLogger(g.Logger)
		g.resume.Set(resp.SessionResumptionUpdate.NewHandle)
		msg.SessionResumable = true
	}

	normalized := live.NormalizeMessageEvents(msg, "live.server_message")
	if resp.ServerContent != nil {
		if resp.ServerContent.InteractionStatus != "" && resp.ServerContent.InteractionStatus != genai.InteractionStatusUnspecified {
			if normalized.ProviderMetadata == nil {
				normalized.ProviderMetadata = map[string]any{}
			}
			normalized.ProviderMetadata["interaction_status"] = string(resp.ServerContent.InteractionStatus)
		}
		if resp.ServerContent.WaitingForInput {
			if normalized.ProviderMetadata == nil {
				normalized.ProviderMetadata = map[string]any{}
			}
			normalized.ProviderMetadata["waiting_for_input"] = true
		}
	}
	return normalized, nil
}

// UpdateInstructions refreshes the active session's system instructions and,
// when cfg.Tools is non-nil, its tool declarations in-place using Gemini Live's
// mid-session contextUpdate frame without reconnecting or injecting a fake user
// turn. Legacy models that predate contextUpdate fall back to SendText;
// translation sessions ignore instruction updates.
func (g *Provider) UpdateInstructions(_ context.Context, cfg live.LiveConfig) error {
	g.mu.RLock()
	session := g.session
	baseCfg := g.lastConfig
	g.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}

	if strings.TrimSpace(cfg.Model) != "" {
		cfg.Model = g.servedModel(cfg.Model)
	}
	merged, payload, caps, err := buildGeminiLiveContextUpdate(baseCfg, cfg)
	if err != nil {
		return err
	}
	if caps.isTranslate {
		return nil
	}
	if !caps.supportsContextUpdate {
		text := live.RenderHostInstructionUpdate(merged)
		if text == "" {
			resolved := live.ResolveLiveOptions("google", "realtime.google.gemini-native-audio", merged, nil, nil)
			if updatedPrompt := strings.TrimSpace(live.AppendContextPrompt(buildInstructionText(merged), resolved.ContextPrompt)); updatedPrompt != "" {
				text = "Host instruction update:\n" + updatedPrompt
			}
		}
		if text == "" {
			return nil
		}
		if err := g.SendText(text); err != nil {
			return err
		}
		g.mu.Lock()
		mergedCopy := merged
		g.lastConfig = &mergedCopy
		g.mu.Unlock()
		return nil
	}

	g.writeMu.Lock()
	err = session.SendContextUpdate(payload)
	g.writeMu.Unlock()
	if err != nil {
		return fmt.Errorf("gemini live: context update: %w", err)
	}

	g.mu.Lock()
	mergedCopy := merged
	g.lastConfig = &mergedCopy
	g.mu.Unlock()
	return nil
}

// SendVideo streams a visual frame (for example JPEG or PNG camera/screen
// capture) over the active Gemini Live session. Empty mimeType defaults to
// "image/jpeg".
func (g *Provider) SendVideo(mimeType string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("gemini live: video frame data is empty")
	}
	g.mu.RLock()
	session := g.session
	g.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "image/jpeg"
	}

	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return session.SendRealtimeInput(genai.LiveRealtimeInput{
		Video: &genai.Blob{
			MIMEType: mimeType,
			Data:     data,
		},
	})
}

// SendText sends a text turn to the session.
func (g *Provider) SendText(text string) error {
	g.mu.RLock()
	session := g.session
	g.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}

	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return session.SendRealtimeInput(genai.LiveRealtimeInput{
		Text: text,
	})
}

// SendToolResponse returns a tool result to the model.
func (g *Provider) SendToolResponse(response live.ToolResponse) error {
	g.mu.RLock()
	session := g.session
	g.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("gemini live: %w", live.ErrNotConnected)
	}

	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return session.SendToolResponse(genai.LiveToolResponseInput{
		FunctionResponses: []*genai.FunctionResponse{
			{
				ID:           response.ID,
				Name:         response.Name,
				Response:     response.Response,
				Scheduling:   mapToolResponseScheduling(response.Scheduling),
				WillContinue: response.WillContinue,
			},
		},
	})
}

// Reconnect re-establishes the session using the stored resumption handle.
// If the handle has expired (TTL) or been cleared, a fresh session is opened.
func (g *Provider) Reconnect(ctx context.Context) error {
	g.mu.RLock()
	lastCfg := g.lastConfig
	g.mu.RUnlock()
	g.resume.SetLogger(g.Logger)
	resumeHandleValue := g.resume.Get()

	if lastCfg == nil {
		return fmt.Errorf("gemini live: no stored config for reconnect")
	}
	if err := validateGeminiLiveConfig(*lastCfg); err != nil {
		return err
	}

	// Close existing session. Log, but do not abort the reconnect — the old
	// session may already be half-dead on the wire, and aborting here would
	// leave the caller without a working session at all.
	if err := g.Close(); err != nil {
		g.log().Warn("gemini live: close prior session during reconnect", "err", err)
	}

	// Re-create client.
	client, err := g.newClient(ctx, *lastCfg)
	if err != nil {
		return fmt.Errorf("gemini live: reconnect create client: %w", err)
	}

	model := resolvedGeminiLiveModel(*lastCfg)

	connectCfg := buildGeminiLiveConnectConfigForModel(*lastCfg, model)
	connectCfg.SessionResumption = buildGeminiLiveSessionResumptionConfig(resumeHandleValue)

	session, err := openLive(ctx, client, model, connectCfg)
	if err != nil {
		return fmt.Errorf("gemini live: reconnect to %s: %w", model, err)
	}

	g.mu.Lock()
	g.client = client
	g.session = session
	g.mu.Unlock()

	g.log().Info("Gemini Live reconnected", "model", model, "had_resume_handle", resumeHandleValue != "")
	return nil
}

// Close ends the session and clears the stored resumption handle.
func (g *Provider) Close() error {
	g.mu.Lock()
	session := g.session
	g.session = nil
	g.client = nil
	g.mu.Unlock()

	// Wipe the resumption handle on close. Any caller that intends to
	// reconnect must have already captured it via Reconnect() before calling
	// Close(); keeping it around after a completed session only widens the
	// window for misuse if memory is later inspected.
	if g.resume != nil {
		g.resume.Clear()
	}

	if session != nil {
		if err := session.Close(); err != nil {
			return fmt.Errorf("gemini live: close session: %w", err)
		}
	}
	return nil
}

// Name returns the provider name "gemini-live".
func (g *Provider) Name() string { return "gemini-live" }

// SessionCapabilities reports the Gemini Live descriptor capabilities.
func (g *Provider) SessionCapabilities() live.SessionCapabilities {
	return live.SessionCapabilitiesForProvider("google")
}
