package store

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// installIDPattern is what an install id must look like to name a folder:
// letters, digits and dashes only, so it can never step out of the parent.
var installIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// applyInstallScope prepares a store whose database is shared with other
// installs (StoreConfig.InstallScoped). New audio and snapshots go to a
// folder of this install's own below the usual ones, which stay readable for
// rows written before. The orphan sweeps scan only the install's folder, so
// a file another install left in the shared folder is never treated as an
// orphan of this one.
func (s *sqlStore) applyInstallScope(cfg StoreConfig) error {
	if !cfg.InstallScoped {
		return nil
	}
	installID := strings.TrimSpace(s.defaultScope.InstallID)
	if installID == speechstorage.LocalInstallID || !installIDPattern.MatchString(installID) {
		return fmt.Errorf("install-scoped store needs a default scope with its own install id")
	}
	s.installScoped = true
	s.legacyFileRoots = []string{s.audioDir, s.snapshotDir}
	folder := "install-" + installID
	s.audioDir = filepath.Join(s.audioDir, folder)
	s.snapshotDir = filepath.Join(s.snapshotDir, folder)
	// The install folder is this process's alone, even when the database is
	// a shared Postgres. The parent folder is not swept.
	s.sweepOrphanAudio = true
	return nil
}

// legacySharedScope is the scope every desktop on a shared database wrote
// to before each install had a scope of its own. An install-scoped store
// still reads, changes, exports, erases and retains those rows. New rows go
// to the install's own scope. Nothing moves them automatically: adopting
// them would hide them from every other desktop that still shares the
// database.
var legacySharedScope = speechstorage.Scope{InstallID: speechstorage.LocalInstallID}

// scopeSet is the scope a request writes new rows to (own) and every scope
// whose rows it reads and changes (ids, own first).
type scopeSet struct {
	own int64
	ids []int64
}

// where returns the condition that limits column to the set's scopes, with
// its arguments. One id stays "column = ?", so a store that is not
// install-scoped keeps the queries it had.
func (ss scopeSet) where(column string) (string, []any) {
	args := make([]any, len(ss.ids))
	for i, id := range ss.ids {
		args[i] = id
	}
	if len(args) == 1 {
		return column + " = ?", args
	}
	return column + " IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ") + ")", args
}

// scopes resolves the scopes of a request: the scope its context names, or
// the store's default scope.
func (s *sqlStore) scopes(ctx context.Context) (scopeSet, error) {
	return s.scopesIn(ctx, s.db)
}

func (s *sqlStore) scopesIn(ctx context.Context, q sqlExecutor) (scopeSet, error) {
	scope, err := effectiveStoreScope(ctx, s.defaultScope, s.scopePolicy)
	if err != nil {
		return scopeSet{}, err
	}
	return s.scopesForIn(ctx, q, scope)
}

// readScopesIn looks up existing scopes for read-only queries without
// creating a missing storage_scopes row. Returns found=false when no matching
// scope exists (or none is visible under RLS).
func (s *sqlStore) readScopesIn(ctx context.Context, q sqlExecutor) (scopeSet, bool, error) {
	scope, err := effectiveStoreScope(ctx, s.defaultScope, s.scopePolicy)
	if err != nil {
		return scopeSet{}, false, err
	}
	return s.readScopesForIn(ctx, q, scope)
}

func (s *sqlStore) readScopesForIn(ctx context.Context, q sqlExecutor, scope speechstorage.Scope) (scopeSet, bool, error) {
	id, ok, err := s.lookupScopeIDForScopeIn(ctx, q, scope)
	if err != nil {
		return scopeSet{}, false, err
	}
	set := scopeSet{}
	if ok {
		set.own = id
		set.ids = append(set.ids, id)
	}
	if s.installScoped && speechstorage.NormalizeScope(scope).Key() == speechstorage.NormalizeScope(s.defaultScope).Key() {
		legacy, legacyOK, err := s.lookupScopeIDForScopeIn(ctx, q, legacySharedScope)
		if err != nil {
			return scopeSet{}, false, fmt.Errorf("resolve legacy shared scope: %w", err)
		}
		if legacyOK && (!ok || legacy != id) {
			set.ids = append(set.ids, legacy)
		}
	}
	return set, len(set.ids) > 0, nil
}

