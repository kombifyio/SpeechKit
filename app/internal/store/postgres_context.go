package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

const (
	// DBContextTokenSetting is the transaction-local PostgreSQL setting that
	// carries the signed database context token verified by
	// kombify_ctx.verified_context().
	DBContextTokenSetting = "kombify.ctx_token" // #nosec G101 -- setting name, not a credential.

	maxDBContextTokenLen = 4096
	minDBContextKeyLen   = 32
)

var (
	// ErrMissingDBContext reports a Postgres runtime-role query executed
	// without a signed verified-identity database context token.
	ErrMissingDBContext = errors.New("store: verified database context token required")

	// ErrDBContextRejected reports that PostgreSQL's kombify_ctx.verified_context()
	// rejected the presented database context token (forged, expired, wrong
	// audience, unknown key, or malformed).
	ErrDBContextRejected = errors.New("store: database rejected verified context token")

	// ErrDBContextMismatch reports that the verified database context claims
	// differ from the request's authenticated owner or storage scope.
	ErrDBContextMismatch = errors.New("store: database context differs from request identity")

	dbContextKeyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// IsDBContextError reports whether err is a verified database context failure
// (missing required context, rejected/expired/malformed token, or identity
// mismatch). Handlers must never silently swallow these errors.
func IsDBContextError(err error) bool {
	return errors.Is(err, ErrMissingDBContext) ||
		errors.Is(err, ErrDBContextRejected) ||
		errors.Is(err, ErrDBContextMismatch)
}

// VerifiedDBContext holds the identity claims PostgreSQL verified from the
// signed context token for the active transaction.
type VerifiedDBContext struct {
	Subject string
	OrgID   string
}

// DBContextStats reports observed verified, absent, and rejected database
// context bindings on a PostgresStore. Used during Phase 2 rollout to confirm
// 100% of hosted requests carry a verified database context token before
// applying forced RLS (Phase 3) and enabling PostgresEnforceDBContext.
type DBContextStats struct {
	Verified int64
	Absent   int64
	Rejected int64
}

// DBContextStats returns a snapshot of database context binding counters.
func (s *PostgresStore) DBContextStats() DBContextStats {
	return DBContextStats{
		Verified: s.dbContextVerified.Load(),
		Absent:   s.dbContextAbsent.Load(),
		Rejected: s.dbContextRejected.Load(),
	}
}

type dbContextTokenKey struct{}

type dbContextTokenState struct {
	token     string
	malformed bool
}

// WithDBContextToken returns a child of ctx carrying the signed database
// context token. The store never signs tokens; PostgreSQL verifies the token's
// HMAC, expiry, and audience inside each transaction. An oversized token is
// marked malformed so it always fails closed.
func WithDBContextToken(ctx context.Context, token string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return ctx
	}
	if len(token) > maxDBContextTokenLen {
		return context.WithValue(ctx, dbContextTokenKey{}, dbContextTokenState{malformed: true})
	}
	return context.WithValue(ctx, dbContextTokenKey{}, dbContextTokenState{token: token})
}

// WithMalformedDBContextToken marks ctx as having carried a present-but-invalid
// database context header (such as duplicate, empty, or oversized headers).
// Runtime-role Postgres stores always fail closed on a malformed context token,
// even during Phase 1/2 rollout when absent tokens are still permitted.
func WithMalformedDBContextToken(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, dbContextTokenKey{}, dbContextTokenState{malformed: true})
}

// DBContextTokenFromContext returns the signed database context token stored
// in ctx, or "".
func DBContextTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	state, _ := ctx.Value(dbContextTokenKey{}).(dbContextTokenState)
	if state.malformed {
		return ""
	}
	return state.token
}

// DBContextTokenMalformed reports whether ctx recorded a present-but-malformed
// database context header.
func DBContextTokenMalformed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	state, _ := ctx.Value(dbContextTokenKey{}).(dbContextTokenState)
	return state.malformed
}

// sqlExecutor is satisfied by both *sql.DB and *sql.Tx so shared sqlStore
// helpers can execute identically on SQLite, system-role Postgres, and
// verified-context runtime-role Postgres transactions.
type sqlExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *sqlStore) supportsDBContext() bool {
	return s.dialect.isPostgres() && s.postgresRuntimeRole && !s.postgresSystemRole
}

func (s *sqlStore) shouldBindDBContext(ctx context.Context) bool {
	if !s.supportsDBContext() {
		return false
	}
	return s.postgresEnforceDBContext || DBContextTokenFromContext(ctx) != "" || DBContextTokenMalformed(ctx)
}

func (s *sqlStore) recordAbsentDBContext(ctx context.Context) {
	n := s.dbContextAbsent.Add(1)
	if n == 1 || n%1000 == 0 {
		slog.WarnContext(ctx, "store: runtime-role postgres query without signed database context token",
			"absent_count", n,
			"enforce_db_context", s.postgresEnforceDBContext)
	}
}

