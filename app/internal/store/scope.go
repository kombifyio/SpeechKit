package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

func normalizedScopePolicy(policy speechstorage.ScopePolicy) speechstorage.ScopePolicy {
	if policy == "" {
		return speechstorage.ScopeOptional
	}
	return policy
}

func effectiveStoreScope(ctx context.Context, defaultScope speechstorage.Scope, policy speechstorage.ScopePolicy) (speechstorage.Scope, error) {
	scope := speechstorage.ScopeFromContext(ctx)
	if scope.Key() == speechstorage.NormalizeScope(speechstorage.Scope{}).Key() && defaultScope.Key() != "" {
		scope = speechstorage.NormalizeScope(defaultScope)
	}
	policy = normalizedScopePolicy(policy)
	if err := policy.Validate(scope); err != nil {
		return speechstorage.Scope{}, err
	}
	return speechstorage.NormalizeScope(scope), nil
}

// lookupScopeID finds an existing storage_scopes row without mutating the
// database. Read paths use this so querying a non-existent or non-visible
// scope returns empty results instead of attempting an INSERT under RLS.
func lookupScopeID(ctx context.Context, q sqlExecutor, dialect sqlDialect, scope speechstorage.Scope) (int64, bool, error) {
	scope = speechstorage.NormalizeScope(scope)
	var id int64
	err := q.QueryRowContext(ctx, dialect.rebind(`SELECT id FROM storage_scopes WHERE scope_key = ?`), scope.Key()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

func ensureSQLiteScopeID(ctx context.Context, q sqlExecutor, scope speechstorage.Scope) (int64, error) {
	scope = speechstorage.NormalizeScope(scope)
	labelsJSON, err := marshalScopeLabels(scope)
	if err != nil {
		return 0, err
	}
	if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO storage_scopes
		(scope_key, install_id, device_id, user_id, tenant_id, labels_json)
		VALUES (?, ?, ?, ?, ?, ?)`,
		scope.Key(), scope.InstallID, scope.DeviceID, scope.UserID, scope.TenantID, labelsJSON,
	); err != nil {
		return 0, err
	}
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT id FROM storage_scopes WHERE scope_key = ?`, scope.Key()).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO store_stats (scope_id) VALUES (?)`, id); err != nil {
		return 0, err
	}
	return id, nil
}

func ensurePostgresScopeID(ctx context.Context, q sqlExecutor, scope speechstorage.Scope) (int64, error) {
	scope = speechstorage.NormalizeScope(scope)
	var id int64
	if err := q.QueryRowContext(ctx, `SELECT id FROM storage_scopes WHERE scope_key = $1`, scope.Key()).Scan(&id); err == nil {
		return id, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	labelsJSON, err := marshalScopeLabels(scope)
	if err != nil {
		return 0, err
	}
	if err := q.QueryRowContext(ctx, `INSERT INTO storage_scopes
		(scope_key, install_id, device_id, user_id, tenant_id, labels_json)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		ON CONFLICT(scope_key) DO UPDATE SET scope_key = EXCLUDED.scope_key
		RETURNING id`,
		scope.Key(), scope.InstallID, scope.DeviceID, scope.UserID, scope.TenantID, labelsJSON,
	).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO store_stats (scope_id) VALUES ($1) ON CONFLICT(scope_id) DO NOTHING`, id); err != nil {
		return 0, err
	}
	return id, nil
}

func marshalScopeLabels(scope speechstorage.Scope) (string, error) {
	if len(scope.Labels) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(scope.Labels)
	if err != nil {
		return "", fmt.Errorf("marshal scope labels: %w", err)
	}
	return string(raw), nil
}

// scopeID resolution now lives on the shared *sqlStore (see sqlstore.go), which
// dispatches to ensureSQLiteScopeID / ensurePostgresScopeID by dialect.
