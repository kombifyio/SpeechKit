//go:build linux

package voiceagent

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// voiceSampleRoutePattern mirrors the hosted qualification sample
// validation for route, provider and fallback-outcome ids.
var voiceSampleRoutePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// Offline TurnDelivery sampling (platform-9ph400.1.8 follow-up wiring).
//
// The live sampler turns observed voice turns into the same aggregate
// VoiceRouteSample shape the hosted qualification endpoint already
// evaluates (POST /v1/internal/model-modes/voice-qualification), so a
// candidate route can be compared with the configured primary on the same
// supported-device examples for errors, task success, time to first audio,
// device load, battery and gross cost. It is offline and silent by
// construction: it reads TurnDelivery records (counts and durations only,
// never transcript or audio) joined by an offline harness to per-turn
// facts the records themselves do not carry — language, device class,
// scenario and any measured load, battery or gross cost. No audible test
// ever feeds this evidence.
//
// Evidence stays honest: a turn joins a sample only when its facts name a
// valid (language, device class) cell and its route maps to a voice slot.
// First-audio, load and battery are turns-weighted means over the turns
// that measured them (nil when none did); gross cost is known only when
// every turn in the cell reported it. Missing facts are never reported as
// zero, and turns that cannot be attributed are counted as skipped, never
// silently folded into a cell.

// TurnSampleFacts are the offline harness facts for one turn, joined by
// TurnID. Pointer measurements stay nil when unmeasured (unknown).
type TurnSampleFacts struct {
	Language          string
	DeviceClass       string
	Scenario          string // "" = normal; else an edge scenario
	FallbackOutcome   string
	GrossCostUSD      *float64
	DeviceLoadPct     *float64
	BatteryPctPerHour *float64
}

// VoiceRouteSample is one aggregate measurement cell in the hosted
// qualification wire shape ("grossCostUsd" included). Counts and rates
// only: no transcript, audio or identity.
type VoiceRouteSample struct {
	Slot              string   `json:"slot"`
	Route             string   `json:"route"`
	Provider          string   `json:"provider,omitempty"`
	Language          string   `json:"language"`
	DeviceClass       string   `json:"deviceClass"`
	Scenario          string   `json:"scenario,omitempty"`
	Turns             int      `json:"turns"`
	Errors            int      `json:"errors"`
	TaskSuccesses     int      `json:"taskSuccesses"`
	FirstAudioP50Ms   *float64 `json:"firstAudioP50Ms,omitempty"`
	DeviceLoadPct     *float64 `json:"deviceLoadPct,omitempty"`
	BatteryPctPerHour *float64 `json:"batteryPctPerHour,omitempty"`
	GrossCostUSD      *float64 `json:"grossCostUsd,omitempty"`
	FallbackOutcome   string   `json:"fallbackOutcome,omitempty"`
}

// voiceSampleSlot maps a SpeechKit route id to its qualification slot:
// realtime.* is the native realtime leg, tts.* the synthesis leg and
// stt.*/asr.* the recognition leg. Anything else names no slot a pin can
// configure and never enters a sample.
func voiceSampleSlot(route string) string {
	head := route
	if dot := strings.Index(route, "."); dot >= 0 {
		head = route[:dot]
	}
	switch strings.ToLower(head) {
	case "realtime":
		return "realtime"
	case "tts":
		return "tts"
	case "stt", "asr":
		return "asr"
	}
	return ""
}

func validVoiceSampleScenario(scenario string) bool {
	switch scenario {
	case "normal", "unsupported_device", "provider_outage", "reconnect", "subsidy_exhausted":
		return true
	}
	return false
}

func stageObserved(stages []string, stage string) bool {
	for _, candidate := range stages {
		if candidate == stage {
			return true
		}
	}
	return false
}

type voiceSampleCell struct {
	slot, route, provider, language, device, scenario, outcome string
	turns, errors, successes                                   int
	firstSum                                                   float64
	firstTurns                                                 int
	loadSum                                                    float64
	loadTurns                                                  int
	batterySum                                                 float64
	batteryTurns                                               int
	costSum                                                    float64
	costAllKnown                                               bool
}

