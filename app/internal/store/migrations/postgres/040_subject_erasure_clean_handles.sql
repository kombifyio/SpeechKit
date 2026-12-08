-- The subject erasure protocol (replaces the unreleased steps 033, 035, 037,
-- 038 and 039). Executed inside the ledger transaction by
-- subjectErasureProtocolStep, which substitutes __SCHEMA__ with the quoted
-- migration schema and then grants the configured runtime role (and no other
-- role) what the server needs on the erasure's own tables.
--
-- 1. Every INSERT, UPDATE or DELETE statement on a SpeechKit table first takes
--    the shared write lock (statement trigger, before any row of the statement
--    is touched) and must run under READ COMMITTED. A writer that row-locks
--    with SELECT ... FOR UPDATE takes the lock itself first.
-- 2. An erasure takes the same lock exclusively as its first action, bounded
--    by lock_timeout, so it waits for every writer already past rule 1 and no
--    writer holds a row lock it needs; later writers wait for it.
-- 3. A writer's insert or owner change of a row that names an account reads
--    the fence with a fresh READ COMMITTED snapshot and is refused while the
--    account is fenced; a child of a deleted parent fails its foreign key or,
--    for audio_assets, speechkit_audio_asset_owner_exists.
-- 4. Every deletion of a row that names a file records the file, attributed
--    to its account's opaque reference, in subject_erasure_pending_files in
--    the same transaction (a parent records its children first, so a cascade
--    keeps the attribution). The record is dropped only once the file is gone,
--    so an erasure always sees a file another deletion left on disk. A
--    wake-word clip (<org>/<user>/<id>.wav) is recorded by its handle
--    hex(sha256("<org>/<user>")) + "/<id>.wav" (speechkit_file_handle, equal
--    to store.FileHandle, cleaning included): no account or organisation id
--    is kept, and the remover looks only in the one directory whose path has
--    that hash.
--
-- The functions are SECURITY DEFINER (owned by the migration role), run with
-- search_path pg_catalog, pg_temp, name every table with its schema, and no
-- role may call them directly: triggers fire them without EXECUTE.
SET LOCAL lock_timeout = '2000ms';
SET LOCAL statement_timeout = '60000ms';

-- store.FileHandle in SQL: separators "/" or "\", empty and "." directory
-- segments dropped, a ".." segment or a missing/"."/".." name gives
-- 'unclean:' || hex(sha256(path)), which the remover refuses.
CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_file_handle(raw TEXT) RETURNS TEXT
LANGUAGE plpgsql IMMUTABLE SET search_path = pg_catalog, pg_temp AS $handle$
DECLARE
    p TEXT := replace(raw, chr(92), '/');
    name TEXT;
    d TEXT;
BEGIN
    IF position('/' IN p) = 0 THEN
        IF p IN ('.', '..') THEN
            RETURN 'unclean:' || encode(sha256(convert_to(p, 'UTF8')), 'hex');
        END IF;
        RETURN p;
    END IF;
    name := regexp_replace(p, '^.*/', '');
    d := regexp_replace('/' || regexp_replace(p, '/[^/]*$', '') || '/', '/+', '/', 'g');
    d := regexp_replace(d, '/(\./)+', '/', 'g');
    d := btrim(d, '/');
    IF d ~ '(^|/)\.\.(/|$)' OR name IN ('', '.', '..') THEN
        RETURN 'unclean:' || encode(sha256(convert_to(p, 'UTF8')), 'hex');
    END IF;
    IF d = '' THEN
        RETURN name;
    END IF;
    RETURN encode(sha256(convert_to(d, 'UTF8')), 'hex') || '/' || name;
END
$handle$;

CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_write_lock() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $lock$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'speechkit: writes require READ COMMITTED (subject erasure protocol)' USING ERRCODE = '25001';
    END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('speechkit-subject-erasure', 0));
    RETURN NULL;
END
$lock$;

CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_subject_erasure_fence() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $fence$
DECLARE
    subj TEXT := to_jsonb(NEW) ->> TG_ARGV[0];
BEGIN
    IF subj IS NULL OR subj = '' THEN
        RETURN NEW;
    END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'speechkit: writes require READ COMMITTED (subject erasure protocol)' USING ERRCODE = '25001';
    END IF;
    IF EXISTS (SELECT 1 FROM __SCHEMA__.subject_erasure_fences WHERE subject = subj) THEN
        RAISE EXCEPTION 'speechkit: subject erasure in progress' USING ERRCODE = '55006';
    END IF;
    RETURN NEW;
END
$fence$;

CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_audio_asset_owner_exists() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $owner$
BEGIN
    IF NEW.owner_kind = 'transcription' THEN
        PERFORM 1 FROM __SCHEMA__.transcriptions WHERE id = NEW.owner_id;
    ELSIF NEW.owner_kind = 'quick_note' THEN
        PERFORM 1 FROM __SCHEMA__.quick_notes WHERE id = NEW.owner_id;
    ELSE
        RETURN NEW;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'speechkit: audio asset owner does not exist' USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END
$owner$;