// beginTx opens a database transaction and, for runtime-role Postgres stores,
// binds and verifies the request's signed context token whenever present (or
// always when PostgresEnforceDBContext is enabled). Present invalid, forged,
// expired, wrong-audience, or identity-mismatched tokens always fail closed.
func (s *sqlStore) beginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if s.supportsDBContext() {
		if DBContextTokenMalformed(ctx) {
			s.dbContextRejected.Add(1)
			return nil, ErrDBContextRejected
		}
		if DBContextTokenFromContext(ctx) == "" {
			s.recordAbsentDBContext(ctx)
			if s.postgresEnforceDBContext {
				s.dbContextRejected.Add(1)
				return nil, ErrMissingDBContext
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if s.supportsDBContext() && DBContextTokenFromContext(ctx) != "" {
		if _, err := applyPostgresDBContext(ctx, tx); err != nil {
			s.dbContextRejected.Add(1)
			_ = tx.Rollback()
			return nil, err
		}
		s.dbContextVerified.Add(1)
	}
	return tx, nil
}

// withTx runs fn inside a transaction (with verified DB context on runtime-role
// Postgres when present or enforced) and commits when fn returns nil.
func (s *sqlStore) withTx(ctx context.Context, opts *sql.TxOptions, fn func(tx *sql.Tx) error) error {
	tx, err := s.beginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// withQuery executes fn against a transaction carrying the verified DB context
// on runtime-role Postgres when a context token is present or enforced, or
// directly against s.db otherwise.
func (s *sqlStore) withQuery(ctx context.Context, readOnly bool, fn func(q sqlExecutor) error) error {
	if !s.supportsDBContext() {
		return fn(s.db)
	}
	if DBContextTokenMalformed(ctx) {
		s.dbContextRejected.Add(1)
		return ErrDBContextRejected
	}
	if DBContextTokenFromContext(ctx) == "" {
		s.recordAbsentDBContext(ctx)
		if s.postgresEnforceDBContext {
			s.dbContextRejected.Add(1)
			return ErrMissingDBContext
		}
		return fn(s.db)
	}
	var opts *sql.TxOptions
	if readOnly {
		opts = &sql.TxOptions{ReadOnly: true}
	}
	return s.withTx(ctx, opts, func(tx *sql.Tx) error {
		return fn(tx)
	})
}

func applyPostgresDBContext(ctx context.Context, tx *sql.Tx) (VerifiedDBContext, error) {
	token := DBContextTokenFromContext(ctx)
	if token == "" {
		return VerifiedDBContext{}, ErrMissingDBContext
	}
	if len(token) > maxDBContextTokenLen {
		return VerifiedDBContext{}, ErrDBContextRejected
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('`+DBContextTokenSetting+`', $1, true)`, token); err != nil {
		return VerifiedDBContext{}, fmt.Errorf("store: set %s: %w", DBContextTokenSetting, err)
	}
	var subject, orgID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT subject, org_id FROM kombify_ctx.verified_context()`).Scan(&subject, &orgID); err != nil {
		return VerifiedDBContext{}, fmt.Errorf("store: verify database context: %w", err)
	}
	if !subject.Valid || subject.String == "" {
		return VerifiedDBContext{}, ErrDBContextRejected
	}
	verified := VerifiedDBContext{Subject: subject.String, OrgID: orgID.String}
	if err := matchContextIdentity(ctx, verified); err != nil {
		return VerifiedDBContext{}, err
	}
	return verified, nil
}

func isPersonalOrgAlias(org, subject string) bool {
	return org == "" || org == "default" || org == "usr:"+subject
}

func sameOrgOrPersonal(candidate, verifiedOrg, subject string) bool {
	if candidate == verifiedOrg {
		return true
	}
	return isPersonalOrgAlias(candidate, subject) && isPersonalOrgAlias(verifiedOrg, subject)
}

func matchContextIdentity(ctx context.Context, verified VerifiedDBContext) error {
	if owner, ok := RecordOwnerFromContext(ctx); ok {
		if owner.UserID != "" && owner.UserID != verified.Subject {
			return ErrDBContextMismatch
		}
		if owner.OrgID != "" && !sameOrgOrPersonal(owner.OrgID, verified.OrgID, verified.Subject) {
			return ErrDBContextMismatch
		}
	}
	scope := speechstorage.ScopeFromContext(ctx)
	if scope.UserID != "" && scope.UserID != verified.Subject {
		return ErrDBContextMismatch
	}
	if scope.TenantID != "" && !sameOrgOrPersonal(scope.TenantID, verified.OrgID, verified.Subject) {
		return ErrDBContextMismatch
	}
	return nil
}

// RegisterPostgresContextKey stores an issuer HMAC signing key in
// kombify_ctx.keys. Call only from governed provisioning or tests using the
// migration (schema owner) connection; runtime serving code never calls this
// and never holds a signing key.
func RegisterPostgresContextKey(ctx context.Context, ownerDB *sql.DB, keyID string, secret []byte, notBefore, notAfter time.Time, audiences []string) error {
	if !dbContextKeyIDPattern.MatchString(keyID) {
		return fmt.Errorf("store: context key id %q is invalid", keyID)
	}
	if len(secret) < minDBContextKeyLen {
		return fmt.Errorf("store: context key secret must be at least %d bytes", minDBContextKeyLen)
	}
	if len(audiences) == 0 {
		return errors.New("store: context key requires at least one audience role")
	}
	for _, aud := range audiences {
		if strings.TrimSpace(aud) == "" {
			return errors.New("store: context key audience must not be empty")
		}
	}
	if notBefore.IsZero() {
		notBefore = time.Now().UTC()
	}
	var expiry any
	if !notAfter.IsZero() {
		expiry = notAfter.UTC()
	}
	res, err := ownerDB.ExecContext(ctx, `
		INSERT INTO kombify_ctx.keys (key_id, secret, not_before, not_after, audiences)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (key_id) DO UPDATE
		SET not_after = EXCLUDED.not_after
		WHERE kombify_ctx.keys.secret = EXCLUDED.secret
		  AND kombify_ctx.keys.audiences IS NOT DISTINCT FROM EXCLUDED.audiences`,
		keyID, secret, notBefore.UTC(), expiry, audiences)
	if err != nil {
		return fmt.Errorf("store: register context key %s: %w", keyID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("store: context key %s already exists with a different secret or audience", keyID)
	}
	return nil
}
