package stt

import (
	"context"
	"fmt"
	"strings"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/catalog"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
)

// EUDictationProvider reports whether the EU data profile admits a dictation
// provider (a provider id, alias or profile id): Deepgram and AssemblyAI on
// their EU hosts, and Mistral AI, whose default host is its EU endpoint. A
// Mistral provider with another base URL is refused per instance through
// [EUEndpointChecker], not here.
func EUDictationProvider(provider string) bool {
	switch catalog.NormalizeProviderID(provider) {
	case "deepgram", "assemblyai", "mistral":
		return true
	default:
		return false
	}
}

func euDictationCandidates(ctx context.Context, candidates []STTProvider, profileID, model string) ([]STTProvider, error) {
	if !netsec.DataProfileEU(ctx) {
		return candidates, nil
	}
	if err := netsec.EUVoiceProfileError(ctx); err != nil {
		return nil, err
	}
	allowed := EUDictationProvider
	if (strings.TrimSpace(profileID) != "" && !allowed(profileID)) || strings.Contains(strings.ToLower(profileID+" "+model), "whisper") {
		return nil, fmt.Errorf("data_profile_processor_ineligible: selected dictation profile is not qualified for EU")
	}
	regional := make([]STTProvider, 0, len(candidates))
	endpointRefused := false
	for _, provider := range candidates {
		if !allowed(provider.Name()) {
			continue
		}
		if checker, ok := provider.(EUEndpointChecker); ok && !checker.EUEndpoint() {
			endpointRefused = true
			continue
		}
		regional = append(regional, provider)
	}
	if len(regional) == 0 && endpointRefused {
		return nil, fmt.Errorf("data_profile_processor_ineligible: the configured dictation endpoint is not an EU host")
	}
	if len(regional) == 0 {
		return nil, fmt.Errorf("data_profile_processor_ineligible: no EU dictation provider is configured")
	}
	return regional, nil
}