-- Rule 4. TG_ARGV: none. The account of each deleted row: its own owner
-- column, else its parent's owner, else the per-user scope's user. The
-- reference is SubjectReference: sr1_ + base64url(sha256("kombify:subject:v1:" + account)).
CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_record_deleted_file() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $record$
DECLARE
    subj TEXT;
    file_kind TEXT := 'managed';
    file_path TEXT;
BEGIN
    IF TG_TABLE_NAME = 'wakeword_activations' THEN
        subj := OLD.owner_user_id;
        file_kind := 'wakeword';
        file_path := __SCHEMA__.speechkit_file_handle(OLD.audio_path);
    ELSIF TG_TABLE_NAME = 'audio_assets' THEN
        file_path := OLD.path;
        subj := COALESCE(
            NULLIF((SELECT t.owner_user_id FROM __SCHEMA__.transcriptions t WHERE OLD.owner_kind = 'transcription' AND t.id = OLD.owner_id), ''),
            NULLIF((SELECT s.user_id FROM __SCHEMA__.storage_scopes s WHERE s.id = OLD.scope_id), ''));
    ELSIF TG_TABLE_NAME = 'recording_session_snapshots' THEN
        file_path := OLD.path;
        subj := (SELECT COALESCE(NULLIF(r.owner_user_id, ''), NULLIF(s.user_id, ''))
                 FROM __SCHEMA__.recording_sessions r LEFT JOIN __SCHEMA__.storage_scopes s ON s.id = r.scope_id
                 WHERE r.id = OLD.session_id);
    ELSE
        RETURN OLD;
    END IF;
    IF subj IS NULL OR subj = '' OR file_path IS NULL OR file_path = '' THEN
        RETURN OLD;
    END IF;
    INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
    VALUES ('sr1_' || translate(rtrim(encode(sha256(convert_to('kombify:subject:v1:' || subj, 'UTF8')), 'base64'), '='), '+/', '-_'),
            file_kind, file_path, extract(epoch FROM now())::bigint)
    ON CONFLICT DO NOTHING;
    RETURN OLD;
END
$record$;

-- A parent records its children's files before they go (a cascade, or rows a
-- later statement deletes, would otherwise lose the parent's account).
CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_record_child_files() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $children$
DECLARE
    subj TEXT;
    ref TEXT;
BEGIN
    IF TG_TABLE_NAME = 'quick_notes' THEN
        subj := NULLIF((SELECT s.user_id FROM __SCHEMA__.storage_scopes s WHERE s.id = OLD.scope_id), '');
    ELSIF TG_TABLE_NAME = 'storage_scopes' THEN
        subj := NULLIF(OLD.user_id, '');
    ELSE
        subj := COALESCE(NULLIF(OLD.owner_user_id, ''),
                         NULLIF((SELECT s.user_id FROM __SCHEMA__.storage_scopes s WHERE s.id = OLD.scope_id), ''));
    END IF;
    IF subj IS NULL THEN
        RETURN OLD;
    END IF;
    ref := 'sr1_' || translate(rtrim(encode(sha256(convert_to('kombify:subject:v1:' || subj, 'UTF8')), 'base64'), '='), '+/', '-_');
    IF TG_TABLE_NAME = 'transcriptions' THEN
        INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
        SELECT ref, 'managed', a.path, extract(epoch FROM now())::bigint FROM __SCHEMA__.audio_assets a
        WHERE a.owner_kind = 'transcription' AND a.owner_id = OLD.id AND a.path <> ''
        ON CONFLICT DO NOTHING;
    ELSIF TG_TABLE_NAME = 'quick_notes' THEN
        INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
        SELECT ref, 'managed', a.path, extract(epoch FROM now())::bigint FROM __SCHEMA__.audio_assets a
        WHERE a.owner_kind = 'quick_note' AND a.owner_id = OLD.id AND a.path <> ''
        ON CONFLICT DO NOTHING;
    ELSIF TG_TABLE_NAME = 'recording_sessions' THEN
        INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
        SELECT ref, 'managed', p.path, extract(epoch FROM now())::bigint FROM __SCHEMA__.recording_session_snapshots p
        WHERE p.session_id = OLD.id AND p.path <> ''
        ON CONFLICT DO NOTHING;
    ELSIF TG_TABLE_NAME = 'storage_scopes' THEN
        -- A scope's rows go with it (some by cascade): its files keep the
        -- scope user's attribution.
        INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
        SELECT ref, 'managed', a.path, extract(epoch FROM now())::bigint FROM __SCHEMA__.audio_assets a
        WHERE a.scope_id = OLD.id AND a.path <> ''
        ON CONFLICT DO NOTHING;
        INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
        SELECT ref, 'managed', p.path, extract(epoch FROM now())::bigint
        FROM __SCHEMA__.recording_session_snapshots p JOIN __SCHEMA__.recording_sessions r ON r.id = p.session_id
        WHERE r.scope_id = OLD.id AND p.path <> ''
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN OLD;
END
$children$;

REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_file_handle(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_write_lock() FROM PUBLIC;
REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_subject_erasure_fence() FROM PUBLIC;
REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_audio_asset_owner_exists() FROM PUBLIC;
REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_record_deleted_file() FROM PUBLIC;
REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_record_child_files() FROM PUBLIC;

DO $install$
DECLARE
    t TEXT;
    c TEXT;
BEGIN
    -- Rule 1 on every table but the migration ledger and the erasure's own.
    FOR t IN
        SELECT tablename FROM pg_catalog.pg_tables
        WHERE schemaname = current_schema()
          AND tablename NOT IN ('schema_migrations', 'schema_migration_operations',
                                'subject_erasure_pending_files', 'subject_erasure_fences')
    LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS %I ON %I.%I', t || '_subject_write_lock', current_schema(), t);
        EXECUTE format('CREATE TRIGGER %I BEFORE INSERT OR UPDATE OR DELETE ON %I.%I FOR EACH STATEMENT EXECUTE FUNCTION %I.speechkit_write_lock()',
                       t || '_subject_write_lock', current_schema(), t, current_schema());
    END LOOP;
    -- Rule 3 on every table that names an account.
    FOR t, c IN
        SELECT col.table_name, col.column_name FROM information_schema.columns col
        JOIN pg_catalog.pg_tables p ON p.tablename = col.table_name AND p.schemaname = col.table_schema
        WHERE col.table_schema = current_schema() AND col.column_name IN ('owner_user_id', 'user_id')
    LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS %I ON %I.%I', t || '_subject_erasure_fence', current_schema(), t);
        EXECUTE format('CREATE TRIGGER %I BEFORE INSERT OR UPDATE OF %I ON %I.%I FOR EACH ROW EXECUTE FUNCTION %I.speechkit_subject_erasure_fence(%L)',
                       t || '_subject_erasure_fence', c, current_schema(), t, current_schema(), c);
    END LOOP;
END
$install$;

DROP TRIGGER IF EXISTS audio_assets_owner_exists ON __SCHEMA__.audio_assets;
CREATE TRIGGER audio_assets_owner_exists BEFORE INSERT OR UPDATE OF owner_kind, owner_id ON __SCHEMA__.audio_assets
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_audio_asset_owner_exists();

DROP TRIGGER IF EXISTS wakeword_activations_record_deleted_file ON __SCHEMA__.wakeword_activations;
CREATE TRIGGER wakeword_activations_record_deleted_file AFTER DELETE ON __SCHEMA__.wakeword_activations
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_deleted_file();
DROP TRIGGER IF EXISTS audio_assets_record_deleted_file ON __SCHEMA__.audio_assets;
CREATE TRIGGER audio_assets_record_deleted_file AFTER DELETE ON __SCHEMA__.audio_assets
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_deleted_file();
DROP TRIGGER IF EXISTS recording_session_snapshots_record_deleted_file ON __SCHEMA__.recording_session_snapshots;
CREATE TRIGGER recording_session_snapshots_record_deleted_file AFTER DELETE ON __SCHEMA__.recording_session_snapshots
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_deleted_file();
DROP TRIGGER IF EXISTS transcriptions_record_child_files ON __SCHEMA__.transcriptions;
CREATE TRIGGER transcriptions_record_child_files BEFORE DELETE ON __SCHEMA__.transcriptions
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_child_files();
DROP TRIGGER IF EXISTS quick_notes_record_child_files ON __SCHEMA__.quick_notes;
CREATE TRIGGER quick_notes_record_child_files BEFORE DELETE ON __SCHEMA__.quick_notes
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_child_files();
DROP TRIGGER IF EXISTS recording_sessions_record_child_files ON __SCHEMA__.recording_sessions;
CREATE TRIGGER recording_sessions_record_child_files BEFORE DELETE ON __SCHEMA__.recording_sessions
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_child_files();
DROP TRIGGER IF EXISTS storage_scopes_record_child_files ON __SCHEMA__.storage_scopes;
CREATE TRIGGER storage_scopes_record_child_files BEFORE DELETE ON __SCHEMA__.storage_scopes
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_record_child_files();

-- Records an earlier step kept as a wake-word path with its directory become
-- handles (a record that already is a scoped or unclean handle, or a bare
-- file name, stays). Runs once: Postgres steps are recorded in the ledger.
INSERT INTO __SCHEMA__.subject_erasure_pending_files (subject_ref, kind, path, created_at)
SELECT subject_ref, kind, __SCHEMA__.speechkit_file_handle(path), created_at
FROM __SCHEMA__.subject_erasure_pending_files
WHERE kind = 'wakeword' AND replace(path, chr(92), '/') LIKE '%/%'
  AND path !~ '^[0-9a-f]{64}/[^/\\]+$' AND path NOT LIKE 'unclean:%'
ON CONFLICT DO NOTHING;
DELETE FROM __SCHEMA__.subject_erasure_pending_files
WHERE kind = 'wakeword' AND replace(path, chr(92), '/') LIKE '%/%'
  AND path !~ '^[0-9a-f]{64}/[^/\\]+$' AND path NOT LIKE 'unclean:%';