// SampleTurnDeliveries aggregates TurnDelivery records into qualification
// samples. Attempts of one turn reconcile first (ReconcileTurns), so a
// retry or failover counts once. An error is a turn whose input was
// accepted but no first audio was sent (no-input turns are not errors);
// a task success is a completed or verified turn. The second result
// counts reconciled voice-agent turns that were skipped because their
// facts were missing/invalid, their route names no slot, or their mode is
// not the voice-agent mode.
func SampleTurnDeliveries(records []TurnDelivery, factsByTurn map[string]TurnSampleFacts) ([]VoiceRouteSample, int) {
	cells := map[voiceSampleCell]*voiceSampleCell{}
	skipped := 0
	for _, turn := range ReconcileTurns(records) {
		if turn.Mode != VoiceModeVoiceAgent {
			skipped++
			continue
		}
		facts, ok := factsByTurn[turn.TurnID]
		if !ok || !voiceSampleLanguageOK(facts.Language) || !voiceSampleDeviceOK(facts.DeviceClass) {
			skipped++
			continue
		}
		scenario := facts.Scenario
		if scenario == "" {
			scenario = "normal"
		}
		if !validVoiceSampleScenario(scenario) {
			skipped++
			continue
		}
		slot := voiceSampleSlot(turn.Route)
		if slot == "" || !voiceSampleRoutePattern.MatchString(turn.Route) {
			skipped++
			continue
		}
		// The provider normalizes exactly like the qualification side
		// (trimmed, lowercased) so a sample binds to the configured
		// (slot, route, provider) incarnation it was measured on.
		provider := strings.ToLower(strings.TrimSpace(turn.Provider))
		if provider != "" && !voiceSampleRoutePattern.MatchString(provider) {
			skipped++
			continue
		}
		outcome := ""
		if scenario != "normal" {
			if facts.FallbackOutcome != "" && !voiceSampleRoutePattern.MatchString(facts.FallbackOutcome) {
				skipped++
				continue
			}
			// Edge evidence groups per observed outcome: conflicting
			// outcomes stay separate samples (the qualification side
			// requires unanimous agreement), never overwritten.
			outcome = facts.FallbackOutcome
		}
		key := voiceSampleCell{slot: slot, route: turn.Route, provider: provider, language: facts.Language, device: facts.DeviceClass, scenario: scenario, outcome: outcome}
		cell := cells[key]
		if cell == nil {
			cell = &voiceSampleCell{slot: slot, route: turn.Route, provider: provider, language: facts.Language, device: facts.DeviceClass, scenario: scenario, outcome: outcome, costAllKnown: true}
			cells[key] = cell
		}
		cell.turns++
		if stageObserved(turn.Stages, StageInputAccepted) && !stageObserved(turn.Stages, StageFirstAudioSent) && !stageObserved(turn.Stages, StageNoInput) {
			cell.errors++
		}
		if turn.VerifiedAction || stageObserved(turn.Stages, StageCompletion) {
			cell.successes++
		}
		if turn.FirstAudioMs >= 0 {
			cell.firstSum += float64(turn.FirstAudioMs)
			cell.firstTurns++
		}
		if facts.DeviceLoadPct != nil && voiceSamplePercentOK(*facts.DeviceLoadPct) {
			cell.loadSum += *facts.DeviceLoadPct
			cell.loadTurns++
		}
		if facts.BatteryPctPerHour != nil && voiceSamplePercentOK(*facts.BatteryPctPerHour) {
			cell.batterySum += *facts.BatteryPctPerHour
			cell.batteryTurns++
		}
		if facts.GrossCostUSD != nil && voiceSampleCostOK(*facts.GrossCostUSD) {
			cell.costSum += *facts.GrossCostUSD
		} else {
			cell.costAllKnown = false
		}
	}
	samples := make([]VoiceRouteSample, 0, len(cells))
	for _, cell := range cells {
		sample := VoiceRouteSample{
			Slot: cell.slot, Route: cell.route, Provider: cell.provider,
			Language: cell.language, DeviceClass: cell.device, Scenario: cell.scenario,
			Turns: cell.turns, Errors: cell.errors, TaskSuccesses: cell.successes,
			FallbackOutcome: cell.outcome,
		}
		if cell.firstTurns > 0 {
			value := cell.firstSum / float64(cell.firstTurns)
			sample.FirstAudioP50Ms = &value
		}
		if cell.loadTurns > 0 {
			value := cell.loadSum / float64(cell.loadTurns)
			sample.DeviceLoadPct = &value
		}
		if cell.batteryTurns > 0 {
			value := cell.batterySum / float64(cell.batteryTurns)
			sample.BatteryPctPerHour = &value
		}
		if cell.costAllKnown && cell.turns > 0 {
			value := cell.costSum
			sample.GrossCostUSD = &value
		}
		samples = append(samples, sample)
	}
	sort.Slice(samples, func(i, j int) bool {
		left, right := samples[i], samples[j]
		for _, pair := range [][2]string{
			{left.Slot, right.Slot}, {left.Route, right.Route}, {left.Provider, right.Provider},
			{left.Language, right.Language}, {left.DeviceClass, right.DeviceClass},
			{left.Scenario, right.Scenario}, {left.FallbackOutcome, right.FallbackOutcome},
		} {
			if pair[0] != pair[1] {
				return pair[0] < pair[1]
			}
		}
		return false
	})
	return samples, skipped
}

