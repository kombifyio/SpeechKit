//go:build linux

package wakewordtraining

// Personal wake-word profiles: how recognition writes one person's own
// pronunciation of a wake phrase ("Hey Curry" for "Hey Kubi"), learned from
// enrollment clips that person recorded on purpose. The second-stage wake
// verifier accepts these spellings for that owner only
// (voiceagent.PersonalWakeLookup).
//
// Profiles live in one JSON file per owner,
// <dir>/<sha(org)>/<sha(user)>/profiles.json, written atomically with 0600.
// The directory segments are hashes of the owner's IDs, so two tenants never
// share a file even when their IDs differ only in characters a file name
// cannot hold. Variants are plain normalized words, never patterns: a
// person's input is compared by equality and never compiled.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kombifyio/SpeechKit/app/internal/safepath"
)

const (
	// MaxPersonalVariantLen caps one stored variant (normalized, spaces
	// included).
	MaxPersonalVariantLen = 48
	// MaxPersonalVariants caps the variants kept per phrase; the oldest go
	// first.
	MaxPersonalVariants = 16
	// maxPersonalVariantWords matches the verifier, which looks at up to
	// three words at a time.
	maxPersonalVariantWords = 3
	// minPersonalVariantLetters keeps a bare "hey" or "ok" from ever
	// becoming a wake word on its own.
	minPersonalVariantLetters = 4
	// maxPersonalProfiles caps the phrases one owner may calibrate.
	maxPersonalProfiles = 16
	// maxPersonalPhraseLen caps a custom phrase.
	maxPersonalPhraseLen = 48
	profilesFileName     = "profiles.json"
)

// PersonalWakeProfile is one owner's calibration of one wake phrase.
type PersonalWakeProfile struct {
	PhraseID string `json:"phrase_id"`
	// Phrase is the display text ("Hey Kubi" or the owner's custom phrase).
	Phrase string `json:"phrase"`
	// Custom marks a phrase the owner chose; its words count as the core.
	Custom  bool   `json:"custom"`
	Enabled bool   `json:"enabled"`
	Locale  string `json:"locale,omitempty"`
	// HeardVariants are normalized spellings (lowercase letters and single
	// spaces, at most three words) the verifier accepts for this owner.
	HeardVariants []string `json:"heard_variants"`
	SampleCount   int      `json:"sample_count"`
	Styles        []string `json:"styles,omitempty"`
	// ConsentGlobal records the separate, default-off permission to use this
	// owner's clips for the shared model. It never affects matching.
	ConsentGlobal bool      `json:"consent_global"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// ProfileStore persists personal wake profiles on disk.
type ProfileStore struct {
	dir string
	mu  sync.Mutex
	now func() time.Time
}

// NewProfileStore returns a store rooted at dir, creating it with 0700.
func NewProfileStore(dir string) (*ProfileStore, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("wakewordtraining: profile store needs a directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("wakewordtraining: ensure profile dir: %w", err)
	}
	return &ProfileStore{dir: dir, now: time.Now}, nil
}

// ErrProfileNotFound reports a phrase without a profile for the owner.
var ErrProfileNotFound = errors.New("wakewordtraining: personal wake profile not found")

// ErrTooManyProfiles reports an owner at the profile cap.
var ErrTooManyProfiles = errors.New("wakewordtraining: too many personal wake profiles")

func ownerSegment(s string) string {
	sum := sha256.Sum256([]byte("speechkit-wake-profile\x00" + s))
	return hex.EncodeToString(sum[:16])
}

// ownerFile is the owner's profile file, verified to resolve inside dir.
func (s *ProfileStore) ownerFile(orgID, userID string) (string, error) {
	if strings.TrimSpace(userID) == "" {
		return "", errors.New("wakewordtraining: profile owner missing")
	}
	path := filepath.Join(s.dir, ownerSegment(orgID), ownerSegment(userID), profilesFileName)
	resolved, err := safepath.Contained(path, s.dir)
	if err != nil {
		return "", fmt.Errorf("wakewordtraining: profile path: %w", err)
	}
	return resolved, nil
}

func (s *ProfileStore) load(path string) ([]PersonalWakeProfile, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is resolved inside the store dir by ownerFile.
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Profiles []PersonalWakeProfile `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("wakewordtraining: decode profiles: %w", err)
	}
	return doc.Profiles, nil
}

