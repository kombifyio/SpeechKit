//go:build linux

package core

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	vsserver "github.com/kombifyio/SpeechKit/app/internal/server/voiceagent"
	"github.com/kombifyio/SpeechKit/app/internal/server/wakewordtraining"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	dgstt "github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/deepgram"
)

// wireWakewordTraining mounts the v0.37.5 REST endpoints that receive
// wake-word activation training-data uploads from device clients.
//
// Privacy gate: the mount only activates when
// `[server.training_data].accept_uploads = true`. When the toggle is
// false (the default) the handler still hangs the routes but every
// request returns 503 so the device-side uploader can detect and back
// off. This matches the privacy contract described in
// docs/wakeword-training-data.md.
//
// Storage gate: the backing store must satisfy
// store.WakewordActivationStore (both SQLite and Postgres do, see
// app/internal/store/wakeword_activations.go). If the assertion fails the
// component is marked unavailable on /readyz so the operator gets a
// clear signal — usually "store not configured".
func wireWakewordTraining(cfg *config.Config, app *App) {
	archive := wireWakewordActivations(cfg, app)
	wireWakewordProfiles(cfg, app, archive)
}

// wireWakewordProfiles mounts /v1/wakeword/profiles: each owner's personal
// wake calibration. It is independent of accept_uploads, which only governs
// keeping raw training audio; calibration keeps learned spellings, and a
// calibration clip is archived only when uploads are accepted and the owner
// gave the separate global consent.
func wireWakewordProfiles(cfg *config.Config, app *App, archive *wakewordtraining.Handler) {
	const componentID = "api.wakeword_profiles"
	dir := resolveWakeProfileDir(cfg)
	profiles, err := wakewordtraining.NewProfileStore(dir)
	if err == nil {
		var h *wakewordtraining.ProfileHandler
		h, err = wakewordtraining.NewProfileHandler(wakewordtraining.ProfileOptions{
			Profiles:    profiles,
			Transcriber: buildWakeCalibrationTranscriber(cfg, app),
			Archive:     archive,
		})
		if err == nil {
			h.Mount(app.Mux)
		}
	}
	if err != nil {
		app.Health.SetReadyWithOptions(componentID, StatusUnavailable,
			fmt.Sprintf("init failed: %v", err),
			ComponentOptions{Blocking: false, Kind: "feature"})
		return
	}
	app.WakeProfiles = profiles
	app.Health.SetReadyWithOptions(componentID, StatusOK, "listening",
		ComponentOptions{Blocking: false, Kind: "feature"})
	slog.Info("wakeword personal profiles mounted", "path", "/v1/wakeword/profiles", "dir", dir)
}

// buildWakeCalibrationTranscriber is the recognition that turns calibration
// clips into spellings: the wake verifier's Deepgram model (training opt-out
// on every request), or under the full-local data profile the server's own
// router, whose providers are all local. Otherwise there is none and a clip
// is refused, because no other route promises that the audio is not kept.
func buildWakeCalibrationTranscriber(cfg *config.Config, app *App) wakewordtraining.Transcriber {
	if key := resolveRealtimeAPIKey(cfg, ProviderDeepgram); key != "" && !netsec.FullLocal() {
		return dgstt.New(dgstt.Options{APIKey: key, Model: "nova-3"})
	}
	if netsec.FullLocal() && app.STTRouter != nil {
		return routerCalibrationTranscriber{router: app.STTRouter}
	}
	return nil
}

// routerCalibrationTranscriber runs a calibration clip (16 kHz mono WAV)
// through the server's STT router.
type routerCalibrationTranscriber struct{ router *stt.Router }

func (t routerCalibrationTranscriber) Transcribe(ctx context.Context, audio []byte, opts stt.TranscribeOpts) (*stt.Result, error) {
	seconds := float64(max(0, len(audio)-44)) / (16000 * 2)
	return t.router.Route(ctx, audio, seconds, opts)
}

// personalWakeLookup hands the voice agent's wake check the owner's own
// calibration; nil without a profile store.
func personalWakeLookup(app *App) vsserver.PersonalWakeLookup {
	if app == nil || app.WakeProfiles == nil {
		return nil
	}
	return app.WakeProfiles.Lookup
}

