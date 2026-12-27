//go:build linux

package wakewordtraining

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/wakeword/training"
)

// MaxCalibrationAudioBytes caps one calibration clip (16 kHz mono WAV).
const MaxCalibrationAudioBytes = 5 << 20

const calibrateTimeout = 10 * time.Second

// Transcriber is the batch recognition calibration uses. It must not retain
// audio (Deepgram: the training opt-out on every request).
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, opts stt.TranscribeOpts) (*stt.Result, error)
}

// ProfileOptions configures the personal profile endpoints.
type ProfileOptions struct {
	Profiles *ProfileStore
	// Transcriber turns calibration clips into variants. Nil answers a clip
	// with 503 calibration_unavailable; JSON calibration still works.
	Transcriber Transcriber
	// Archive, when set and accepting uploads, also keeps a calibration clip
	// as a labelled training activation. Archival failure never fails the
	// calibration.
	Archive *Handler
}

// ProfileHandler serves /v1/wakeword/profiles.
type ProfileHandler struct {
	opts ProfileOptions
}

// NewProfileHandler returns the handler; it needs a store.
func NewProfileHandler(opts ProfileOptions) (*ProfileHandler, error) {
	if opts.Profiles == nil {
		return nil, errors.New("wakewordtraining: profile handler needs a store")
	}
	return &ProfileHandler{opts: opts}, nil
}

// Mount wires the handler onto mux.
//
//	GET    /v1/wakeword/profiles               — caller's profiles
//	POST   /v1/wakeword/profiles/calibrate     — clip or JSON calibration
//	DELETE /v1/wakeword/profiles/{phrase_id}   — remove one profile
func (h *ProfileHandler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("/v1/wakeword/profiles", h.collection)
	mux.HandleFunc("/v1/wakeword/profiles/", h.item)
}

// phraseIDPattern bounds phrase ids to a file-name-safe slug.
var phraseIDPattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// validStyles are the enrollment speaking styles.
var validStyles = map[string]bool{"": true, "normal": true, "quiet": true, "loud": true, "far": true, "fast": true}

func (h *ProfileHandler) collection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET is accepted at this endpoint")
		return
	}
	id, ok := callerIdentity(w, r)
	if !ok {
		return
	}
	profiles, err := h.opts.Profiles.List(id.OrgID, id.UserID)
	if err != nil {
		slog.ErrorContext(r.Context(), "wakeword: list personal profiles", "err", err)
		httpx.WriteError(w, http.StatusInternalServerError, "profile_read_failed", "personal wake profiles could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
}

func (h *ProfileHandler) item(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/wakeword/profiles/")
	switch {
	case rest == "calibrate" && r.Method == http.MethodPost:
		h.calibrate(w, r)
	case rest != "" && rest != "calibrate" && !strings.Contains(rest, "/") && r.Method == http.MethodDelete:
		h.delete(w, r, rest)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed", "unsupported method or sub-resource")
	}
}

func callerIdentity(w http.ResponseWriter, r *http.Request) (middleware.Identity, bool) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "identity not available on context")
		return id, false
	}
	return id, true
}

// calibrateRequest is the metadata of a calibration, as the JSON body or the
// multipart "metadata" field.
type calibrateRequest struct {
	PhraseID      string   `json:"phrase_id"`
	Phrase        string   `json:"phrase"`
	Custom        bool     `json:"custom"`
	Style         string   `json:"style"`
	Locale        string   `json:"locale"`
	Enabled       *bool    `json:"enabled"`
	HeardVariants []string `json:"heard_variants"`
	ConsentGlobal bool     `json:"consent_global"`
}

