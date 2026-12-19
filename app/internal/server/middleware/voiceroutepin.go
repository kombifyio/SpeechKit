//go:build linux

package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// The Gateway-signed voice-route pin of a hosted SpeechKit session
// (platform-9ph400.1.8, AP08.3). At mint the Gateway fetches the immutable
// session route snapshot from the hosted pin endpoint
// (POST /v1/internal/model-modes/voice-session-route: separate realtime,
// ASR and TTS slots with ordered fallbacks, one policy revision) and signs
// it for this owner and session, exactly like the platform-mode binding
// beside it. SpeechKit verifies the signature and shape here and stores the
// snapshot on the session at creation; a renewal carries no pin and never
// replaces it, so a policy rollback serves new sessions from the restored
// routes while ongoing turns keep the routes they started with. The pin
// names no credential and widens no authority: it only defaults the
// provider a session runs when neither the client nor the person's own
// model preference named one.
const (
	VoiceRoutePinHeader      = "X-Edge-Voice-Route-Pin"
	VoiceRoutePinHMACHeader  = "X-Edge-Voice-Route-Pin-Hmac"
	voiceRoutePinMaxEnvelope = 16384
)

var (
	voicePinRoutePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	// Catalog model ids (the pin's reasoning model) may carry `@`/`:`.
	voicePinReasoningModelPattern = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9._/@:-]{0,127}$`)
	voicePinLanguagePattern       = regexp.MustCompile(`^[a-z]{2,3}(-[A-Z]{2})?$`)
	voicePinDevicePattern         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	voicePinModePattern           = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	voicePinMaxRoutesPerSlot      = 6
)

// VoiceRoutePinRoute is one ordered route of a pinned slot.
type VoiceRoutePinRoute struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
}

// VoiceRoutePinFallback names what a pinned session does when a leg fails.
type VoiceRoutePinFallback struct {
	ProviderOutage   string `json:"providerOutage"`
	Reconnect        string `json:"reconnect"`
	SubsidyExhausted string `json:"subsidyExhausted"`
}

// VoiceRoutePinBudgets bounds background (non-interactive) voice work.
type VoiceRoutePinBudgets struct {
	MaxConcurrentSessions int `json:"maxConcurrentSessions"`
	MaxMinutesPerDay      int `json:"maxMinutesPerDay"`
}

// VoiceRoutePin mirrors the hosted VoiceSessionPin wire shape and
// wssession.VoiceRoutePin field-for-field, so handlers convert directly.
type VoiceRoutePin struct {
	Revision          int64                 `json:"revision"`
	Mode              string                `json:"mode"`
	Language          string                `json:"language"`
	DeviceClass       string                `json:"deviceClass"`
	Execution         string                `json:"execution"`
	ReasoningModel    string                `json:"reasoningModel"`
	ReasoningEffort   string                `json:"reasoningEffort"`
	Realtime          string                `json:"realtime,omitempty"`
	ASR               string                `json:"asr,omitempty"`
	TTS               string                `json:"tts,omitempty"`
	RealtimeRoutes    []VoiceRoutePinRoute  `json:"realtimeRoutes,omitempty"`
	ASRRoutes         []VoiceRoutePinRoute  `json:"asrRoutes,omitempty"`
	TTSRoutes         []VoiceRoutePinRoute  `json:"ttsRoutes,omitempty"`
	Fallback          VoiceRoutePinFallback `json:"fallback"`
	BackgroundBudgets VoiceRoutePinBudgets  `json:"backgroundBudgets"`
	Qualified         bool                  `json:"qualified"`
	Evidence          string                `json:"evidence"`
	Reasons           []string              `json:"reasons"`
}

type voiceRoutePinCtxKey struct{}

// VoiceRoutePinFromContext returns the verified pin of the request, or nil.
func VoiceRoutePinFromContext(ctx context.Context) *VoiceRoutePin {
	if pin, ok := ctx.Value(voiceRoutePinCtxKey{}).(*VoiceRoutePin); ok {
		return pin
	}
	return nil
}

func InjectVoiceRoutePinForTest(ctx context.Context, pin *VoiceRoutePin) context.Context {
	return context.WithValue(ctx, voiceRoutePinCtxKey{}, pin)
}

type voiceRoutePinProof struct {
	Version   int           `json:"version"`
	Kind      string        `json:"kind"`
	Subject   string        `json:"subject"`
	OrgID     string        `json:"orgId"`
	ExpiresAt int64         `json:"expiresAt"`
	Pin       VoiceRoutePin `json:"pin"`
}

var errInvalidVoiceRoutePin = errors.New("invalid voice route pin")

// verifiedVoiceRoutePinFromRequest checks the Gateway's signature, the owner
// and the pin shape. An absent pin is not an error (local installs and edges
// that pin nothing keep the previous behaviour); a present but invalid pin
// fails closed exactly like an invalid platform-mode binding.
func verifiedVoiceRoutePinFromRequest(r *http.Request, id Identity, secret string) (*VoiceRoutePin, bool, error) {
	encoded := strings.TrimSpace(r.Header.Get(VoiceRoutePinHeader))
	signature := strings.TrimSpace(r.Header.Get(VoiceRoutePinHMACHeader))
	if encoded == "" && signature == "" {
		return nil, false, nil
	}
	deny := func() (*VoiceRoutePin, bool, error) { return nil, true, errInvalidVoiceRoutePin }
	if secret == "" || encoded == "" || len(encoded) > voiceRoutePinMaxEnvelope ||
		len(signature) != sha256.Size*2 || signature != strings.ToLower(signature) {
		return deny()
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("speechkit-voice-route-pin-v1\n" + encoded))
	sig, err := hex.DecodeString(signature)
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return deny()
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !utf8.Valid(body) {
		return deny()
	}
	var proof voiceRoutePinProof
	if json.Unmarshal(body, &proof) != nil || proof.Version != 1 || proof.Kind != "voice-route-pin" ||
		proof.Subject != id.UserID || proof.OrgID != id.OrgID || proof.ExpiresAt <= time.Now().Unix() {
		return deny()
	}
	if !validVoiceRoutePin(proof.Pin) {
		return deny()
	}
	pin := proof.Pin
	return &pin, true, nil
}

// validVoiceRoutePin applies the pin endpoint's own invariants: a hosted pin
// carries one complete execution path (the realtime leg, or both ASR and
// TTS) whose primaries head their ordered route lists, an on-device pin
// carries no hosted legs, providers are required plain ids, and every
// fallback field names an allowed action. Anything else is malformed and
// never reaches a session.
func validVoiceRoutePin(pin VoiceRoutePin) bool {
	if pin.Revision < 0 || !voicePinModePattern.MatchString(pin.Mode) ||
		!voicePinLanguagePattern.MatchString(pin.Language) || !voicePinDevicePattern.MatchString(pin.DeviceClass) ||
		!voicePinReasoningModelPattern.MatchString(pin.ReasoningModel) {
		return false
	}
	switch pin.ReasoningEffort {
	case "", "none", "low", "medium", "high", "xhigh":
	default:
		return false
	}
	switch pin.Evidence {
	case "ready", "unqualified", "insufficient_evidence", "no_evidence":
	default:
		return false
	}
	if len(pin.Reasons) > 64 {
		return false
	}
	for _, reason := range pin.Reasons {
		if len(reason) > 512 {
			return false
		}
	}
	for _, routes := range [][]VoiceRoutePinRoute{pin.RealtimeRoutes, pin.ASRRoutes, pin.TTSRoutes} {
		if len(routes) > voicePinMaxRoutesPerSlot {
			return false
		}
		seen := map[string]bool{}
		for _, route := range routes {
			if !voicePinRoutePattern.MatchString(route.ID) || !voicePinRoutePattern.MatchString(route.Provider) || seen[route.ID] {
				return false
			}
			seen[route.ID] = true
		}
	}
	head := func(routes []VoiceRoutePinRoute) string {
		if len(routes) == 0 {
			return ""
		}
		return routes[0].ID
	}
	switch pin.Execution {
	case "hosted":
		realtime := pin.Realtime != "" || len(pin.RealtimeRoutes) > 0
		composed := pin.ASR != "" || pin.TTS != "" || len(pin.ASRRoutes) > 0 || len(pin.TTSRoutes) > 0
		if realtime == composed {
			return false
		}
		if realtime {
			if pin.Realtime == "" || head(pin.RealtimeRoutes) != pin.Realtime {
				return false
			}
		} else if pin.ASR == "" || pin.TTS == "" || head(pin.ASRRoutes) != pin.ASR || head(pin.TTSRoutes) != pin.TTS {
			return false
		}
	case "on_device":
		if pin.Realtime != "" || pin.ASR != "" || pin.TTS != "" ||
			len(pin.RealtimeRoutes) > 0 || len(pin.ASRRoutes) > 0 || len(pin.TTSRoutes) > 0 {
			return false
		}
	default:
		return false
	}
	if !allowedVoicePinFallback(pin.Fallback.ProviderOutage, "next_allowed", "on_device", "none") ||
		!allowedVoicePinFallback(pin.Fallback.Reconnect, "resume_pinned", "next_allowed", "on_device") ||
		!allowedVoicePinFallback(pin.Fallback.SubsidyExhausted, "soft_quota_continue", "on_device", "next_allowed", "none") {
		return false
	}
	return pin.BackgroundBudgets.MaxConcurrentSessions >= 0 && pin.BackgroundBudgets.MaxMinutesPerDay >= 0
}

func allowedVoicePinFallback(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}
