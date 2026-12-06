package customize

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"text/template"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
)

type Set struct {
	Words        []speechcustomize.Word
	Replacements []speechcustomize.Replacement
}

type DictionaryEntry = speechcustomize.DictionaryEntry

type MatchRecord struct {
	ReplacementID string `json:"replacement_id,omitempty"`
	Term          string `json:"term"`
	Count         int    `json:"count"`
}

type Action struct {
	ReplacementID string               `json:"replacement_id,omitempty"`
	Kind          speechcustomize.Kind `json:"kind"`
	Intent        string               `json:"intent,omitempty"`
	Text          string               `json:"text,omitempty"`
	Template      string               `json:"template,omitempty"`
	Payload       map[string]any       `json:"payload,omitempty"`
	MatchedText   string               `json:"matched_text,omitempty"`
	Count         int                  `json:"count"`
}

type ApplyResult struct {
	Text    string
	Matches []MatchRecord
	Actions []Action
}

func PublicActions(actions []Action) []speechkit.CustomizationAction {
	if len(actions) == 0 {
		return nil
	}
	out := make([]speechkit.CustomizationAction, 0, len(actions))
	for _, action := range actions {
		out = append(out, speechkit.CustomizationAction{
			ReplacementID: action.ReplacementID,
			Kind:          string(action.Kind),
			Intent:        action.Intent,
			Text:          action.Text,
			Template:      action.Template,
			Payload:       clonePayload(action.Payload),
			MatchedText:   action.MatchedText,
			Count:         action.Count,
		})
	}
	return out
}

type ProviderBias = speechcustomize.ProviderBias

type ProviderBiasPreview = speechcustomize.ProviderBiasPreview

type CompiledApplier struct {
	Replacements []speechcustomize.Replacement
	compiled     []compiledReplacement
}

type compiledReplacement struct {
	Replacement speechcustomize.Replacement
	Regexp      *regexp.Regexp
}

const maxReplacementApplyPasses = 8

func WordsFromDictionary(entries []DictionaryEntry) []speechcustomize.Word {
	return speechcustomize.WordsFromDictionary(entries)
}

func ReplacementsFromDictionary(entries []DictionaryEntry) []speechcustomize.Replacement {
	replacements := make([]speechcustomize.Replacement, 0, len(entries))
	for _, entry := range entries {
		if !entry.Enabled {
			continue
		}
		spoken := strings.TrimSpace(entry.Spoken)
		canonical := strings.TrimSpace(entry.Canonical)
		if spoken == "" || canonical == "" || strings.EqualFold(spoken, canonical) {
			continue
		}
		replacement := speechcustomize.WithDefaultsReplacement(speechcustomize.Replacement{
			Kind:     speechcustomize.KindSubstitution,
			Language: speechcustomize.NormalizeLanguage(entry.Language),
			Modes:    []speechcustomize.Mode{speechcustomize.ModeDictation, speechcustomize.ModeAssist},
			Stage:    speechcustomize.StagePostSTT,
			Match: speechcustomize.Match{
				Type:         speechcustomize.MatchSpokenAlias,
				Pattern:      spoken,
				WordBoundary: true,
			},
			Output:     speechcustomize.ReplacementOutput{Text: canonical},
			Source:     firstNonEmpty(entry.Source, "settings"),
			Enabled:    true,
			UsageCount: entry.UsageCount,
		})
		replacements = append(replacements, replacement)
	}
	return replacements
}

func DictionaryFromSet(set Set) []DictionaryEntry {
	entries := make([]DictionaryEntry, 0, len(set.Words)+len(set.Replacements))
	seen := map[string]struct{}{}
	seenCanonical := map[string]struct{}{}
	for _, replacement := range set.Replacements {
		if !replacement.Enabled || replacement.Stage != speechcustomize.StagePostSTT {
			continue
		}
		if replacement.Kind != speechcustomize.KindSubstitution && replacement.Kind != speechcustomize.KindSynonym {
			continue
		}
		spoken := strings.TrimSpace(replacement.Match.Pattern)
		canonical := strings.TrimSpace(replacement.Output.Text)
		if spoken == "" || canonical == "" {
			continue
		}
		key := dictionaryKey(spoken, canonical, replacement.Language)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		seenCanonical[strings.ToLower(replacement.Language+"\x00"+canonical)] = struct{}{}
		entries = append(entries, DictionaryEntry{
			Spoken:     spoken,
			Canonical:  canonical,
			Language:   replacement.Language,
			Source:     replacement.Source,
			Enabled:    true,
			UsageCount: replacement.UsageCount,
		})
	}
	for _, word := range set.Words {
		if !word.Enabled || strings.TrimSpace(word.Term) == "" {
			continue
		}
		canonicalKey := strings.ToLower(word.Language + "\x00" + strings.TrimSpace(word.Term))
		if _, ok := seenCanonical[canonicalKey]; ok {
			continue
		}
		key := dictionaryKey(word.Term, word.Term, word.Language)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		entries = append(entries, DictionaryEntry{
			Spoken:     word.Term,
			Canonical:  word.Term,
			Language:   word.Language,
			Source:     word.Source,
			Enabled:    true,
			UsageCount: word.UsageCount,
		})
	}
	return entries
}

