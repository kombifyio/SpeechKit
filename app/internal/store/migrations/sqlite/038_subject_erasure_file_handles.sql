-- Wake-word clips (<org>/<user>/<id>.wav) are recorded by their handle
-- (speechkit_file_handle = store.FileHandle), so no account or organisation id
-- is kept. SQLite steps replay on every open: this one only (re)creates
-- triggers and changes no data (record conversion is the run-once step 039),
-- inside one transaction (sqliteTxMigration) so the trigger is never absent. A
-- deleted storage scope records its files with the scope user's attribution
-- before its rows go. Both SQL functions are registered by the app on every
-- connection (store/sqlite_functions.go); another program that opens this
-- database without them cannot delete these rows.
DROP TRIGGER IF EXISTS wakeword_activations_record_deleted_file;
CREATE TRIGGER wakeword_activations_record_deleted_file AFTER DELETE ON wakeword_activations
WHEN OLD.owner_user_id <> '' AND OLD.audio_path <> ''
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    VALUES (speechkit_subject_ref(OLD.owner_user_id), 'wakeword', speechkit_file_handle(OLD.audio_path), CAST(strftime('%s', 'now') AS INTEGER));
END;

CREATE TRIGGER IF NOT EXISTS storage_scopes_record_child_files BEFORE DELETE ON storage_scopes
WHEN OLD.user_id <> ''
BEGIN
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(OLD.user_id), 'managed', a.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM audio_assets a WHERE a.scope_id = OLD.id AND a.path <> '';
    INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
    SELECT speechkit_subject_ref(OLD.user_id), 'managed', p.path, CAST(strftime('%s', 'now') AS INTEGER)
    FROM recording_session_snapshots p JOIN recording_sessions r ON r.id = p.session_id
    WHERE r.scope_id = OLD.id AND p.path <> '';
END;
