-- kombify:contract objects=voice_execution_attempts,voice_execution_keys,voice_execution_pending
-- The voice execution journal under subject rights. Executed inside the
-- ledger transaction by schemaQualifiedStep, which substitutes __SCHEMA__
-- with the quoted migration schema.
--
-- 1. Every journal row (attempts, keys, pending) carries subject_ref, the
--    account's opaque reference (store.SubjectReference), set by trigger from
--    owner_user_id on insert and never changed by an update.
-- 2. The separately authenticated subject-rights principal
--    (session_user speechkit_subject_rights) sees only the rows of the
--    reference it sets in speechkit.subject_ref, through its own policies;
--    the runtime owner policies now exclude it, so it can never act as an
--    owner. It may only pseudonymise: replace owner_user_id with subject_ref
--    and clear owner_org_id on a finalized attempt and on keys, and rewrite
--    that attempt's document in the same statement (the participant rebuilds
--    it from an allowlist of pseudonymous fields; the trigger refuses a
--    document that is not a JSON object, carries an identity-bearing field
--    or has a string value equal to the account or organisation id).
--    A pseudonymised row (owner_user_id = subject_ref) is immutable for
--    everyone, so the step is irreversible; the row keeps attempt_id and its
--    keys, which go on refusing a replay.
-- 3. voice_execution_pending is FORCE RLS: the runtime keeps reading across
--    owners, the subject-rights principal reads only its reference's rows.
-- 4. The rows stay under the subject erasure write-lock protocol
--    (postgres:040 installed its statement triggers on these tables).
--
-- The principal's privileges are granted by the database custody lane
-- (speechkit/docs/development/voice-turn-receipt-custody.md); this step only
-- revokes PUBLIC from its functions, which triggers fire without EXECUTE.
SET LOCAL lock_timeout = '2000ms';
SET LOCAL statement_timeout = '60000ms';

CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_subject_ref(account TEXT) RETURNS TEXT
LANGUAGE sql IMMUTABLE STRICT SET search_path = pg_catalog, pg_temp AS $ref$
    SELECT 'sr1_' || translate(rtrim(encode(sha256(convert_to('kombify:subject:v1:' || account, 'UTF8')), 'base64'), '='), '+/', '-_')
$ref$;

CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_voice_journal_subject() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $journal$
DECLARE
    rewritten jsonb;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF session_user = 'speechkit_subject_rights' THEN
            RAISE EXCEPTION 'speechkit: the subject-rights principal never inserts journal rows' USING ERRCODE = '42501';
        END IF;
        NEW.subject_ref := __SCHEMA__.speechkit_subject_ref(NEW.owner_user_id);
        RETURN NEW;
    END IF;
    IF OLD.owner_user_id = OLD.subject_ref THEN
        RAISE EXCEPTION 'speechkit: a pseudonymised voice journal row is immutable' USING ERRCODE = '42501';
    END IF;
    IF session_user = 'speechkit_subject_rights' THEN
        IF NEW.owner_user_id IS DISTINCT FROM OLD.subject_ref
           OR NEW.owner_org_id IS DISTINCT FROM ''
           OR (TG_TABLE_NAME = 'voice_execution_attempts' AND to_jsonb(OLD) ->> 'phase' <> 'finalized')
           OR TG_TABLE_NAME = 'voice_execution_pending' THEN
            RAISE EXCEPTION 'speechkit: the subject-rights principal only pseudonymises settled journal rows' USING ERRCODE = '42501';
        END IF;
        -- Backstop for the participant's allowlist, on the decoded document
        -- (so JSON escapes hide nothing and keys, numbers and syntax match
        -- nothing): it is an object, carries none of the journal's
        -- identity-bearing fields at any depth (the admission identity, the
        -- ticket, the executor receipt, the session configuration, the bound
        -- object, receipt tokens and the provider session), and no string value equals
        -- the account or organisation id.
        IF TG_TABLE_NAME = 'voice_execution_attempts' THEN
            rewritten := convert_from(NEW.document, 'UTF8')::jsonb;
            IF jsonb_typeof(rewritten) IS DISTINCT FROM 'object'
               OR jsonb_path_exists(rewritten,
                   '$.** ? (@.type() == "object").keyvalue() ? (@.key like_regex "^(Identity|UserID|OrgID|DeviceID|Ticket|ReceiptBody|Configuration|ObjectID|ReceiptToken|AISessionID)$")')
               OR jsonb_path_exists(rewritten,
                   '$.** ? (@.type() == "string" && (@ == $user || @ == $org))',
                   jsonb_build_object('user', OLD.owner_user_id, 'org', NULLIF(OLD.owner_org_id, ''))) THEN
                RAISE EXCEPTION 'speechkit: a pseudonymised voice journal document still names the account' USING ERRCODE = '42501';
            END IF;
        END IF;
    ELSIF NEW.owner_user_id IS DISTINCT FROM OLD.owner_user_id OR NEW.owner_org_id IS DISTINCT FROM OLD.owner_org_id THEN
        RAISE EXCEPTION 'speechkit: a voice journal row keeps its owner' USING ERRCODE = '42501';
    END IF;
    NEW.subject_ref := OLD.subject_ref;
    RETURN NEW;