func BuildPrompt(words []speechcustomize.Word) string {
	return speechcustomize.BuildPrompt(words)
}

func BuildKeyterms(words []speechcustomize.Word) []string {
	return speechcustomize.BuildKeyterms(words)
}

func BuildVoiceAgentHint(words []speechcustomize.Word) string {
	return speechcustomize.BuildVoiceAgentHint(words)
}

func BuildProviderBias(words []speechcustomize.Word) ProviderBias {
	return speechcustomize.BuildProviderBias(words)
}

func CanonicalTerms(words []speechcustomize.Word) []string {
	return speechcustomize.CanonicalTerms(words)
}

func BuildProviderBiasForModality(words []speechcustomize.Word, modality string) ProviderBias {
	return speechcustomize.BuildProviderBiasForModality(words, modality)
}

func Apply(text string, replacements []speechcustomize.Replacement, stage speechcustomize.Stage) (ApplyResult, error) {
	applier, err := CompileApplier(replacements, speechcustomize.Context{Stage: stage})
	if err != nil {
		return ApplyResult{Text: text}, err
	}
	return applier.Apply(text), nil
}

func CompileApplier(replacements []speechcustomize.Replacement, context speechcustomize.Context) (*CompiledApplier, error) {
	active := activeReplacements(replacements, context)
	compiled := make([]compiledReplacement, 0, len(active))
	for _, replacement := range active {
		re, err := compileReplacement(replacement)
		if err != nil {
			return nil, err
		}
		compiled = append(compiled, compiledReplacement{Replacement: replacement, Regexp: re})
	}
	return &CompiledApplier{Replacements: active, compiled: compiled}, nil
}

func (a *CompiledApplier) Apply(text string) ApplyResult {
	result := ApplyResult{Text: text}
	if a == nil {
		return result
	}
	for _, replacement := range a.compiled {
		total := 0
		if replacement.Replacement.Kind == speechcustomize.KindCommand {
			matches := replacement.Regexp.FindAllString(result.Text, -1)
			if len(matches) == 0 {
				continue
			}
			total = len(matches)
			firstMatch := matches[0]
			rendered := renderReplacementOutput(replacement.Replacement, result.Text, firstMatch)
			result.Actions = append(result.Actions, Action{
				ReplacementID: replacement.Replacement.ID,
				Kind:          replacement.Replacement.Kind,
				Intent:        strings.TrimSpace(replacement.Replacement.Output.Intent),
				Text:          rendered,
				Template:      strings.TrimSpace(replacement.Replacement.Output.Template),
				Payload:       clonePayload(replacement.Replacement.Output.Payload),
				MatchedText:   firstMatch,
				Count:         total,
			})
			result.Matches = append(result.Matches, MatchRecord{
				ReplacementID: replacement.Replacement.ID,
				Term:          firstNonEmpty(replacement.Replacement.Output.Intent, firstMatch),
				Count:         total,
			})
			continue
		}
		for pass := 0; pass < maxReplacementApplyPasses; pass++ {
			matches := replacement.Regexp.FindAllString(result.Text, -1)
			if len(matches) == 0 {
				break
			}
			count := len(matches)
			var next string
			if strings.TrimSpace(replacement.Replacement.Output.Template) == "" {
				next = replacement.Regexp.ReplaceAllString(result.Text, replacement.Replacement.Output.Text)
			} else {
				current := result.Text
				next = replacement.Regexp.ReplaceAllStringFunc(result.Text, func(match string) string {
					return renderReplacementOutput(replacement.Replacement, current, match)
				})
			}
			if next == result.Text {
				break
			}
			result.Text = next
			total += count
		}
		if total > 0 {
			result.Matches = append(result.Matches, MatchRecord{
				ReplacementID: replacement.Replacement.ID,
				Term:          renderReplacementOutput(replacement.Replacement, text, ""),
				Count:         total,
			})
		}
	}
	return result
}

func activeReplacements(replacements []speechcustomize.Replacement, context speechcustomize.Context) []speechcustomize.Replacement {
	stage := speechcustomize.NormalizeStage(context.Stage)
	mode := speechcustomize.NormalizeMode(context.Mode)
	active := make([]speechcustomize.Replacement, 0, len(replacements))
	for _, replacement := range replacements {
		replacement = speechcustomize.WithDefaultsReplacement(replacement)
		if !replacement.Enabled {
			continue
		}
		if stage != "" && replacement.Stage != stage {
			continue
		}
		if !replacementKindIsActive(replacement.Kind) {
			continue
		}
		if mode != "" && len(replacement.Modes) > 0 && !replacementHasMode(replacement, mode) {
			continue
		}
		if !tagsMatch(context.Tags, replacement.Tags) {
			continue
		}
		if !replacementHasRunnableOutput(replacement) || strings.TrimSpace(replacement.Match.Pattern) == "" {
			continue
		}
		active = append(active, replacement)
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].Priority != active[j].Priority {
			return active[i].Priority > active[j].Priority
		}
		return active[i].ID < active[j].ID
	})
	return active
}

