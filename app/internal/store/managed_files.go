package store

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/kombifyio/SpeechKit/app/internal/safepath"
)

// ManagedFileRoots is implemented by stores that keep audio and snapshot
// files on disk. The paths a store returns come from database rows, and a
// shared or foreign Postgres backend lets someone else write those rows, so
// every path is checked against these roots before it is read, served or
// deleted.
type ManagedFileRoots interface {
	ManagedFileRoots() []string
}

// ManagedFileRoots lists the directories this store writes files into.
// Legacy shared directories are not included: they also contain other
// installs' folders, and a prefix check would make those files look owned.
func (s *sqlStore) ManagedFileRoots() []string {
	roots := make([]string, 0, 2)
	if s.audioDir != "" {
		roots = append(roots, s.audioDir)
	}
	if s.snapshotDir != "" && s.snapshotDir != s.audioDir {
		roots = append(roots, s.snapshotDir)
	}
	return roots
}

// legacyDirectFile reports whether path is a file sitting directly in a
// directory this install used before it had a folder of its own. A path in
// another install's subfolder is not.
func (s *sqlStore) legacyDirectFile(path string) bool {
	if path == "" || len(s.legacyFileRoots) == 0 {
		return false
	}
	base := filepath.Base(path)
	if base == "" || base == "." || base == ".." {
		return false
	}
	dir := filepath.Clean(filepath.Dir(path))
	for _, root := range s.legacyFileRoots {
		if root != "" && filepath.Clean(root) == dir {
			return true
		}
	}
	return false
}

func (s *sqlStore) managedRemovalRoots(path string) []string {
	roots := s.ManagedFileRoots()
	if root, ok := s.legacyRemovalRoot(path); ok {
		roots = append(append([]string{}, roots...), root)
	}
	return roots
}

// legacyRemovalRoot is the shared directory a direct legacy file may be
// removed from. The check is the same one ContainedFile applies after
// symlink resolution: a link sitting in the shared directory and pointing
// into another install's folder is not a file of this install. Removal then
// has no root that contains the path, so the other install's file stays.
func (s *sqlStore) legacyRemovalRoot(path string) (string, bool) {
	if !s.legacyDirectFile(path) {
		return "", false
	}
	root := filepath.Clean(filepath.Dir(path))
	resolved, err := safepath.Contained(path, root)
	if err != nil {
		return "", false
	}
	if err := legacyDirectAfterResolve(resolved, root); err != nil {
		return "", false
	}
	return root, true
}

// legacyDirectAfterResolve reports whether resolved is still a direct child
// of legacyRoot once links are followed. safepath.Contained treats the shared
// directory as a tree, so a symlink from that directory into
// install-<other>/ would otherwise pass.
func legacyDirectAfterResolve(resolved, legacyRoot string) error {
	rootAbs, err := filepath.Abs(legacyRoot)
	if err != nil {
		return err
	}
	rootResolved, err := safepath.ResolveExistingPrefix(rootAbs)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootResolved, filepath.Dir(resolved))
	if err != nil || rel != "." {
		return fmt.Errorf("%w: %q", safepath.ErrOutsideAllowed, resolved)
	}
	return nil
}

// ContainedFile resolves a store-supplied path (symlinks followed) and
// returns it only when it lies inside one of st's managed directories. A
// store that does not report its directories owns no files. A path allowed
// only because it sits directly in a legacy shared directory must still be
// a direct child after resolution.
func ContainedFile(st any, path string) (string, error) {
	roots, _ := st.(ManagedFileRoots)
	if roots == nil {
		return "", safepath.ErrNoAllowedRoots
	}
	list := roots.ManagedFileRoots()
	var legacyRoot string
	if legacy, ok := st.(interface{ legacyDirectFile(string) bool }); ok && legacy.legacyDirectFile(path) {
		legacyRoot = filepath.Clean(filepath.Dir(path))
		list = append(append([]string{}, list...), legacyRoot)
	}
	resolved, err := safepath.Contained(path, list...)
	if err != nil {
		return "", err
	}
	if legacyRoot != "" {
		if err := legacyDirectAfterResolve(resolved, legacyRoot); err != nil {
			return "", err
		}
	}
	return resolved, nil
}

// removeManagedFile deletes a store-supplied path only when it is one of
// this store's own files (the exact name, safepath.RemoveExact). A file that
// is already gone locally is not an error. Only a host with custody of the
// files may drop the record a row deletion left for it. Cloud Run still
// removes any local copy, but another replica may have its own.
func (s *sqlStore) removeManagedFile(ctx context.Context, path string) error {
	gone, _, err := safepath.RemoveExact(path, s.managedRemovalRoots(path)...)
	if err != nil {
		return err
	}
	if gone && !s.subjectFilesUnavailable {
		err = s.withQuery(context.WithoutCancel(ctx), false, func(q sqlExecutor) error {
			_, execErr := q.ExecContext(context.WithoutCancel(ctx), s.dialect.rebind(`DELETE FROM subject_erasure_pending_files WHERE kind = 'managed' AND path = ?`), path)
			return execErr
		})
	}
	return err
}

// RemoveManagedFile removes a file a deleted row of st named, by its exact
// name inside st's directories. Its result describes only the local copy,
// never the global erasure status. A store without managed files removes nothing.
func RemoveManagedFile(ctx context.Context, st any, path string) (bool, error) {
	remover, ok := st.(interface {
		removeManagedFile(context.Context, string) error
	})
	if !ok {
		return false, safepath.ErrNoAllowedRoots
	}
	if err := remover.removeManagedFile(ctx, path); err != nil {
		return false, err
	}
	return true, nil
}