END
$journal$;

REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_subject_ref(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_voice_journal_subject() FROM PUBLIC;

ALTER TABLE __SCHEMA__.voice_execution_attempts ADD COLUMN subject_ref TEXT;
ALTER TABLE __SCHEMA__.voice_execution_keys ADD COLUMN subject_ref TEXT;
ALTER TABLE __SCHEMA__.voice_execution_pending ADD COLUMN subject_ref TEXT;

-- FORCE RLS would hide every row from the owning migration role; lift it for
-- the backfill only, inside this transaction.
ALTER TABLE __SCHEMA__.voice_execution_attempts NO FORCE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.voice_execution_keys NO FORCE ROW LEVEL SECURITY;
UPDATE __SCHEMA__.voice_execution_attempts SET subject_ref = __SCHEMA__.speechkit_subject_ref(owner_user_id);
UPDATE __SCHEMA__.voice_execution_keys SET subject_ref = __SCHEMA__.speechkit_subject_ref(owner_user_id);
UPDATE __SCHEMA__.voice_execution_pending SET subject_ref = __SCHEMA__.speechkit_subject_ref(owner_user_id);
ALTER TABLE __SCHEMA__.voice_execution_attempts FORCE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.voice_execution_keys FORCE ROW LEVEL SECURITY;

ALTER TABLE __SCHEMA__.voice_execution_attempts ALTER COLUMN subject_ref SET NOT NULL;
ALTER TABLE __SCHEMA__.voice_execution_keys ALTER COLUMN subject_ref SET NOT NULL;
ALTER TABLE __SCHEMA__.voice_execution_pending ALTER COLUMN subject_ref SET NOT NULL;
CREATE INDEX voice_execution_attempts_subject_ref ON __SCHEMA__.voice_execution_attempts (subject_ref);
CREATE INDEX voice_execution_keys_subject_ref ON __SCHEMA__.voice_execution_keys (subject_ref);
CREATE INDEX voice_execution_pending_subject_ref ON __SCHEMA__.voice_execution_pending (subject_ref);

CREATE TRIGGER voice_execution_attempts_subject BEFORE INSERT OR UPDATE ON __SCHEMA__.voice_execution_attempts
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_voice_journal_subject();
CREATE TRIGGER voice_execution_keys_subject BEFORE INSERT OR UPDATE ON __SCHEMA__.voice_execution_keys
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_voice_journal_subject();
CREATE TRIGGER voice_execution_pending_subject BEFORE INSERT OR UPDATE ON __SCHEMA__.voice_execution_pending
    FOR EACH ROW EXECUTE FUNCTION __SCHEMA__.speechkit_voice_journal_subject();

ALTER POLICY voice_execution_attempt_owner ON __SCHEMA__.voice_execution_attempts
    USING (session_user <> 'speechkit_subject_rights'
       AND owner_user_id = current_setting('speechkit.execution_user_id', true)
       AND owner_org_id = current_setting('speechkit.execution_org_id', true))
    WITH CHECK (session_user <> 'speechkit_subject_rights'
       AND owner_user_id = current_setting('speechkit.execution_user_id', true)
       AND owner_org_id = current_setting('speechkit.execution_org_id', true));
ALTER POLICY voice_execution_key_owner ON __SCHEMA__.voice_execution_keys
    USING (session_user <> 'speechkit_subject_rights'
       AND owner_user_id = current_setting('speechkit.execution_user_id', true)
       AND owner_org_id = current_setting('speechkit.execution_org_id', true))
    WITH CHECK (session_user <> 'speechkit_subject_rights'
       AND owner_user_id = current_setting('speechkit.execution_user_id', true)
       AND owner_org_id = current_setting('speechkit.execution_org_id', true));

CREATE POLICY voice_execution_attempt_subject_read ON __SCHEMA__.voice_execution_attempts FOR SELECT
    USING (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true));
CREATE POLICY voice_execution_attempt_subject_pseudonymise ON __SCHEMA__.voice_execution_attempts FOR UPDATE
    USING (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true))
    WITH CHECK (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true));
CREATE POLICY voice_execution_key_subject_read ON __SCHEMA__.voice_execution_keys FOR SELECT
    USING (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true));
CREATE POLICY voice_execution_key_subject_pseudonymise ON __SCHEMA__.voice_execution_keys FOR UPDATE
    USING (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true))
    WITH CHECK (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true));

ALTER TABLE __SCHEMA__.voice_execution_pending ENABLE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.voice_execution_pending FORCE ROW LEVEL SECURITY;
CREATE POLICY voice_execution_pending_runtime ON __SCHEMA__.voice_execution_pending
    USING (session_user <> 'speechkit_subject_rights')
    WITH CHECK (session_user <> 'speechkit_subject_rights');
CREATE POLICY voice_execution_pending_subject_read ON __SCHEMA__.voice_execution_pending FOR SELECT
    USING (session_user = 'speechkit_subject_rights' AND subject_ref = current_setting('speechkit.subject_ref', true));
