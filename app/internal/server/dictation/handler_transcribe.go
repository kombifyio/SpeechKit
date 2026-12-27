//go:build linux

package dictation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	internalcustomize "github.com/kombifyio/SpeechKit/app/internal/customize"
	"github.com/kombifyio/SpeechKit/app/internal/server/audio"
	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/storageauth"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
)

// transcribeAndReply buffers the reader, decodes, and hands off.
func (h *Handler) transcribeAndReply(w http.ResponseWriter, r *http.Request, reader io.Reader, contentType string, opts stt.TranscribeOpts) {
	lr := io.LimitReader(reader, h.maxBytes+1)
	raw, err := io.ReadAll(lr)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "read_failed",
			"failed to read audio: "+err.Error())
		return
	}
	if int64(len(raw)) > h.maxBytes {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
			fmt.Sprintf("audio exceeds maximum %d bytes", h.maxBytes))
		return
	}
	h.transcribeBytes(w, r, raw, contentType, opts)
}

func (h *Handler) transcribeBytes(w http.ResponseWriter, r *http.Request, raw []byte, contentType string, opts stt.TranscribeOpts) {
	resp, failure := h.transcribe(r, raw, contentType, opts)
	if failure != nil {
		httpx.WriteError(w, failure.status, failure.code, failure.message)
		return
	}
	if resp.persistenceDegraded {
		w.Header().Set("X-SpeechKit-Persistence", "degraded")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func dbContextTranscribeFailure(err error) *transcribeFailure {
	if errors.Is(err, store.ErrMissingDBContext) {
		return &transcribeFailure{
			status:  http.StatusServiceUnavailable,
			code:    "db_context_required",
			message: "verified database context token is required for this request",
		}
	}
	return &transcribeFailure{
		status:  http.StatusForbidden,
		code:    "db_context_rejected",
		message: "database context token was rejected or does not match the authenticated caller",
	}
}

// transcribeFailure is a mapped transcription error: HTTP status plus the
// stable error-envelope code and message.
type transcribeFailure struct {
	status  int
	code    string
	message string
}

// transcribe decodes raw audio, routes it through the STT kernel, applies
// customization and persists the transcript. It is shared by the native
// dictation route and the OpenAI-compatible /v1/audio/transcriptions route so
// both run the identical kernel path; only the wire shapes differ.
func (h *Handler) transcribe(r *http.Request, raw []byte, contentType string, opts stt.TranscribeOpts) (*transcribeResponse, *transcribeFailure) {
	inDoubt := middleware.IdentityFromContext(r.Context()).VoiceInDoubt
	limits := h.decodeLimits
	if ceiling := int(wssession.SoftQuotaGrace / time.Second); inDoubt && (limits.MaxDecodedAudioSeconds <= 0 || limits.MaxDecodedAudioSeconds > ceiling) {
		limits.MaxDecodedAudioSeconds = ceiling
	}
	decoded, err := audio.DecodeWithLimits(r.Context(), raw, contentType, limits)
	if err != nil {
		if errors.Is(err, audio.ErrUnsupportedFormat) {
			return nil, &transcribeFailure{http.StatusUnsupportedMediaType, "unsupported_audio_format", err.Error()}
		}
		if errors.Is(err, audio.ErrDecodedAudioTooLarge) {
			return nil, &transcribeFailure{http.StatusRequestEntityTooLarge, "payload_too_large", err.Error()}
		}
		return nil, &transcribeFailure{http.StatusBadRequest, "invalid_audio", "failed to decode audio: " + err.Error()}
	}
	if len(decoded.PCM) == 0 {
		return nil, &transcribeFailure{http.StatusBadRequest, "empty_audio", "decoded audio contains no samples"}
	}

	started := time.Now()
	durationSecs := float64(decoded.DurationMs) / 1000.0
	ctx := storageauth.ContextWithRequestOwner(r.Context(), r)
	owner, _ := store.RecordOwnerFromContext(ctx)
	scope := speechstorage.ScopeFromContext(ctx)
	scope.UserID, scope.TenantID = owner.UserID, owner.OrgID
	ctx = speechstorage.WithScope(ctx, scope)
	ctx = internalcustomize.WithVocabularyRef(ctx, middleware.VoicePrefsFromContext(r.Context()).Vocabulary)
	var replacements []speechcustomize.Replacement
	if !inDoubt {
		opts.VocabularyHints.Keyterms = mergeKeyterms(middleware.VoiceAgentBindingFromContext(r.Context()).KnowledgeKeyterms, opts.VocabularyHints.Keyterms)
		var custErr error
		opts, replacements, custErr = h.applyCustomizationHints(ctx, opts)
		if store.IsDBContextError(custErr) {
			slog.ErrorContext(ctx, "dictation: customization resolution rejected by database context", "err", custErr)
			return nil, dbContextTranscribeFailure(custErr)
		}
	}
	result, err := h.router.Route(ctx, decoded.PCM, durationSecs, opts)
	latency := time.Since(started)

	if err != nil {
		// Router errors map to 503 (provider unavailable) in v1 since we
		// don't yet distinguish transient vs permanent. Revisit in v1.1.
		slog.Warn("dictation: router error", // #nosec G706 -- slog writes structured fields; request-derived values are attributes, not message format.
			"err", err,
			"duration_ms", decoded.DurationMs,
			"format", decoded.SourceFormat,
		)
		return nil, &transcribeFailure{http.StatusServiceUnavailable, "provider_unavailable", "no STT provider could satisfy the request: " + err.Error()}
	}
	if inDoubt && result != nil {
		slog.Info("voice.platform_usage", "workload", "dictation", "audio_ms", decoded.DurationMs, "provider", result.Provider)
	}
	if result == nil {
		slog.ErrorContext(ctx, "dictation: router returned no result")
		return nil, &transcribeFailure{http.StatusInternalServerError, "empty_result", "STT router returned nil result"}
	}
	if strings.TrimSpace(result.Text) == "" {
		return nil, &transcribeFailure{http.StatusUnprocessableEntity, "empty_transcript", "STT returned an empty transcript; the audio may contain no speech"}
	}
	var customizationActions []speechkit.CustomizationAction
	if len(replacements) > 0 {
		applied, err := internalcustomize.Apply(result.Text, replacements, speechcustomize.StagePostSTT)
		if err != nil {
			slog.Debug("dictation: customization replacements skipped", "err", err)
		} else {
			result.Text = applied.Text
			customizationActions = internalcustomize.PublicActions(applied.Actions)
			h.recordCustomizationUsage(ctx, replacements, applied.Matches, firstNonEmpty(result.Language, opts.Language))
		}
	}

	resp := &transcribeResponse{
		Text:       result.Text,
		Language:   firstNonEmpty(result.Language, opts.Language),
		DurationMs: decoded.DurationMs,
		LatencyMs:  latency.Milliseconds(),
		Provider:   result.Provider,
		Model:      result.Model,
		Confidence: result.Confidence,
		SourceInfo: &sourceMeta{
			Format:     decoded.SourceFormat,
			SampleRate: decoded.SourceRate,
			Channels:   decoded.SourceCh,
			DurationMs: decoded.DurationMs,
		},
		Speakers:             result.Speakers,
		CustomizationActions: customizationActions,
	}
	if h.store != nil && !inDoubt {
		// History uses the established request scope plus verified ownership.
		// The recognition-only user scope must not relocate existing history.
		persistCtx := storageauth.ContextWithRequestOwner(r.Context(), r)
		audioAsset := audioAssetInput(raw, contentType, decoded.SourceFormat, decoded.DurationMs)
		var err error
		switch saver := h.store.(type) {
		case store.TranscriptionSpeakerStore:
			err = saver.SaveTranscriptionWithAudioAndSpeakers(persistCtx, result.Text, resp.Language, result.Provider, result.Model, decoded.DurationMs, latency.Milliseconds(), audioAsset, result.Speakers)
		case store.TranscriptionAudioStore:
			err = saver.SaveTranscriptionWithAudio(persistCtx, result.Text, resp.Language, result.Provider, result.Model, decoded.DurationMs, latency.Milliseconds(), audioAsset)
		default:
			err = h.store.SaveTranscription(persistCtx, result.Text, resp.Language, result.Provider, result.Model, decoded.DurationMs, latency.Milliseconds(), raw)
		}
		if err != nil {
			if store.IsDBContextError(err) {
				// SpeechKit Golden Rule (D-2026-12-09-02): never discard a
				// transcript after STT has already succeeded. Surface the
				// rejection in structured logs and response headers while
				// returning the transcript.
				slog.ErrorContext(ctx, "dictation: persist transcript rejected by database context",
					"db_context_error", true, "persistence_degraded", true, "err", err)
			} else {
				slog.ErrorContext(ctx, "dictation: persist transcript failed", "persistence_degraded", true, "err", err)
			}
			resp.persistenceDegraded = true
		}
	}
	return resp, nil
}

func (h *Handler) applyCustomizationHints(ctx context.Context, opts stt.TranscribeOpts) (stt.TranscribeOpts, []speechcustomize.Replacement, error) {
	service := internalcustomize.NewService(internalcustomize.ServiceOptions{
		Store:             h.store,
		ScopeOrder:        speechcustomize.DefaultServerScopeOrder(),
		ActiveTemplateIDs: h.activeTemplates,
	})
	resolved, err := service.Resolve(ctx, speechcustomize.Context{
		Mode:              speechcustomize.ModeDictation,
		Language:          opts.Language,
		Stage:             speechcustomize.StagePostSTT,
		ActiveTemplateIDs: h.activeTemplates,
	})
	if err != nil {
		if store.IsDBContextError(err) {
			slog.Warn("dictation: resolve customization rejected by database context", "db_context_error", true, "err", err)
			return opts, nil, err
		}
		slog.Debug("dictation: resolve customization failed", "err", err)
		resolved = internalcustomize.ResolvedSet{}
	}
	return h.mergeCustomizationIntoOpts(opts, resolved.Words), resolved.Replacements, nil
}

// snapshotDictationCustomization resolves the caller's dictation words and
// replacements across all languages at HTTP session-mint time while the
// verified database context token is valid. Streaming WebSockets filter this
// snapshot in memory instead of hitting Postgres without a verified context token.
func (h *Handler) snapshotDictationCustomization(ctx context.Context) (*wssession.CustomizationSnapshot, error) {
	service := internalcustomize.NewService(internalcustomize.ServiceOptions{
		Store:             h.store,
		ScopeOrder:        speechcustomize.DefaultServerScopeOrder(),
		ActiveTemplateIDs: h.activeTemplates,
	})
	resolved, err := service.Resolve(ctx, speechcustomize.Context{
		Mode:              speechcustomize.ModeDictation,
		Language:          "",
		Stage:             speechcustomize.StagePostSTT,
		ActiveTemplateIDs: h.activeTemplates,
	})
	if err != nil {
		if store.IsDBContextError(err) {
			slog.Warn("dictation stream: mint customization snapshot rejected by database context", "db_context_error", true, "err", err)
			return nil, err
		}
		slog.Warn("dictation stream: mint customization snapshot failed", "err", err)
		return &wssession.CustomizationSnapshot{}, nil
	}
	return &wssession.CustomizationSnapshot{
		Words:        append([]speechcustomize.Word(nil), resolved.Words...),
		Replacements: append([]speechcustomize.Replacement(nil), resolved.Replacements...),
	}, nil
}

func (h *Handler) applyCustomizationFromSnapshot(snapshot *wssession.CustomizationSnapshot, opts stt.TranscribeOpts) (stt.TranscribeOpts, []speechcustomize.Replacement) {
	reqLang := speechcustomize.NormalizeLanguage(opts.Language)
	var words []speechcustomize.Word
	var replacements []speechcustomize.Replacement
	if snapshot != nil {
		for _, w := range snapshot.Words {
			wLang := speechcustomize.NormalizeLanguage(w.Language)
			if reqLang == "" || wLang == "" || wLang == reqLang {
				words = append(words, w)
			}
		}
		for _, r := range snapshot.Replacements {
			rLang := speechcustomize.NormalizeLanguage(r.Language)
			if reqLang == "" || rLang == "" || rLang == reqLang {
				replacements = append(replacements, r)
			}
		}
	}
	return h.mergeCustomizationIntoOpts(opts, words), replacements
}

func (h *Handler) mergeCustomizationIntoOpts(opts stt.TranscribeOpts, words []speechcustomize.Word) stt.TranscribeOpts {
	callerHints := opts.VocabularyHints
	opts = opts.WithVocabulary(words)
	opts.VocabularyHints.Prompt = firstNonEmpty(callerHints.Prompt, opts.VocabularyHints.Prompt)
	opts.VocabularyHints.Keyterms = mergeKeyterms(callerHints.Keyterms, opts.VocabularyHints.Keyterms)
	opts.VocabularyHints.Prompt = firstNonEmpty(opts.VocabularyHints.Prompt, h.vocabularyHints.Prompt)
	opts.VocabularyHints.Keyterms = mergeKeyterms(opts.VocabularyHints.Keyterms, h.vocabularyHints.Keyterms)
	opts.Options = h.recognitionOptions.Clone().Merge(opts.Options)
	merged := make(map[string]provideropts.Values, len(h.providerOptionsByProvider))
	for name, values := range h.providerOptionsByProvider {
		merged[name] = values.Clone()
	}
	for name, values := range opts.ProviderOptionsByProvider {
		merged[name] = merged[name].Merge(values)
	}
	opts.ProviderOptionsByProvider = merged
	return opts
}

func (h *Handler) recordCustomizationUsage(ctx context.Context, replacements []speechcustomize.Replacement, matches []internalcustomize.MatchRecord, language string) {
	wordStore, _ := h.store.(store.WordStore)
	dictionaryStore, _ := h.store.(store.UserDictionaryStore)
	replacementStore, _ := h.store.(store.ReplacementStore)
	if wordStore == nil && dictionaryStore == nil && replacementStore == nil {
		return
	}
	replacementsByID := map[string]speechcustomize.Replacement{}
	for _, replacement := range replacements {
		replacementsByID[replacement.ID] = replacement
	}
	for _, match := range matches {
		usageCtx := ctx
		replacement := replacementsByID[match.ReplacementID]
		if replacement.Scope != nil {
			if scoped, ok := internalcustomize.StorageScopeForRef(speechstorage.ScopeFromContext(ctx), *replacement.Scope); ok {
				usageCtx = speechstorage.WithScope(ctx, scoped)
			}
		}
		if replacementStore != nil && match.ReplacementID != "" {
			if err := replacementStore.RecordReplacementUsage(usageCtx, match.ReplacementID); err != nil {
				if store.IsDBContextError(err) {
					slog.Warn("dictation: record replacement usage rejected by database context", "db_context_error", true, "err", err)
				} else {
					slog.Debug("dictation: record replacement usage failed", "err", err)
				}
			}
		}
		term := match.Term
		if strings.TrimSpace(replacement.Output.Text) != "" {
			term = replacement.Output.Text
		}
		if wordStore != nil {
			if err := wordStore.RecordWordUsage(usageCtx, term, language); err != nil {
				if store.IsDBContextError(err) {
					slog.Warn("dictation: record word usage rejected by database context", "db_context_error", true, "err", err)
				} else {
					slog.Debug("dictation: record word usage failed", "err", err)
				}
			}
		}
		if dictionaryStore != nil {
			if err := dictionaryStore.RecordUserDictionaryUsage(ctx, term, language); err != nil {
				if store.IsDBContextError(err) {
					slog.Warn("dictation: record dictionary usage rejected by database context", "db_context_error", true, "err", err)
				} else {
					slog.Debug("dictation: record dictionary usage failed", "err", err)
				}
			}
		}
	}
}

func mergeKeyterms(existing, next []string) []string {
	if len(next) == 0 {
		return existing
	}
	merged := append([]string(nil), existing...)
	seen := map[string]struct{}{}
	for _, value := range merged {
		seen[strings.ToLower(strings.TrimSpace(value))] = struct{}{}
	}
	for _, value := range next {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		merged = append(merged, trimmed)
	}
	return merged
}
