package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// Compile-time interface guards.
var (
	_ ScopePrivacyStore = (*SQLiteStore)(nil)
	_ ScopePrivacyStore = (*PostgresStore)(nil)
)

// ExportScope returns all user-owned records for the given scope (GDPR Art. 15).
//
// Implementation notes:
//   - Fetches all rows for the scope without pagination (no LIMIT imposed).
//   - Audio file paths are collected from audio_assets and snapshot file paths
//     from the meetings' screen captures so the caller can stream raw bytes
//     alongside the exported JSON if needed.
//   - Read-only; never modifies data.
func (s *sqlStore) ExportScope(ctx context.Context, scope speechstorage.Scope) (*ScopeExport, error) {
	scope = speechstorage.NormalizeScope(scope)
	export := &ScopeExport{
		Scope:              scope,
		Transcriptions:     []Transcription{},
		QuickNotes:         []QuickNote{},
		VoiceAgentSessions: []VoiceAgentSession{},
		RecordingSessions:  []RecordingSession{},
		SnapshotFilePaths:  []string{},
	}
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		set, found, err := s.readScopesForIn(ctx, q, scope)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		export.SharedScopeKeys = sharedScopeKeys(set)

		for _, scopeID := range set.ids {
			part, err := s.listTranscriptionsByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.Transcriptions = append(export.Transcriptions, part...)
		}
		for _, scopeID := range set.ids {
			part, err := s.listQuickNotesByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.QuickNotes = append(export.QuickNotes, part...)
		}
		for _, scopeID := range set.ids {
			part, err := s.listVoiceAgentSessionsByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.VoiceAgentSessions = append(export.VoiceAgentSessions, part...)
		}
		for _, scopeID := range set.ids {
			part, err := s.listRecordingSessionsByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.RecordingSessions = append(export.RecordingSessions, part...)
		}
		// The notes a user typed during a meeting are their own words, so a subject
		// export that shipped only the transcript would be incomplete. The same
		// holds for what was derived from those words: the screen captures, the
		// model's write-ups and the rolling digests. An Art. 15 answer has to be
		// as wide as an Art. 17 erasure, so this mirrors DeleteScope's coverage.
		for i := range export.RecordingSessions {
			session := &export.RecordingSessions[i]
			notes, err := s.loadRecordingSessionNotesIn(ctx, q, session.ID)
			if err != nil {
				return err
			}
			if notes != nil && (strings.TrimSpace(notes.ContentMD) != "" || len(notes.Blocks) > 0) {
				session.Notes = notes
			}
			snapshots, err := s.loadRecordingSessionSnapshotsIn(ctx, q, session.ID)
			if err != nil {
				return err
			}
			if len(snapshots) > 0 {
				session.Snapshots = snapshots
				for _, snapshot := range snapshots {
					if path := strings.TrimSpace(snapshot.Path); path != "" {
						export.SnapshotFilePaths = append(export.SnapshotFilePaths, path)
					}
				}
			}
			if session.WriteUps, err = s.loadRecordingSessionEnhancementsIn(ctx, q, session.ID); err != nil {
				return err
			}
			if session.SummaryBatches, err = s.loadMeetingSummaryBatchesIn(ctx, q, session.ID); err != nil {
				return err
			}
			if session.Imports, err = s.loadRecordingSessionImportsIn(ctx, q, session.ID); err != nil {
				return err
			}
		}
		for _, scopeID := range set.ids {
			part, err := s.listNotebooksByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.Notebooks = append(export.Notebooks, part...)
		}
		for _, scopeID := range set.ids {
			part, err := s.listUserDictionaryEntriesByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.DictionaryEntries = append(export.DictionaryEntries, part...)
		}
		for _, scopeID := range set.ids {
			part, err := s.listAudioAssetPathsByScopeIDIn(ctx, q, scopeID)
			if err != nil {
				return err
			}
			export.AudioAssetPaths = append(export.AudioAssetPaths, part...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return export, nil
}

// DeleteScope removes all user-owned DB rows for the given scope across every
// scoped table and returns a DeleteResult with the total count of deleted rows
// and the distinct audio file paths that were stored under that scope
// (GDPR Art. 17).
//
// Deletion order respects foreign-key constraints:
//  1. Audio and snapshot rows, their file paths returned by the deleting
//     statement itself (DELETE ... RETURNING)
//  2. Link tables (transcription_audio_assets, quick_note_audio_assets)
//  3. audio_assets
//  4. voice_agent_session_turns, voice_agent_session_summary_items
//  5. recording session children: segments, notes, snapshots, write-ups,
//     summary batches, imports, exports, then recording_sessions and the
//     notebook index
//  6. voice_agent_sessions
//  7. transcriptions
//  8. quick_notes
//  9. user_dictionary_entries, customization_{words,replacements,lexicons,rulesets}
//  10. store_stats row (reset to zero counts)
//
// The recording-session children are deleted explicitly rather than left to
// the ON DELETE CASCADE. The cascade is the backstop; naming the tables here
// keeps erasure complete even on a backend or connection where it is not
// enforced, and makes the row count report what was actually removed.
//
// NOTE: Files on disk are NOT deleted here; only DB rows are removed. The
// caller receives AudioFilePaths and SnapshotFilePaths in the returned
// DeleteResult and is responsible for unlinking them.
func (s *sqlStore) DeleteScope(ctx context.Context, scope speechstorage.Scope) (DeleteResult, error) {
	scope = speechstorage.NormalizeScope(scope)
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return DeleteResult{}, err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is harmless

	set, found, err := s.readScopesForIn(ctx, tx, scope)
	if err != nil {
		return DeleteResult{}, err
	}
	if !found {
		return DeleteResult{
			AudioFilePaths:    []string{},
			SnapshotFilePaths: []string{},
		}, nil
	}

	audioPaths, snapshotPaths := []string{}, []string{}
	seen := map[string]bool{}
	total := 0
	for _, scopeID := range set.ids {
		n, err := s.deleteScopeInTx(ctx, tx, scopeID, func(kind scopeFileKind, path string) {
			if strings.TrimSpace(path) == "" || seen[path] {
				return
			}
			seen[path] = true
			if kind == scopeSnapshotFile {
				snapshotPaths = append(snapshotPaths, path)
			} else {
				audioPaths = append(audioPaths, path)
			}
		})
		if err != nil {
			return DeleteResult{}, err
		}
		total += n
	}
	if err := tx.Commit(); err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{
		RowsDeleted:       total,
		AudioFilePaths:    audioPaths,
		SnapshotFilePaths: snapshotPaths,
		SharedScopeKeys:   sharedScopeKeys(set),
	}, nil
}

// scopeFileKind tells which kind of file a deleted scope row named.
type scopeFileKind int

const (
	scopeAudioFile scopeFileKind = iota
	scopeSnapshotFile
)

// deleteScopeInTx deletes every row of one scope inside tx (order in DeleteScope's
// comment) and hands each file path a deleted row named to file, taken from the
// deleting statement itself (DELETE ... RETURNING), so a row inserted after a
// separate read can never be deleted without its path. It returns the number
// of rows deleted.
func (s *sqlStore) deleteScopeInTx(ctx context.Context, tx *sql.Tx, scopeID int64, file func(scopeFileKind, string)) (int, error) {
	total := 0
	// 1. Audio and snapshot rows, returning their paths. The audio link
	// tables go first (foreign keys).
	for _, q := range []string{
		`DELETE FROM transcription_audio_assets
		 WHERE transcription_id IN (SELECT id FROM transcriptions WHERE scope_id = ?)`,
		`DELETE FROM quick_note_audio_assets
		 WHERE quick_note_id IN (SELECT id FROM quick_notes WHERE scope_id = ?)`,
	} {
		res, err := tx.ExecContext(ctx, s.dialect.rebind(q), scopeID)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += int(n)
	}
	for _, r := range []struct {
		kind scopeFileKind
		q    string
	}{
		{scopeAudioFile, `DELETE FROM audio_assets WHERE scope_id = ? RETURNING path`},
		{scopeSnapshotFile, `DELETE FROM recording_session_snapshots
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?) RETURNING path`},
	} {
		paths, err := deleteReturningInTx(ctx, tx, s.dialect.rebind(r.q), scopeID)
		if err != nil {
			return 0, err
		}
		total += len(paths)
		for _, p := range paths {
			file(r.kind, p)
		}
	}

	deletes := []string{
		// 3. Audio asset rows: returned (scopeAudioFile) by deleteScopeInTx.
		// 4. Voice agent children
		`DELETE FROM voice_agent_session_turns
		 WHERE session_id IN (SELECT id FROM voice_agent_sessions WHERE scope_id = ?)`,
		`DELETE FROM voice_agent_session_summary_items
		 WHERE session_id IN (SELECT id FROM voice_agent_sessions WHERE scope_id = ?)`,
		// 5. Long recording children. Named explicitly rather than left to the
		// cascade: a meeting's transcript, the user's own notes, the model's
		// write-ups and the digests derived from all of it are the payload of
		// an erasure request, not an implementation detail.
		`DELETE FROM recording_session_segments
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?)`,
		`DELETE FROM recording_session_notes
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?)`,
		// Snapshots: returned (scopeSnapshotFile) by deleteScopeInTx.
		`DELETE FROM recording_session_enhancements
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?)`,
		`DELETE FROM meeting_summary_batches
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?)`,
		`DELETE FROM recording_session_imports
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?)`,
		`DELETE FROM recording_session_exports
		 WHERE session_id IN (SELECT id FROM recording_sessions WHERE scope_id = ?)`,
		`DELETE FROM recording_sessions WHERE scope_id = ?`,
		// The notebook index: names the user gave and where they sync to.
		`DELETE FROM notebooks WHERE scope_id = ?`,
		// 6–9. Owner tables
		`DELETE FROM voice_agent_sessions WHERE scope_id = ?`,
		`DELETE FROM transcriptions WHERE scope_id = ?`,
		`DELETE FROM quick_notes WHERE scope_id = ?`,
		`DELETE FROM user_dictionary_entries WHERE scope_id = ?`,
		// Words and Replacements are user-authored content, so they belong to
		// the subject as much as a transcript does.
		`DELETE FROM customization_words WHERE scope_id = ?`,
		`DELETE FROM customization_replacements WHERE scope_id = ?`,
		`DELETE FROM customization_lexicons WHERE scope_id = ?`,
		`DELETE FROM customization_rulesets WHERE scope_id = ?`,
	}

	for _, q := range deletes {
		res, err := tx.ExecContext(ctx, s.dialect.rebind(q), scopeID)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += int(n)
	}

	// 9. Reset stats row to zero (keep row so scope re-use is clean)
	if _, err := tx.ExecContext(ctx, s.dialect.rebind(
		`UPDATE store_stats SET
			transcriptions_count    = 0,
			quick_notes_count       = 0,
			total_words             = 0,
			total_audio_duration_ms = 0,
			total_latency_ms        = 0,
			latency_count           = 0
		 WHERE scope_id = ?`), scopeID); err != nil {
		return 0, err
	}
	return total, nil
}

// -- SQLiteStore scoped list helpers --

func (s *sqlStore) listTranscriptionsByScopeIDIn(ctx context.Context, q sqlExecutor, scopeID int64) ([]Transcription, error) {
	rows, err := q.QueryContext(ctx, s.dialect.rebind(
		`SELECT t.id, t.text, t.language, t.provider, COALESCE(t.model, ''), COALESCE(t.duration_ms, 0), t.latency_ms,
			COALESCE(a.path, ''), COALESCE(a.storage_kind, ''), COALESCE(a.mime_type, ''), COALESCE(a.size_bytes, 0), COALESCE(a.duration_ms, 0),
			t.created_at, COALESCE(t.owner_user_id, ''), COALESCE(t.owner_org_id, ''), COALESCE(t.owner_source, ''), COALESCE(t.speaker_json, '')
		 FROM transcriptions t
		 LEFT JOIN audio_assets a ON a.id = (
			SELECT link.audio_asset_id
			FROM transcription_audio_assets link
			JOIN audio_assets asset ON asset.id = link.audio_asset_id
			WHERE link.transcription_id = t.id AND link.role = 'source'
			ORDER BY link.created_at DESC, link.audio_asset_id DESC
			LIMIT 1
		 )
		 WHERE t.scope_id = ?
		 ORDER BY t.created_at DESC, t.id DESC`), scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // deferred rows close, error not actionable

	var results []Transcription
	for rows.Next() {
		var t Transcription
		var audioStorageKind, audioMimeType string
		var audioSizeBytes, audioDurationMs int64
		var speakerJSON string
		if err := rows.Scan(&t.ID, &t.Text, &t.Language, &t.Provider, &t.Model, &t.DurationMs, &t.LatencyMs,
			&t.AudioPath, &audioStorageKind, &audioMimeType, &audioSizeBytes, &audioDurationMs, &t.CreatedAt,
			&t.OwnerUserID, &t.OwnerOrgID, &t.OwnerSource, &speakerJSON); err != nil {
			return nil, err
		}
		if strings.TrimSpace(t.Model) == "" {
			t.Model = s.transcriptionModelHint(t.Provider)
		}
		t.Audio = buildAudioAsset(audioStorageKind, t.AudioPath, audioMimeType, audioSizeBytes, audioDurationMs)
		t.Speakers = unmarshalSpeakerJSON(speakerJSON)
		results = append(results, t)
	}
	if results == nil {
		results = []Transcription{}
	}
	return results, rows.Err()
}

func (s *sqlStore) listQuickNotesByScopeIDIn(ctx context.Context, q sqlExecutor, scopeID int64) ([]QuickNote, error) {
	query := fmt.Sprintf(quickNoteSelectSQL, s.dialect.boolLit(false)) + ` WHERE q.scope_id = ? ORDER BY q.created_at DESC, q.id DESC`
	rows, err := q.QueryContext(ctx, s.dialect.rebind(query), scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // deferred rows close, error not actionable

	var results []QuickNote
	for rows.Next() {
		n, err := s.scanQuickNote(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, n)
	}
	if results == nil {
		results = []QuickNote{}
	}
	return results, rows.Err()
}

func (s *sqlStore) listVoiceAgentSessionsByScopeIDIn(ctx context.Context, q sqlExecutor, scopeID int64) ([]VoiceAgentSession, error) {
	rows, err := q.QueryContext(ctx, s.dialect.rebind( //nolint:rowserrcheck // rows.Err() is checked inside scanVoiceAgentSessionList
		`SELECT id, title, summary, transcript, language, provider_profile_id, runtime_kind, started_at, ended_at, created_at,
			COALESCE(owner_user_id, ''), COALESCE(owner_org_id, ''), COALESCE(owner_source, '')
		 FROM voice_agent_sessions
		 WHERE scope_id = ?
		 ORDER BY created_at DESC, id DESC`), scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // deferred rows close, error not actionable

	sessions, err := scanVoiceAgentSessionList(rows)
	if sessions == nil {
		sessions = []VoiceAgentSession{}
	}
	return sessions, err
}

func (s *sqlStore) listUserDictionaryEntriesByScopeIDIn(ctx context.Context, q sqlExecutor, scopeID int64) ([]UserDictionaryEntry, error) {
	rows, err := q.QueryContext(ctx, s.dialect.rebind(
		`SELECT id, spoken, canonical, language, source, enabled, usage_count, created_at, updated_at
		 FROM user_dictionary_entries
		 WHERE scope_id = ?
		 ORDER BY id ASC`), scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // deferred rows close, error not actionable

	var entries []UserDictionaryEntry
	for rows.Next() {
		var entry UserDictionaryEntry
		var enabled boolValue
		if err := rows.Scan(&entry.ID, &entry.Spoken, &entry.Canonical, &entry.Language, &entry.Source,
			&enabled, &entry.UsageCount, &entry.CreatedAt, &entry.UpdatedAt); err != nil {
			return nil, err
		}
		entry.Enabled = bool(enabled)
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (s *sqlStore) listAudioAssetPathsByScopeIDIn(ctx context.Context, q sqlExecutor, scopeID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, s.dialect.rebind(
		`SELECT path FROM audio_assets
		 WHERE scope_id = ? AND path != ''
		 GROUP BY path
		 ORDER BY MIN(created_at) ASC, path ASC`), scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // deferred rows close, error not actionable

	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if strings.TrimSpace(p) != "" {
			paths = append(paths, p)
		}
	}
	return paths, rows.Err()
}