// scopesFor resolves scope and, when it is an install-scoped store's own
// scope, adds the legacy shared scope. A request that names any other scope
// never reaches the legacy rows.
func (s *sqlStore) scopesFor(ctx context.Context, scope speechstorage.Scope) (scopeSet, error) {
	return s.scopesForIn(ctx, s.db, scope)
}

func (s *sqlStore) scopesForIn(ctx context.Context, q sqlExecutor, scope speechstorage.Scope) (scopeSet, error) {
	id, err := s.scopeIDForScopeIn(ctx, q, scope)
	if err != nil {
		return scopeSet{}, err
	}
	set := scopeSet{own: id, ids: []int64{id}}
	if !s.installScoped || speechstorage.NormalizeScope(scope).Key() != speechstorage.NormalizeScope(s.defaultScope).Key() {
		return set, nil
	}
	legacy, err := s.scopeIDForScopeIn(ctx, q, legacySharedScope)
	if err != nil {
		return scopeSet{}, fmt.Errorf("resolve legacy shared scope: %w", err)
	}
	if legacy != id {
		set.ids = append(set.ids, legacy)
	}
	return set, nil
}

// sharedScopeKeys names the scopes of set besides its own.
func sharedScopeKeys(set scopeSet) []string {
	if len(set.ids) < 2 {
		return nil
	}
	return []string{legacySharedScope.Key()}
}

// scopedArgs returns args followed by the scope arguments.
func scopedArgs(scope []any, args ...any) []any {
	return append(args, scope...)
}

// DefaultScope is the scope new rows are written to.
func (s *sqlStore) DefaultScope() speechstorage.Scope {
	return s.defaultScope
}

// installScopeSQL is the " AND <column> …" fragment that limits a maintenance
// statement to this install and the legacy shared scope. It is empty when
// the store owns the whole database. On error the caller must skip the step
// rather than run it unscoped.
func (s *sqlStore) installScopeSQL(ctx context.Context, column string) (string, []any, error) {
	if !s.installScoped {
		return "", nil, nil
	}
	set, err := s.scopesFor(ctx, s.defaultScope)
	if err != nil {
		return "", nil, fmt.Errorf("resolve install scope: %w", err)
	}
	where, args := set.where(column)
	return " AND " + where, args, nil
}

// ownScopeSQL is installScopeSQL limited to the install's own rows. Stale
// session recovery uses it so one desktop does not finish another install's
// live session. It is empty when the store owns the whole database.
func (s *sqlStore) ownScopeSQL(ctx context.Context, column string) (string, []any, error) {
	return s.ownScopeSQLIn(ctx, s.db, column)
}

func (s *sqlStore) ownScopeSQLIn(ctx context.Context, q sqlExecutor, column string) (string, []any, error) {
	if !s.installScoped {
		return "", nil, nil
	}
	id, err := s.scopeIDForScopeIn(ctx, q, s.defaultScope)
	if err != nil {
		return "", nil, fmt.Errorf("resolve install scope: %w", err)
	}
	return " AND " + column + " = ?", []any{id}, nil
}

// refreshScopeStats recomputes the store_stats row of every scope in set.
// Under runtime-role Postgres forced RLS, scope_id = 1 is the read-only
// install:local sentinel (unowned), so runtime transactions skip mutating its
// shared aggregate row.
func (s *sqlStore) refreshScopeStats(ctx context.Context, db execContexter, set scopeSet) error {
	for _, id := range set.ids {
		if s.supportsDBContext() && id == 1 {
			continue
		}
		if err := refreshStoreStats(ctx, db, s.dialect, id); err != nil {
			return err
		}
	}
	return nil
}