// resolveWakeProfileDir sits beside the activation audio:
// <model_dir>/wakeword-profiles.
func resolveWakeProfileDir(cfg *config.Config) string {
	base := strings.TrimSpace(cfg.Server.ModelDir)
	if base == "" {
		base = "/var/lib/speechkit"
	}
	return filepath.Join(base, "wakeword-profiles")
}

// wireWakewordActivations mounts /v1/wakeword/activations and returns the
// accepting handler, or nil when uploads are off or unavailable.
func wireWakewordActivations(cfg *config.Config, app *App) *wakewordtraining.Handler {
	const componentID = "api.wakeword_training"

	if !cfg.Server.TrainingData.AcceptUploads {
		// Disabled-by-default branch. Still construct the handler so
		// the 503 path stays uniform (callers can probe the endpoint
		// and get a structured "training_data_disabled" payload).
		h, err := wakewordtraining.New(wakewordtraining.Options{
			AcceptUploads: false,
		})
		if err != nil {
			app.Health.SetReadyWithOptions(componentID, StatusUnavailable,
				fmt.Sprintf("init failed: %v", err),
				ComponentOptions{Blocking: false, Kind: "feature"})
			return nil
		}
		h.Mount(app.Mux)
		app.Health.SetReadyWithOptions(componentID, StatusDisabled,
			"training-data uploads disabled (accept_uploads=false)",
			ComponentOptions{Blocking: false, Kind: "feature"})
		slog.Info("wakeword training endpoint mounted (disabled mode)",
			"path", "/v1/wakeword/activations",
			"accept_uploads", false)
		return nil
	}

	st, ok := app.Store.(store.WakewordActivationStore)
	if !ok {
		app.Health.SetReadyWithOptions(componentID, StatusUnavailable,
			"store does not support wake-word activations",
			ComponentOptions{Blocking: false, Kind: "feature"})
		return nil
	}

	audioDir := resolveAudioDir(cfg)
	quota := cfg.Server.TrainingData.PerUserQuotaBytes
	if quota == 0 {
		// Default per-user quota: 1 GiB. Generous enough for thousands
		// of 16 kHz mono S16LE clips (~32 KB / sec → ~9 hours stored).
		quota = 1 << 30
	}

	maxUploadBytes := int64(cfg.Server.MaxUploadMB) << 20
	if maxUploadBytes <= 0 {
		maxUploadBytes = 10 << 20 // 10 MiB safety net
	}

	h, err := wakewordtraining.New(wakewordtraining.Options{
		Store:             st,
		AudioDir:          audioDir,
		MaxUploadBytes:    maxUploadBytes,
		PerUserQuotaBytes: quota,
		AcceptUploads:     true,
	})
	if err != nil {
		app.Health.SetReadyWithOptions(componentID, StatusUnavailable,
			fmt.Sprintf("init failed: %v", err),
			ComponentOptions{Blocking: false, Kind: "feature"})
		return nil
	}
	h.Mount(app.Mux)
	app.Health.SetReady(componentID, StatusOK, "listening")
	slog.Info("wakeword training endpoint mounted",
		"path", "/v1/wakeword/activations",
		"audio_dir", audioDir,
		"quota_bytes", quota,
		"max_upload_bytes", maxUploadBytes)
	return h
}

// resolveAudioDir picks the on-disk location for uploaded activation
// audio. Operators can override via [server.training_data].audio_dir;
// when blank we fall back to <model_dir>/wakeword-activations which
// keeps voice data co-located with other large server artefacts so
// the operator only has to mount one persistent volume.
func resolveAudioDir(cfg *config.Config) string {
	if dir := strings.TrimSpace(cfg.Server.TrainingData.AudioDir); dir != "" {
		return dir
	}
	base := strings.TrimSpace(cfg.Server.ModelDir)
	if base == "" {
		base = "/var/lib/speechkit"
	}
	return filepath.Join(base, "wakeword-activations")
}
