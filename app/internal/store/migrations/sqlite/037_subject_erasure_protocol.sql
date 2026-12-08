-- Completes the subject erasure protocol on SQLite (see postgres 037):
-- owner indexes for the erasure's deletes, the audio owner check on owner
-- changes too, and every deletion of a row that names a file records the file,
-- attributed to its account's opaque reference, in subject_erasure_pending_files
-- in the same transaction (a parent records its children first). The record is
-- dropped only once the file is gone. speechkit_subject_ref is SubjectReference,
-- registered by the store on every connection.
CREATE INDEX IF NOT EXISTS idx_transcriptions_owner_user ON transcriptions(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_recording_sessions_owner_user ON recording_sessions(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_voice_agent_sessions_owner_user ON voice_agent_sessions(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_storage_scopes_user ON storage_scopes(user_id);
CREATE INDEX IF NOT EXISTS idx_subject_erasure_pending_files_path ON subject_erasure_pending_files(path);

CREATE TRIGGER IF NOT EXISTS audio_assets_owner_exists_update BEFORE UPDATE OF owner_kind, owner_id ON audio_assets
WHEN (NEW.owner_kind = 'transcription' AND NOT EXISTS (SELECT 1 FROM transcriptions WHERE id = NEW.owner_id))
  OR (NEW.owner_kind = 'quick_note' AND NOT EXISTS (SELECT 1 FROM quick_notes WHERE id = NEW.owner_id))
BEGIN SELECT RAISE(ABORT, 'speechkit: audio asset owner does not exist'); END;

CREATE TRIGGER IF NOT EXISTS wakeword_activations_record_deleted_file AFTER DELETE ON wakeword_activations
WHEN OLD.owner_user_id <> '' AND OLD.audio_path <> ''
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    VALUES (speechkit_subject_ref(OLD.owner_user_id), 'wakeword', OLD.audio_path, CAST(strftime('%s', 'now') AS INTEGER));
END;

CREATE TRIGGER IF NOT EXISTS audio_assets_record_deleted_file AFTER DELETE ON audio_assets
WHEN OLD.path <> ''
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(subj), 'managed', OLD.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM (SELECT COALESCE(
        NULLIF((SELECT t.owner_user_id FROM transcriptions t WHERE OLD.owner_kind = 'transcription' AND t.id = OLD.owner_id), ''),
        NULLIF((SELECT s.user_id FROM storage_scopes s WHERE s.id = OLD.scope_id), '')) AS subj)
    WHERE subj IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS recording_session_snapshots_record_deleted_file AFTER DELETE ON recording_session_snapshots
WHEN OLD.path <> ''
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(subj), 'managed', OLD.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM (SELECT (SELECT COALESCE(NULLIF(r.owner_user_id, ''), NULLIF(s.user_id, ''))
                  FROM recording_sessions r LEFT JOIN storage_scopes s ON s.id = r.scope_id
                  WHERE r.id = OLD.session_id) AS subj)
    WHERE subj IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS transcriptions_record_child_files BEFORE DELETE ON transcriptions
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(subj), 'managed', a.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM (SELECT COALESCE(NULLIF(OLD.owner_user_id, ''),
                          NULLIF((SELECT s.user_id FROM storage_scopes s WHERE s.id = OLD.scope_id), '')) AS subj) owner
    JOIN audio_assets a ON a.owner_kind = 'transcription' AND a.owner_id = OLD.id AND a.path <> ''
    WHERE owner.subj IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS quick_notes_record_child_files BEFORE DELETE ON quick_notes
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(subj), 'managed', a.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM (SELECT NULLIF((SELECT s.user_id FROM storage_scopes s WHERE s.id = OLD.scope_id), '') AS subj) owner
    JOIN audio_assets a ON a.owner_kind = 'quick_note' AND a.owner_id = OLD.id AND a.path <> ''
    WHERE owner.subj IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS recording_sessions_record_child_files BEFORE DELETE ON recording_sessions
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(subj), 'managed', p.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM (SELECT COALESCE(NULLIF(OLD.owner_user_id, ''),
                          NULLIF((SELECT s.user_id FROM storage_scopes s WHERE s.id = OLD.scope_id), '')) AS subj) owner
    JOIN recording_session_snapshots p ON p.session_id = OLD.id AND p.path <> ''
    WHERE owner.subj IS NOT NULL;
END;
