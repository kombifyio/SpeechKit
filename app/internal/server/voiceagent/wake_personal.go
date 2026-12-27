//go:build linux

package voiceagent

// Personal wake calibration: the owner of a session may have taught the
// server how recognition writes their own pronunciation of a phrase
// (wakewordtraining profiles). Those spellings widen the second stage for
// that owner's sessions only. They are compared word for word after
// normalization and never compiled as patterns.

import (
	"context"
	"strings"
)

// PersonalWakeLookup returns the owner's enabled calibration of phrase:
// variants are normalized spellings of one to three words ("hey curry"),
// cores are single normalized words or joins accepted like a core (a custom
// phrase's words). ok is false when the owner has none.
type PersonalWakeLookup func(orgID, userID, phrase string) (variants, cores []string, ok bool)

// personalWake is one session's calibration for the candidate phrase.
type personalWake struct {
	variants, cores []string
}

func (p personalWake) empty() bool { return len(p.variants) == 0 && len(p.cores) == 0 }

type personalWakeKey struct{}

// withPersonalWake hands the calibration to the verifier through ctx, so it
// stays bound to the session that looked it up.
func withPersonalWake(ctx context.Context, p personalWake) context.Context {
	if p.empty() {
		return ctx
	}
	return context.WithValue(ctx, personalWakeKey{}, p)
}

func personalWakeFrom(ctx context.Context) personalWake {
	p, _ := ctx.Value(personalWakeKey{}).(personalWake)
	return p
}

// extend adds the calibration to rule without touching the slices it shares
// with the verifier's phrase table.
func (p personalWake) extend(rule wakeRule) wakeRule {
	if p.empty() {
		return rule
	}
	if len(p.cores) > 0 {
		rule.cores = append(append([]string(nil), rule.cores...), p.cores...)
	}
	rule.personal = append(append([]string(nil), rule.personal...), p.variants...)
	return rule
}

// wakePersonalMatches reports whether the spaced words equal one of the
// owner's variants.
func wakePersonalMatches(spaced string, variants []string) bool {
	for _, v := range variants {
		if v != "" && spaced == v {
			return true
		}
	}
	return false
}

// lookupPersonalWake asks the lookup for an authenticated session's owner;
// anonymous sessions and sessions without an owner get none.
func (a *Adapter) lookupPersonalWake(phrase string) personalWake {
	if a.PersonalWake == nil || a.Session == nil || strings.TrimSpace(a.Session.Owner.UserID) == "" {
		return personalWake{}
	}
	variants, cores, ok := a.PersonalWake(a.Session.Owner.OrgID, a.Session.Owner.UserID, phrase)
	if !ok {
		return personalWake{}
	}
	p := personalWake{}
	for _, v := range variants {
		if n := normalizeWakeVariantWords(v); n != "" {
			p.variants = append(p.variants, n)
		}
	}
	for _, c := range cores {
		if n := normalizeWakeWord(c); n != "" {
			p.cores = append(p.cores, n)
		}
	}
	return p
}

// normalizeWakeVariantWords normalizes each word as matchWake does and joins
// them with single spaces.
func normalizeWakeVariantWords(s string) string {
	var words []string
	for _, f := range strings.Fields(s) {
		if w := normalizeWakeWord(f); w != "" {
			words = append(words, w)
		}
	}
	if len(words) == 0 || len(words) > 3 {
		return ""
	}
	return strings.Join(words, " ")
}
