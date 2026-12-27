package store

import (
	"context"
	"fmt"
	"strings"

	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// ── User dictionary ──────────────────────────────────────────────────────────

func (s *sqlStore) ReplaceUserDictionaryEntries(ctx context.Context, language string, entries []UserDictionaryEntry) error {
	language = normalizeDictionaryLanguage(language)
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: begin tx: %w", s.dialect.name, err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is harmless

	scopes, err := s.scopesIn(ctx, tx)
	if err != nil {
		return fmt.Errorf("%s: resolve scope: %w", s.dialect.name, err)
	}
	inDict, dictArgs := scopes.where("scope_id")
	if _, err = tx.ExecContext(ctx,
		s.dialect.rebind(`DELETE FROM user_dictionary_entries WHERE `+inDict+` AND language = ? AND source = ?`),
		append(append([]any{}, dictArgs...), language, userDictionarySettingsSource)...,
	); err != nil {
		return fmt.Errorf("clear user dictionary entries: %w", err)
	}

	stmt, err := tx.PrepareContext(ctx, s.dialect.rebind(fmt.Sprintf(
		`INSERT INTO user_dictionary_entries (scope_id, spoken, canonical, language, source, enabled)
		 VALUES (?, ?, ?, ?, ?, %s)
		 ON CONFLICT(scope_id, spoken, canonical, language, source)
		 DO UPDATE SET enabled = %s, updated_at = %s`,
		s.dialect.boolLit(true), s.dialect.boolLit(true), s.dialect.now())),
	)
	if err != nil {
		return fmt.Errorf("prepare user dictionary insert: %w", err)
	}
	defer stmt.Close() //nolint:errcheck // statement close during transaction cleanup

	for _, entry := range entries {
		entry, ok := normalizeUserDictionaryEntry(entry, language)
		if !ok {
			continue
		}
		if _, err = stmt.ExecContext(ctx, scopes.own, entry.Spoken, entry.Canonical, entry.Language, entry.Source); err != nil {
			return fmt.Errorf("insert user dictionary entry: %w", err)
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit user dictionary entries: %w", err)
	}
	if err := s.replaceDictionaryCustomizationProjection(ctx, language, entries); err != nil {
		return fmt.Errorf("sync customization projection: %w", err)
	}
	return nil
}

func (s *sqlStore) ListUserDictionaryEntries(ctx context.Context, language string) ([]UserDictionaryEntry, error) {
	projected, projectionErr := s.listProjectedUserDictionaryEntries(ctx, language)
	if projectionErr == nil && len(projected) > 0 {
		return projected, nil
	}
	if projectionErr != nil && !isMissingCustomizationTable(projectionErr) {
		return nil, projectionErr
	}

	entries := make([]UserDictionaryEntry, 0)
	language = normalizeDictionaryLanguage(language)
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		if s.isUserOnlyDictionaryRead(ctx) && strings.TrimSpace(speechstorage.ScopeFromContext(ctx).UserID) == "" {
			return nil
		}
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		inScope, scopeArgs := scopes.where("scope_id")
		rows, err := q.QueryContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`SELECT id, spoken, canonical, language, source, enabled, usage_count, created_at, updated_at
			 FROM user_dictionary_entries
			 WHERE `+inScope+` AND enabled = %s AND (? = '' OR language = ? OR language = '')
			 ORDER BY id ASC`, s.dialect.boolLit(true))),
			append(append([]any{}, scopeArgs...), language, language)...,
		)
		if err != nil {
			return err
		}
		defer rows.Close() //nolint:errcheck // deferred rows close, error not actionable

		for rows.Next() {
			var entry UserDictionaryEntry
			var enabled boolValue
			if err := rows.Scan(
				&entry.ID, &entry.Spoken, &entry.Canonical, &entry.Language, &entry.Source,
				&enabled, &entry.UsageCount, &entry.CreatedAt, &entry.UpdatedAt,
			); err != nil {
				return err
			}
			entry.Enabled = bool(enabled)
			entries = append(entries, entry)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *sqlStore) RecordUserDictionaryUsage(ctx context.Context, canonical, language string) error {
	canonical = strings.TrimSpace(canonical)
	language = normalizeDictionaryLanguage(language)
	if canonical == "" {
		return nil
	}
	if err := s.withQuery(ctx, false, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return fmt.Errorf("%s: resolve scope: %w", s.dialect.name, err)
		}
		if !found {
			return nil
		}
		inScope, scopeArgs := scopes.where("scope_id")
		if _, err = q.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`UPDATE user_dictionary_entries
			 SET usage_count = usage_count + 1, updated_at = %s
			 WHERE `+inScope+` AND enabled = %s AND lower(canonical) = lower(?) AND (? = '' OR language = ? OR language = '')`,
			s.dialect.now(), s.dialect.boolLit(true))),
			append(append([]any{}, scopeArgs...), canonical, language, language)...,
		); err != nil {
			return fmt.Errorf("record user dictionary usage: %w", err)
		}
		if _, err = q.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`UPDATE customization_replacements
			 SET usage_count = usage_count + 1, updated_at = %s
			 WHERE `+inScope+` AND enabled = %s AND lower(output_text) = lower(?) AND (? = '' OR language = ? OR language = '') AND stage = 'post_stt'`,
			s.dialect.now(), s.dialect.boolLit(true))),
			append(append([]any{}, scopeArgs...), canonical, language, language)...,
		); err != nil && !isMissingCustomizationTable(err) {
			return fmt.Errorf("record customization replacement usage: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.RecordWordUsage(ctx, canonical, language); err != nil && !isMissingCustomizationTable(err) {
		return fmt.Errorf("record customization word usage: %w", err)
	}
	return nil
}