func voiceSampleLanguageOK(language string) bool {
	primary, rest, _ := strings.Cut(language, "-")
	if len(primary) < 2 || len(primary) > 3 {
		return false
	}
	for _, r := range primary {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	if rest == "" {
		return !strings.Contains(language, "-")
	}
	return len(rest) == 2 && rest[0] >= 'A' && rest[0] <= 'Z' && rest[1] >= 'A' && rest[1] <= 'Z'
}

func voiceSampleDeviceOK(device string) bool {
	if device == "" || len(device) > 64 {
		return false
	}
	for i, r := range device {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			continue
		}
		if r == '-' && i > 0 {
			continue
		}
		return false
	}
	return true
}

func voiceSamplePercentOK(value float64) bool { return value >= 0 && value <= 100 }
func voiceSampleCostOK(value float64) bool {
	return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

// VoiceRouteSampleComparison pairs one candidate cell with the baseline
// route of its slot on the same (language, device class). Deltas are
// candidate minus baseline; a nil delta stays unknown instead of zero.
type VoiceRouteSampleComparison struct {
	Slot                     string            `json:"slot"`
	Language                 string            `json:"language"`
	DeviceClass              string            `json:"deviceClass"`
	BaselineRoute            string            `json:"baselineRoute"`
	BaselineAvailable        bool              `json:"baselineAvailable"`
	CandidateRoute           string            `json:"candidateRoute"`
	Baseline                 *VoiceRouteSample `json:"baseline"`
	Candidate                *VoiceRouteSample `json:"candidate"`
	ErrorRateDelta           *float64          `json:"errorRateDelta"`
	SuccessRateDelta         *float64          `json:"successRateDelta"`
	FirstAudioMsDelta        *float64          `json:"firstAudioMsDelta"`
	GrossCostPerSuccessDelta *float64          `json:"grossCostPerSuccessUsdDelta"`
}

func voiceSampleRate(numerator, turns int) *float64 {
	if turns <= 0 {
		return nil
	}
	value := float64(numerator) / float64(turns)
	return &value
}

func voiceSampleCostPerSuccess(sample *VoiceRouteSample) *float64 {
	if sample == nil || sample.GrossCostUSD == nil || sample.TaskSuccesses <= 0 {
		return nil
	}
	value := *sample.GrossCostUSD / float64(sample.TaskSuccesses)
	return &value
}

func voiceSampleDelta(candidate, baseline *float64) *float64 {
	if candidate == nil || baseline == nil {
		return nil
	}
	value := *candidate - *baseline
	return &value
}

// CompareVoiceRouteSamples compares every non-baseline normal-scenario
// sample against the baseline route's sample on the same cell. The
// baseline binds to one (route, provider) incarnation — the lowest
// provider among the route's samples, deterministically — so the same
// route measured under another provider compares as a candidate instead
// of silently becoming (or duplicating) the baseline. When the baseline
// route has no sample on a cell the comparison says so explicitly
// (baselineAvailable false, null baseline and deltas) instead of
// substituting another measured route.
func CompareVoiceRouteSamples(samples []VoiceRouteSample, baselineRoute string) []VoiceRouteSampleComparison {
	byCell := map[string][]*VoiceRouteSample{}
	for i := range samples {
		sample := &samples[i]
		if sample.Scenario != "" && sample.Scenario != "normal" {
			continue
		}
		cell := sample.Slot + "|" + sample.Language + "|" + sample.DeviceClass
		byCell[cell] = append(byCell[cell], sample)
	}
	providerKey := func(sample *VoiceRouteSample) string {
		return strings.ToLower(strings.TrimSpace(sample.Provider))
	}
	var out []VoiceRouteSampleComparison
	for cell, cellSamples := range byCell {
		parts := strings.SplitN(cell, "|", 3)
		slot, language, device := parts[0], parts[1], parts[2]
		sort.Slice(cellSamples, func(i, j int) bool {
			if cellSamples[i].Route != cellSamples[j].Route {
				return cellSamples[i].Route < cellSamples[j].Route
			}
			return providerKey(cellSamples[i]) < providerKey(cellSamples[j])
		})
		var baseline *VoiceRouteSample
		for _, sample := range cellSamples {
			if sample.Route == baselineRoute {
				baseline = sample
				break
			}
		}
		for _, candidate := range cellSamples {
			if baseline != nil && candidate.Route == baseline.Route && providerKey(candidate) == providerKey(baseline) {
				continue
			}
			comparison := VoiceRouteSampleComparison{
				Slot: slot, Language: language, DeviceClass: device,
				BaselineRoute: baselineRoute, BaselineAvailable: baseline != nil,
				CandidateRoute: candidate.Route, Baseline: baseline, Candidate: candidate,
			}
			if baseline != nil {
				comparison.ErrorRateDelta = voiceSampleDelta(voiceSampleRate(candidate.Errors, candidate.Turns), voiceSampleRate(baseline.Errors, baseline.Turns))
				comparison.SuccessRateDelta = voiceSampleDelta(voiceSampleRate(candidate.TaskSuccesses, candidate.Turns), voiceSampleRate(baseline.TaskSuccesses, baseline.Turns))
				comparison.FirstAudioMsDelta = voiceSampleDelta(candidate.FirstAudioP50Ms, baseline.FirstAudioP50Ms)
				comparison.GrossCostPerSuccessDelta = voiceSampleDelta(voiceSampleCostPerSuccess(candidate), voiceSampleCostPerSuccess(baseline))
			}
			out = append(out, comparison)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := out[i], out[j]
		for _, pair := range [][2]string{
			{left.Slot, right.Slot}, {left.Language, right.Language},
			{left.DeviceClass, right.DeviceClass}, {left.CandidateRoute, right.CandidateRoute},
		} {
			if pair[0] != pair[1] {
				return pair[0] < pair[1]
			}
		}
		leftProvider, rightProvider := "", ""
		if left.Candidate != nil {
			leftProvider = providerKey(left.Candidate)
		}
		if right.Candidate != nil {
			rightProvider = providerKey(right.Candidate)
		}
		return leftProvider < rightProvider
	})
	if out == nil {
		out = []VoiceRouteSampleComparison{}
	}
	return out
}