func replacementHasMode(replacement speechcustomize.Replacement, mode speechcustomize.Mode) bool {
	for _, candidate := range replacement.Modes {
		if speechcustomize.NormalizeMode(candidate) == mode {
			return true
		}
	}
	return false
}

func tagsMatch(contextTags, itemTags []string) bool {
	if len(itemTags) == 0 {
		return true
	}
	if len(contextTags) == 0 {
		return true
	}
	seen := map[string]struct{}{}
	for _, tag := range contextTags {
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag != "" {
			seen[tag] = struct{}{}
		}
	}
	for _, tag := range itemTags {
		if _, ok := seen[strings.ToLower(strings.TrimSpace(tag))]; ok {
			return true
		}
	}
	return false
}

func replacementKindIsActive(kind speechcustomize.Kind) bool {
	switch kind {
	case speechcustomize.KindSubstitution, speechcustomize.KindSynonym, speechcustomize.KindSnippet, speechcustomize.KindTemplate, speechcustomize.KindCommand:
		return true
	default:
		return false
	}
}

func replacementHasRunnableOutput(replacement speechcustomize.Replacement) bool {
	output := replacement.Output
	switch replacement.Kind {
	case speechcustomize.KindCommand:
		return strings.TrimSpace(output.Intent) != "" || strings.TrimSpace(output.Text) != "" || strings.TrimSpace(output.Template) != "" || len(output.Payload) > 0
	case speechcustomize.KindSubstitution:
		// Empty output text deletes the match (filler-word stripping).
		return true
	case speechcustomize.KindSynonym, speechcustomize.KindSnippet, speechcustomize.KindTemplate:
		return strings.TrimSpace(output.Text) != "" || strings.TrimSpace(output.Template) != ""
	default:
		return false
	}
}

func renderReplacementOutput(replacement speechcustomize.Replacement, input, match string) string {
	raw := strings.TrimSpace(replacement.Output.Template)
	if raw == "" {
		return replacement.Output.Text
	}
	tmpl, err := template.New("replacement").Option("missingkey=zero").Funcs(template.FuncMap{
		"lower": strings.ToLower,
		"upper": strings.ToUpper,
		"trim":  strings.TrimSpace,
	}).Parse(raw)
	if err != nil {
		return raw
	}
	data := map[string]any{
		"ID":      replacement.ID,
		"Kind":    replacement.Kind,
		"Input":   input,
		"Match":   match,
		"Intent":  replacement.Output.Intent,
		"Payload": replacement.Output.Payload,
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return raw
	}
	return buf.String()
}

func clonePayload(payload map[string]any) map[string]any {
	if len(payload) == 0 {
		return nil
	}
	out := make(map[string]any, len(payload))
	for key, value := range payload {
		out[key] = value
	}
	return out
}

func compileReplacement(replacement speechcustomize.Replacement) (*regexp.Regexp, error) {
	pattern := strings.TrimSpace(replacement.Match.Pattern)
	matchType := speechcustomize.NormalizeMatchType(replacement.Match.Type)
	if matchType != speechcustomize.MatchRegex {
		pattern = regexp.QuoteMeta(pattern)
		if replacement.Match.WordBoundary || matchType == speechcustomize.MatchPhrase || matchType == speechcustomize.MatchSpokenAlias {
			pattern = `\b` + pattern + `\b`
		}
	}
	if !replacement.Match.CaseSensitive {
		pattern = `(?i)` + pattern
	}
	re, err := compileReplacementPattern(pattern)
	if err != nil {
		return nil, fmt.Errorf("customize: compile replacement %q: %w", replacement.ID, err)
	}
	return re, nil
}

// Compiled replacement patterns are shared: Apply and CompileApplier run for
// every transcript, and recompiling each dictionary entry dominated their
// cost. A *regexp.Regexp is safe for concurrent use, and no caller here uses
// its one mutating method (Longest), so a cached pattern behaves exactly like
// a freshly compiled one. The cache is bounded by entry count and pattern
// length; it is emptied when full, and a pattern that fails to compile is
// never cached, so the error path is unchanged.
const (
	maxCachedReplacementPatterns     = 4096
	maxCachedReplacementPatternBytes = 1024
)

var replacementPatterns = struct {
	mu sync.RWMutex
	m  map[string]*regexp.Regexp
}{m: make(map[string]*regexp.Regexp)}

func compileReplacementPattern(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > maxCachedReplacementPatternBytes {
		return regexp.Compile(pattern)
	}
	replacementPatterns.mu.RLock()
	re, ok := replacementPatterns.m[pattern]
	replacementPatterns.mu.RUnlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	replacementPatterns.mu.Lock()
	if len(replacementPatterns.m) >= maxCachedReplacementPatterns {
		clear(replacementPatterns.m)
	}
	replacementPatterns.m[pattern] = re
	replacementPatterns.mu.Unlock()
	return re, nil
}

func dictionaryKey(spoken, canonical, language string) string {
	return strings.ToLower(strings.TrimSpace(language) + "\x00" + strings.TrimSpace(spoken) + "\x00" + strings.TrimSpace(canonical))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
