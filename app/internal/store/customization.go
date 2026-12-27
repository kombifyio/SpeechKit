package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
)

func (s *sqlStore) ReplaceWords(ctx context.Context, language string, words []speechcustomize.Word) error {
	return s.ReplaceWordsWithOptions(ctx, CustomizationReplaceOpts{Language: language, Source: userDictionarySettingsSource}, words)
}

func (s *sqlStore) ReplaceWordsWithOptions(ctx context.Context, opts CustomizationReplaceOpts, words []speechcustomize.Word) error {
	language := normalizeDictionaryLanguage(opts.Language)
	source := normalizeCustomizationSource(opts.Source)
	return s.withTx(ctx, nil, func(tx *sql.Tx) error {
		scopes, err := s.scopesIn(ctx, tx)
		if err != nil {
			return fmt.Errorf("%s: resolve scope: %w", s.dialect.name, err)
		}
		return s.replaceWordsTx(ctx, tx, scopes, language, source, words)
	})
}

func (s *sqlStore) ReplaceVocabularyWithOptions(ctx context.Context, opts CustomizationReplaceOpts, words []speechcustomize.Word, extras []speechcustomize.Replacement) error {
	language := normalizeDictionaryLanguage(opts.Language)
	source := normalizeCustomizationSource(opts.Source)
	merged, replacements := speechcustomize.MaterializeVocabulary(words, extras)
	return s.withTx(ctx, nil, func(tx *sql.Tx) error {
		scopes, err := s.scopesIn(ctx, tx)
		if err != nil {
			return fmt.Errorf("%s: resolve scope: %w", s.dialect.name, err)
		}
		if err := s.replaceWordsTx(ctx, tx, scopes, language, source, merged); err != nil {
			return err
		}
		return s.replaceReplacementsTx(ctx, tx, scopes, language, source, replacements)
	})
}

func (s *sqlStore) replaceWordsTx(ctx context.Context, tx *sql.Tx, scopes scopeSet, language, source string, words []speechcustomize.Word) error {
	inWords, wordArgs := scopes.where("scope_id")
	if _, err := tx.ExecContext(ctx,
		s.dialect.rebind(`DELETE FROM customization_words WHERE `+inWords+` AND language = ? AND source = ?`),
		append(append([]any{}, wordArgs...), language, source)...,
	); err != nil {
		return fmt.Errorf("clear customization words: %w", err)
	}

	stmt, err := tx.PrepareContext(ctx, s.dialect.rebind(fmt.Sprintf(
		`INSERT INTO customization_words
		 (scope_id, id, term, sounds_like_json, language, weight, tags_json, source, enabled)
		 VALUES (?, ?, ?, ?%s, ?, ?, ?%s, ?, ?)
		 ON CONFLICT(scope_id, id)
		 DO UPDATE SET term = excluded.term, sounds_like_json = excluded.sounds_like_json, language = excluded.language,
			weight = excluded.weight, tags_json = excluded.tags_json, source = excluded.source,
			enabled = excluded.enabled, updated_at = %s`,
		s.dialect.jsonbInsert(), s.dialect.jsonbInsert(), s.dialect.now(),
	)))
	if err != nil {
		return fmt.Errorf("prepare customization word insert: %w", err)
	}
	defer stmt.Close() //nolint:errcheck // statement close during transaction cleanup is not actionable

	words = speechcustomize.MergeWords(words)
	for _, word := range words {
		word.Language = normalizeDictionaryLanguage(firstNonEmpty(word.Language, language))
		word.Source = normalizeCustomizationSource(firstNonEmpty(word.Source, source))
		word = speechcustomize.WithDefaultsWord(word)
		if err := speechcustomize.ValidateWord(word); err != nil {
			return err
		}
		soundsLike, err := jsonList(word.SoundsLike)
		if err != nil {
			return err
		}
		tags, err := jsonList(word.Tags)
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx, scopes.own, word.ID, word.Term, soundsLike, word.Language, word.Weight, tags, word.Source, word.Enabled); err != nil {
			return fmt.Errorf("insert customization word: %w", err)
		}
	}
	return nil
}