func (h *ProfileHandler) calibrate(w http.ResponseWriter, r *http.Request) {
	id, ok := callerIdentity(w, r)
	if !ok {
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var (
		req      calibrateRequest
		audio    []byte
		metaJSON string
	)
	switch mediaType {
	case "multipart/form-data":
		r.Body = http.MaxBytesReader(w, r.Body, MaxCalibrationAudioBytes+(64<<10))
		if err := r.ParseMultipartForm(64 << 10); err != nil { // #nosec G120 -- body capped by MaxBytesReader above.
			httpx.WriteError(w, http.StatusBadRequest, "invalid_multipart", "failed to parse multipart body")
			return
		}
		metaJSON = strings.TrimSpace(r.FormValue("metadata"))
		if metaJSON == "" {
			httpx.WriteError(w, http.StatusBadRequest, "missing_metadata", "multipart body must include a 'metadata' JSON form field")
			return
		}
		if err := json.Unmarshal([]byte(metaJSON), &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_metadata", "metadata field must be valid JSON")
			return
		}
		if file, header, err := r.FormFile("audio"); err == nil {
			defer func() { _ = file.Close() }()
			if header.Size > MaxCalibrationAudioBytes {
				httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "audio exceeds 5 MiB")
				return
			}
			audio, err = io.ReadAll(io.LimitReader(file, MaxCalibrationAudioBytes+1))
			if err != nil || len(audio) > MaxCalibrationAudioBytes {
				httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "audio exceeds 5 MiB")
				return
			}
			if err := training.ValidateWAV(audio); err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "invalid_audio", err.Error())
				return
			}
		}
	case "application/json":
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_json", "body must be valid JSON")
			return
		}
	default:
		httpx.WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"send multipart/form-data with audio and metadata, or application/json")
		return
	}

	req.PhraseID = strings.ToLower(strings.TrimSpace(req.PhraseID))
	req.Phrase = strings.TrimSpace(req.Phrase)
	req.Style = strings.ToLower(strings.TrimSpace(req.Style))
	if !phraseIDPattern.MatchString(req.PhraseID) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_phrase_id", "phrase_id must match ^[a-z0-9_-]{1,64}$")
		return
	}
	if utf8.RuneCountInString(req.Phrase) > maxPersonalPhraseLen {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_phrase", fmt.Sprintf("phrase must be at most %d characters", maxPersonalPhraseLen))
		return
	}
	if req.Custom && validVariant(NormalizeWakeVariant(req.Phrase)) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_phrase",
			"a custom phrase needs one to three words with at least four letters and no digits")
		return
	}
	if !validStyles[req.Style] {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_style", "style must be normal, quiet, loud, far, fast or empty")
		return
	}
	if len(req.HeardVariants) > MaxPersonalVariants {
		httpx.WriteError(w, http.StatusBadRequest, "too_many_variants", fmt.Sprintf("at most %d heard_variants", MaxPersonalVariants))
		return
	}
	var given []string
	for _, v := range req.HeardVariants {
		n := validVariant(NormalizeWakeVariant(v))
		if n == "" || len(v) > 4*MaxPersonalVariantLen {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_variant",
				"each heard variant needs one to three words, at least four letters, at most 48 characters and no digits")
			return
		}
		given = append(given, n)
	}

	transcript, added := "", ""
	if len(audio) > 0 {
		if h.opts.Transcriber == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "calibration_unavailable",
				"no retention-free recognition is configured for voice calibration")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), calibrateTimeout)
		res, err := h.opts.Transcriber.Transcribe(ctx, stt.EnsureTranscriptionWAV(audio), stt.TranscribeOpts{Language: calibrationLanguage(req.Locale)})
		cancel()
		if err != nil || res == nil {
			slog.Warn("wakeword: calibration transcription failed", "err", err)
			httpx.WriteError(w, http.StatusBadGateway, "transcription_failed", "the calibration clip could not be transcribed")
			return
		}
		transcript = strings.TrimSpace(res.Text)
		added = observedVariant(transcript)
	}

	profile, err := h.opts.Profiles.Update(id.OrgID, id.UserID, req.PhraseID, func(p *PersonalWakeProfile) error {
		if req.Phrase != "" {
			p.Phrase = req.Phrase
		}
		if p.Phrase == "" {
			p.Phrase = strings.ReplaceAll(req.PhraseID, "_", " ")
		}
		p.Custom = req.Custom
		if req.Enabled != nil {
			p.Enabled = *req.Enabled
		} else if p.SampleCount == 0 && len(p.HeardVariants) == 0 {
			p.Enabled = true
		}
		if loc := strings.TrimSpace(req.Locale); loc != "" && len(loc) <= 16 {
			p.Locale = loc
		}
		// The global contribution is its own decision, default off, and may
		// be withdrawn by any later call.
		p.ConsentGlobal = req.ConsentGlobal
		p.HeardVariants = mergeVariants(p.HeardVariants, append(given, added)...)
		if len(audio) > 0 {
			p.SampleCount++
			p.Styles = mergeStyle(p.Styles, req.Style)
		}
		return nil
	})
	if errors.Is(err, ErrTooManyProfiles) {
		httpx.WriteError(w, http.StatusConflict, "too_many_profiles", fmt.Sprintf("at most %d personal wake profiles", maxPersonalProfiles))
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "wakeword: save personal profile", "err", err)
		httpx.WriteError(w, http.StatusInternalServerError, "profile_write_failed", "personal wake profile could not be saved")
		return
	}

	if len(audio) > 0 && req.ConsentGlobal {
		h.archive(r, id, req, audio)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile":             profile,
		"observed_transcript": transcript,
		"added_variant":       added,
	})
}

// archive keeps the clip as a labelled training activation when the
// operator accepts uploads and the owner allowed the global contribution.
func (h *ProfileHandler) archive(r *http.Request, id middleware.Identity, req calibrateRequest, audio []byte) {
	a := h.opts.Archive
	if a == nil || !a.acceptUploads || a.store == nil {
		return
	}
	now := a.now()
	activationID := fmt.Sprintf("enroll-%d", now.UnixNano())
	if len(activationID) > maxWakewordIDLen {
		activationID = activationID[:maxWakewordIDLen]
	}
	meta := uploadMetadata{
		ID: activationID, PhraseID: req.PhraseID, Phrase: req.Phrase, Backend: "enrollment",
		CapturedAt: now, SampleRate: 16000, Label: "correct",
		Source: SourceEnrollment, Style: req.Style, ConsentGlobal: true,
	}
	if err := a.saveClip(r, id, meta, bytes.NewReader(audio)); err != nil {
		slog.Warn("wakeword: calibration clip not archived", "err", err)
	}
}

func (h *ProfileHandler) delete(w http.ResponseWriter, r *http.Request, phraseID string) {
	id, ok := callerIdentity(w, r)
	if !ok {
		return
	}
	phraseID = strings.ToLower(strings.TrimSpace(phraseID))
	if !phraseIDPattern.MatchString(phraseID) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_phrase_id", "phrase_id must match ^[a-z0-9_-]{1,64}$")
		return
	}
	if err := h.opts.Profiles.Delete(id.OrgID, id.UserID, phraseID); err != nil {
		if errors.Is(err, ErrProfileNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "no personal wake profile for this phrase")
			return
		}
		slog.ErrorContext(r.Context(), "wakeword: delete personal profile", "err", err)
		httpx.WriteError(w, http.StatusInternalServerError, "profile_write_failed", "personal wake profile could not be deleted")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func calibrationLanguage(locale string) string {
	lang := strings.ToLower(strings.TrimSpace(locale))
	if i := strings.IndexAny(lang, "-_"); i > 0 {
		lang = lang[:i]
	}
	if lang == "" || len(lang) > 3 {
		return "multi"
	}
	return lang
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
