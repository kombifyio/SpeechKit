package safepath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrResolvesOutside: a path below a root whose existing ancestor resolves
// (through a link) outside every root. Unlike ErrOutsideAllowed (the path as
// written lies elsewhere, so it is not a file under these roots at all), it
// may be a file of these roots behind an escaping or rewritten link, so a
// caller must treat it as not gone.
var ErrResolvesOutside = errors.New("safepath: path resolves outside the allowed directories")

// RemoveExact removes the file at exactly path, below one of roots. It
// reports gone when the file is positively gone and unlinked when this call
// removed it. The name is never trimmed or otherwise normalised beyond
// filepath.Clean, so "a.wav " is a different file from "a.wav".
//
// Gone means removed now, or absent at a location verified inside a root: the
// nearest existing ancestor of the parent is resolved (symlinks followed; a
// dangling link refuses, as an unmounted or escaping target cannot be
// verified) and must lie inside a root before "does not exist" counts. The
// last check and the removal run through os.Root on that resolved root, so a
// component swapped for an escaping link in between cannot redirect them. A
// final symlink is removed as the link, never its target. Anything else is not
// gone: a path outside the roots, an ancestor that resolves outside them, a
// network path, or any error other than "does not exist" (a permission error
// included). Callers keep their record of the file until it is gone.
func RemoveExact(path string, roots ...string) (gone, unlinked bool, err error) {
	if path == "" {
		return true, false, nil
	}
	hasRoot := false
	for _, r := range roots {
		if strings.TrimSpace(r) != "" {
			hasRoot = true
		}
	}
	if !hasRoot {
		// No directory to prove anything against: never gone.
		return false, false, ErrNoAllowedRoots
	}
	if IsNetworkPath(path) {
		return false, false, ErrNetworkPath
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, false, err
	}
	if !lexicallyWithinAny(abs, roots, false) {
		return false, false, ErrOutsideAllowed
	}
	parent, err := resolveExistingPrefix(filepath.Dir(abs))
	if err != nil {
		return false, false, err
	}
	if !lexicallyWithinAny(parent, roots, true) {
		return false, false, ErrResolvesOutside
	}
	rootDir, ok := matchedResolvedRoot(parent, roots)
	if !ok {
		return false, false, ErrResolvesOutside
	}
	rel, err := filepath.Rel(rootDir, filepath.Join(parent, filepath.Base(abs)))
	if err != nil {
		return false, false, err
	}
	if beforeRootOpen != nil {
		beforeRootOpen()
	}
	// The final check and removal go through the root itself (openat with
	// no escaping links), not the string path from "/": a directory swapped
	// for an escaping link after the checks above fails here instead of
	// unlinking outside the root.
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The resolved root itself is absent, so nothing can be below it.
			return true, false, nil
		}
		return false, false, err
	}
	defer root.Close()
	if _, err := root.Lstat(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, false, nil
		}
		return false, false, err
	}
	if err := root.Remove(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, false, nil
		}
		return false, false, err
	}
	return true, true, nil
}

// beforeRootOpen is a test seam between the path checks and the removal.
var beforeRootOpen func()

// matchedResolvedRoot returns the resolved form of the root that contains the
// resolved parent directory.
func matchedResolvedRoot(parent string, roots []string) (string, bool) {
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		resolved, err := ResolveExistingPrefix(root)
		if err != nil {
			continue
		}
		if WithinRoot(parent, resolved) {
			return resolved, true
		}
	}
	return "", false
}

// lexicallyWithinAny reports whether abs lies below one of roots (or is the
// root itself when orRoot), comparing cleaned absolute paths and each root's
// resolved form, without touching abs.
func lexicallyWithinAny(abs string, roots []string, orRoot bool) bool {
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		candidates := []string{rootAbs}
		// The root as resolved, even before it exists (as Contained does).
		if resolved, err := resolveExistingPrefix(rootAbs); err == nil && resolved != rootAbs {
			candidates = append(candidates, resolved)
		}
		for _, r := range candidates {
			rel, err := filepath.Rel(r, abs)
			if err == nil && (orRoot || rel != ".") && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return true
			}
		}
	}
	return false
}

// ResolveExistingPrefix resolves path's symlinks as far as it exists and
// appends the missing rest; a dangling link refuses (it cannot be verified).
func ResolveExistingPrefix(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveExistingPrefix(abs)
}

// WithinRoot reports whether path lies at or below root, both compared as
// given (callers resolve them first).
func WithinRoot(path, root string) bool {
	return lexicallyWithinAny(path, []string{root}, true)
}