func (s *sqlStore) ListWords(ctx context.Context, opts CustomizationListOpts) ([]speechcustomize.Word, error) {
	words := make([]speechcustomize.Word, 0)
	language := normalizeDictionaryLanguage(opts.Language)
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		inScope, scopeArgs := scopes.where("scope_id")
		query := fmt.Sprintf(`SELECT id, term, %s, language, weight, %s, source, enabled, usage_count, created_at, updated_at
			FROM customization_words
			WHERE `+inScope+` AND (? = '' OR language = ? OR language = '')`,
			s.dialect.jsonbText("sounds_like_json"), s.dialect.jsonbText("tags_json"))
		args := append(append([]any{}, scopeArgs...), language, language)
		if !opts.IncludeDisabled {
			query += fmt.Sprintf(" AND enabled = %s", s.dialect.boolLit(true))
		}
		if strings.TrimSpace(opts.Source) != "" {
			query += " AND source = ?"
			args = append(args, strings.TrimSpace(strings.ToLower(opts.Source)))
		}
		query += " ORDER BY term ASC, id ASC"
		rows, err := q.QueryContext(ctx, s.dialect.rebind(query), args...)
		if err != nil {
			return err
		}
		defer rows.Close() //nolint:errcheck // rows.Err below reports iteration failures; close error is not actionable

		for rows.Next() {
			var word speechcustomize.Word
			var soundsLikeRaw, tagsRaw string
			var enabled boolValue
			if err := rows.Scan(&word.ID, &word.Term, &soundsLikeRaw, &word.Language, &word.Weight, &tagsRaw, &word.Source, &enabled, &word.UsageCount, &word.CreatedAt, &word.UpdatedAt); err != nil {
				return err
			}
			word.Enabled = bool(enabled)
			word.SoundsLike = unmarshalStringList(soundsLikeRaw)
			word.Tags = unmarshalStringList(tagsRaw)
			words = append(words, word)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return speechcustomize.MergeWords(words), nil
}

func (s *sqlStore) RecordWordUsage(ctx context.Context, term, language string) error {
	term = strings.TrimSpace(term)
	language = normalizeDictionaryLanguage(language)
	if term == "" {
		return nil
	}
	return s.withQuery(ctx, false, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return fmt.Errorf("%s: resolve scope: %w", s.dialect.name, err)
		}
		if !found {
			return nil
		}
		inScope, scopeArgs := scopes.where("scope_id")
		_, err = q.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`UPDATE customization_words
			 SET usage_count = usage_count + 1, updated_at = %s
			 WHERE `+inScope+` AND enabled = %s AND lower(term) = lower(?) AND (? = '' OR language = ? OR language = '')`,
			s.dialect.now(), s.dialect.boolLit(true))),
			append(append([]any{}, scopeArgs...), term, language, language)...,
		)
		return err
	})
}

func (s *sqlStore) replaceNamedCustomization(ctx context.Context, table string, opts CustomizationReplaceOpts, insert func(context.Context, *sql.Tx, int64, string, string) error) error {
	language := normalizeDictionaryLanguage(opts.Language)
	source := normalizeCustomizationSource(opts.Source)
	return s.withTx(ctx, nil, func(tx *sql.Tx) error {
		scopes, err := s.scopesIn(ctx, tx)
		if err != nil {
			return err
		}
		inScope, scopeArgs := scopes.where("scope_id")
		if _, err := tx.ExecContext(ctx,
			s.dialect.rebind(fmt.Sprintf("DELETE FROM %s WHERE "+inScope+" AND language = ? AND source = ?", table)),
			append(append([]any{}, scopeArgs...), language, source)...,
		); err != nil {
			return err
		}
		return insert(ctx, tx, scopes.own, language, source)
	})
}

func (s *sqlStore) queryNamedCustomization(ctx context.Context, table, idsColumn string, opts CustomizationListOpts, scan func(*sql.Rows) error) error {
	language := normalizeDictionaryLanguage(opts.Language)
	return s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		inScope, scopeArgs := scopes.where("scope_id")
		query := fmt.Sprintf(`SELECT id, name, description, language, %s, %s, source, enabled, created_at, updated_at
			FROM %s WHERE `+inScope+` AND (? = '' OR language = ? OR language = '')`,
			s.dialect.jsonbText(idsColumn), s.dialect.jsonbText("tags_json"), table)
		args := append(append([]any{}, scopeArgs...), language, language)
		if !opts.IncludeDisabled {
			query += fmt.Sprintf(" AND enabled = %s", s.dialect.boolLit(true))
		}
		query += " ORDER BY name ASC, id ASC"
		rows, err := q.QueryContext(ctx, s.dialect.rebind(query), args...)
		if err != nil {
			return err
		}
		defer rows.Close() //nolint:errcheck // rows.Err below reports iteration failures; close error is not actionable
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	})
}