func (s *ProfileStore) save(path string, profiles []PersonalWakeProfile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if len(profiles) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].PhraseID < profiles[j].PhraseID })
	raw, err := json.MarshalIndent(map[string]any{"profiles": profiles}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".profiles-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// List returns the owner's profiles.
func (s *ProfileStore) List(orgID, userID string) ([]PersonalWakeProfile, error) {
	path, err := s.ownerFile(orgID, userID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles, err := s.load(path)
	if profiles == nil && err == nil {
		profiles = []PersonalWakeProfile{}
	}
	return profiles, err
}

// Update applies fn to the owner's profile for phraseID (a zero profile with
// PhraseID set when there is none yet) and stores the result.
func (s *ProfileStore) Update(orgID, userID, phraseID string, fn func(*PersonalWakeProfile) error) (PersonalWakeProfile, error) {
	path, err := s.ownerFile(orgID, userID)
	if err != nil {
		return PersonalWakeProfile{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles, err := s.load(path)
	if err != nil {
		return PersonalWakeProfile{}, err
	}
	idx := -1
	for i := range profiles {
		if profiles[i].PhraseID == phraseID {
			idx = i
			break
		}
	}
	if idx < 0 {
		if len(profiles) >= maxPersonalProfiles {
			return PersonalWakeProfile{}, ErrTooManyProfiles
		}
		profiles = append(profiles, PersonalWakeProfile{PhraseID: phraseID, HeardVariants: []string{}})
		idx = len(profiles) - 1
	}
	p := profiles[idx]
	if err := fn(&p); err != nil {
		return PersonalWakeProfile{}, err
	}
	p.PhraseID = phraseID
	if p.HeardVariants == nil {
		p.HeardVariants = []string{}
	}
	p.UpdatedAt = s.now().UTC()
	profiles[idx] = p
	if err := s.save(path, profiles); err != nil {
		return PersonalWakeProfile{}, err
	}
	return p, nil
}

// Delete removes the owner's profile for phraseID.
func (s *ProfileStore) Delete(orgID, userID, phraseID string) error {
	path, err := s.ownerFile(orgID, userID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles, err := s.load(path)
	if err != nil {
		return err
	}
	kept := profiles[:0]
	found := false
	for _, p := range profiles {
		if p.PhraseID == phraseID {
			found = true
			continue
		}
		kept = append(kept, p)
	}
	if !found {
		return ErrProfileNotFound
	}
	return s.save(path, kept)
}

// DeleteOwner removes every profile of the owner (account erasure).
func (s *ProfileStore) DeleteOwner(orgID, userID string) error {
	path, err := s.ownerFile(orgID, userID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// DeleteUser removes every personal wake-word profile file belonging to
// userID across all organisation folders (subject-rights erasure).
func (s *ProfileStore) DeleteUser(userID string) (int, error) {
	if s == nil || strings.TrimSpace(userID) == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	userSeg := ownerSegment(userID)
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		target := filepath.Join(s.dir, entry.Name(), userSeg, profilesFileName)
		gone, _, rerr := safepath.RemoveExact(target, s.dir)
		if rerr != nil {
			return removed, rerr
		}
		if gone {
			removed++
		}
	}
	return removed, nil
}

// Lookup returns what the verifier may accept for the owner's enabled
// profile of phrase: the heard variants and, for a custom phrase, its cores
// (the words joined, and the last word when it is long enough). ok is false
// without an enabled profile; read errors count as no profile, so the
// built-in check always stays in force.
func (s *ProfileStore) Lookup(orgID, userID, phrase string) (variants, cores []string, ok bool) {
	if s == nil || strings.TrimSpace(userID) == "" {
		return nil, nil, false
	}
	id := strings.ToLower(strings.TrimSpace(phrase))
	profiles, err := s.List(orgID, userID)
	if err != nil {
		return nil, nil, false
	}
	for _, p := range profiles {
		if !p.Enabled || strings.ToLower(p.PhraseID) != id {
			continue
		}
		variants = append(variants, p.HeardVariants...)
		if p.Custom {
			words := strings.Fields(NormalizeWakeVariant(p.Phrase))
			if joined := strings.Join(words, ""); len([]rune(joined)) >= minPersonalVariantLetters {
				cores = append(cores, joined)
			}
			if n := len(words); n > 1 && len([]rune(words[n-1])) >= 5 {
				cores = append(cores, words[n-1])
			}
		}
		return variants, cores, len(variants) > 0 || len(cores) > 0
	}
	return nil, nil, false
}

// NormalizeWakeVariant lowercases s, folds German umlauts and keeps letters
// separated by single spaces; every other character splits words. A word
// with a digit is dropped entirely ("Combi 5" never shrinks to "combi").
func NormalizeWakeVariant(s string) string {
	var words []string
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'') || unicode.IsSymbol(r)
	}) {
		var b strings.Builder
		digit := false
		for _, r := range f {
			switch {
			case r == 'ä':
				b.WriteString("ae")
			case r == 'ö':
				b.WriteString("oe")
			case r == 'ü':
				b.WriteString("ue")
			case r == 'ß':
				b.WriteString("ss")
			case unicode.IsDigit(r):
				digit = true
			case unicode.IsLetter(r):
				b.WriteRune(r)
			}
		}
		if !digit && b.Len() > 0 {
			words = append(words, b.String())
		}
	}
	return strings.Join(words, " ")
}

// observedVariant turns a transcript of an enrollment clip into a variant,
// or "" when it is not usable: empty, more than three words, too short,
// too long, or containing digits.
func observedVariant(transcript string) string {
	for _, f := range strings.Fields(transcript) {
		if strings.IndexFunc(f, unicode.IsDigit) >= 0 {
			return ""
		}
	}
	return validVariant(NormalizeWakeVariant(transcript))
}

// validVariant returns v when it is an acceptable normalized variant.
func validVariant(v string) string {
	words := strings.Fields(v)
	if len(words) == 0 || len(words) > maxPersonalVariantWords {
		return ""
	}
	v = strings.Join(words, " ")
	if len(v) > MaxPersonalVariantLen {
		return ""
	}
	if len([]rune(strings.ReplaceAll(v, " ", ""))) < minPersonalVariantLetters {
		return ""
	}
	return v
}

// mergeVariants adds variants to have, dropping duplicates and keeping the
// newest MaxPersonalVariants.
func mergeVariants(have []string, add ...string) []string {
	out := make([]string, 0, len(have)+len(add))
	seen := map[string]bool{}
	for _, v := range append(append([]string(nil), have...), add...) {
		if v = validVariant(v); v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) > MaxPersonalVariants {
		out = out[len(out)-MaxPersonalVariants:]
	}
	return out
}

func mergeStyle(have []string, style string) []string {
	if style == "" {
		return have
	}
	for _, s := range have {
		if s == style {
			return have
		}
	}
	return append(have, style)
}
