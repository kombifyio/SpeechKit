//go:build linux

package voiceagent

import (
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
)

// VoiceRoutePin is the session's pinned route snapshot type.
type VoiceRoutePin = wssession.VoiceRoutePin

// VoiceRoutePinRoute is one ordered route of a pinned slot.
type VoiceRoutePinRoute = wssession.VoiceRoutePinRoute

// sessionVoiceRoutePin copies a verified mint-time pin onto its session
// form. The snapshot is immutable for the session's life: nothing here or
// downstream mutates it, and a renewal carries no pin, so a policy rollback
// can never rewrite an ongoing session's routes.
func sessionVoiceRoutePin(pin *middleware.VoiceRoutePin) *wssession.VoiceRoutePin {
	if pin == nil {
		return nil
	}
	routes := func(in []middleware.VoiceRoutePinRoute) []wssession.VoiceRoutePinRoute {
		if len(in) == 0 {
			return nil
		}
		out := make([]wssession.VoiceRoutePinRoute, len(in))
		for i, route := range in {
			out[i] = wssession.VoiceRoutePinRoute{ID: route.ID, Provider: route.Provider}
		}
		return out
	}
	return &wssession.VoiceRoutePin{
		Revision:        pin.Revision,
		Mode:            pin.Mode,
		Language:        pin.Language,
		DeviceClass:     pin.DeviceClass,
		Execution:       pin.Execution,
		ReasoningModel:  pin.ReasoningModel,
		ReasoningEffort: pin.ReasoningEffort,
		Realtime:        pin.Realtime,
		ASR:             pin.ASR,
		TTS:             pin.TTS,
		RealtimeRoutes:  routes(pin.RealtimeRoutes),
		ASRRoutes:       routes(pin.ASRRoutes),
		TTSRoutes:       routes(pin.TTSRoutes),
		Fallback: wssession.VoiceRoutePinFallback{
			ProviderOutage:   pin.Fallback.ProviderOutage,
			Reconnect:        pin.Fallback.Reconnect,
			SubsidyExhausted: pin.Fallback.SubsidyExhausted,
		},
		BackgroundBudgets: wssession.VoiceRoutePinBudgets{
			MaxConcurrentSessions: pin.BackgroundBudgets.MaxConcurrentSessions,
			MaxMinutesPerDay:      pin.BackgroundBudgets.MaxMinutesPerDay,
		},
		Qualified: pin.Qualified,
		Evidence:  pin.Evidence,
		Reasons:   append([]string(nil), pin.Reasons...),
	}
}

// pinProviderName resolves the hosted provider a pinned session runs when
// neither the client nor the person's own model preference named one. A
// realtime pin maps through the same catalog-profile table as a model
// preference; a composed ASR+TTS pin runs the cascaded pipeline; an
// on-device pin names no hosted provider (the device runs its local legs
// and hosted reasoning is unchanged), so it defaults nothing.
func pinProviderName(pin *wssession.VoiceRoutePin) string {
	if pin == nil || pin.Execution != "hosted" {
		return ""
	}
	if pin.Realtime != "" {
		return voiceAgentProviderForModel(pin.Realtime)
	}
	if pin.ASR != "" && pin.TTS != "" {
		return "cascaded"
	}
	return ""
}
