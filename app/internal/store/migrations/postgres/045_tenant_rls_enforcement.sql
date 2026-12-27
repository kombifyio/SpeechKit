-- kombify:contract objects=storage_scopes,store_stats,transcriptions,quick_notes,audio_assets,user_dictionary_entries,voice_agent_sessions,notebooks,customization_words,customization_replacements,customization_lexicons,customization_rulesets,wakeword_activations,recording_sessions,transcription_audio_assets,quick_note_audio_assets,voice_agent_session_turns,voice_agent_session_summary_items,recording_session_segments,recording_session_notes,recording_session_enhancements,meeting_summary_batches,recording_session_snapshots,recording_session_imports,recording_session_exports,subject_erasure_pending_files,subject_erasure_fences
-- Phase 3 contract migration: enforce verified kombify_ctx ENABLE + FORCE ROW
-- LEVEL SECURITY across all 25 SpeechKit tenant tables and both erasure
-- protocol tables (CONSTITUTION rule 14 / MULTI-TENANT-SECURITY-STANDARD).
--
-- Prerequisites (D-2026-11-02-01):
--   - Phase 1 (043_kombify_ctx_v1 + context-binding binary) and Phase 2
--     (044_edge_nonces_function_acl + Gateway DB_CONTEXT_ISSUERS_JSON +
--     sk-schema context-key + SPEECHKIT_SYSTEM_POSTGRES_DSN isolated
--     subject-rights/retention wiring) MUST be live with /healthz
--     db_context.absent == 0 before applying this migration.
--   - tenantRLSEnforcementStep enforces in-DB H2 readiness (at least one active
--     unexpired key in kombify_ctx.keys covering every live 'runtime' role in
--     kombify_ctx.role_class joined with pg_roles and any configured runtime
--     role) while keeping self-hosted single-role Postgres safe via owner
--     class = 'system' registration.
--
-- Invariants:
--   1. Every policy reads verified identity solely via scalar-subquery
--      InitPlans (SELECT kombify_ctx.subject()), (SELECT kombify_ctx.org_id()),
--      and (SELECT kombify_ctx.is_system_role()) with NULL-subject guards.
--      Zero direct current_setting() reads and zero widening session flags.
--   2. Upfront LOCK TABLE ... IN ACCESS EXCLUSIVE MODE NOWAIT acquires locks in
--      deterministic parent-before-child FK-canonical order across all 27
--      covered tables so contention fails fast without holding partial locks.
--   3. PUBLIC is revoked strictly on the 27 covered tenant and erasure tables.
--      The 4 voice journal/receipt tables (030/031/041), 9 non-tenant global/
--      metadata tables, and kombify_ctx.* remain completely untouched.
--   4. speechkit_app holds zero direct privileges on subject_erasure_fences
--      (revoked by tenantRLSEnforcementStep and grantPostgresRuntimeRole); the
--      SELECT policy permits only the active subject's own fence so the
--      SECURITY DEFINER fence trigger still blocks writes during erasure.
SET LOCAL lock_timeout = '2000ms';
SET LOCAL statement_timeout = '60000ms';

-- Acquire all 27 table locks upfront in deterministic parent-before-child
-- FK-canonical order so contention fails fast without partial lock retention.
LOCK TABLE
    __SCHEMA__.storage_scopes,
    __SCHEMA__.store_stats,
    __SCHEMA__.transcriptions,
    __SCHEMA__.quick_notes,
    __SCHEMA__.audio_assets,
    __SCHEMA__.user_dictionary_entries,
    __SCHEMA__.voice_agent_sessions,
    __SCHEMA__.notebooks,
    __SCHEMA__.customization_words,
    __SCHEMA__.customization_replacements,
    __SCHEMA__.customization_lexicons,
    __SCHEMA__.customization_rulesets,
    __SCHEMA__.wakeword_activations,
    __SCHEMA__.recording_sessions,
    __SCHEMA__.transcription_audio_assets,
    __SCHEMA__.quick_note_audio_assets,
    __SCHEMA__.voice_agent_session_turns,
    __SCHEMA__.voice_agent_session_summary_items,
    __SCHEMA__.recording_session_segments,
    __SCHEMA__.recording_session_notes,
    __SCHEMA__.recording_session_enhancements,
    __SCHEMA__.meeting_summary_batches,
    __SCHEMA__.recording_session_snapshots,
    __SCHEMA__.recording_session_imports,
    __SCHEMA__.recording_session_exports,
    __SCHEMA__.subject_erasure_pending_files,
    __SCHEMA__.subject_erasure_fences
IN ACCESS EXCLUSIVE MODE NOWAIT;

-- Revoke PUBLIC strictly on the 27 covered tenant and erasure tables, leaving
-- the 4 voice journal/receipt tables and 9 non-tenant tables untouched.
DO $revoke_public$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'storage_scopes',
        'store_stats',
        'transcriptions',
        'quick_notes',
        'audio_assets',
        'user_dictionary_entries',
        'voice_agent_sessions',
        'notebooks',
        'customization_words',
        'customization_replacements',
        'customization_lexicons',
        'customization_rulesets',
        'wakeword_activations',
        'recording_sessions',
        'transcription_audio_assets',
        'quick_note_audio_assets',
        'voice_agent_session_turns',
        'voice_agent_session_summary_items',
        'recording_session_segments',
        'recording_session_notes',
        'recording_session_enhancements',
        'meeting_summary_batches',
        'recording_session_snapshots',
        'recording_session_imports',
        'recording_session_exports',
        'subject_erasure_pending_files',
        'subject_erasure_fences'
    ]
    LOOP
        EXECUTE format('REVOKE ALL ON TABLE %I.%I FROM PUBLIC', current_schema(), t);
    END LOOP;
END
$revoke_public$;

-- 1. Root scope table: storage_scopes
-- Runtime roles may SELECT:
--   (a) the read-only install:local bootstrap sentinel,
--   (b) the unkeyed shared builtin/app customization catalog scopes,
--   (c) the caller's verified Auth0 org scope (left(tenant_id, 4) = 'org_'),
--   (d) the caller's own user scope (personal or matching org).
-- INSERT, UPDATE, and DELETE remain strictly own-user or system role.
ALTER TABLE __SCHEMA__.storage_scopes ENABLE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.storage_scopes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS storage_scopes_tenant_read ON __SCHEMA__.storage_scopes;
DROP POLICY IF EXISTS storage_scopes_tenant_write ON __SCHEMA__.storage_scopes;
DROP POLICY IF EXISTS storage_scopes_tenant_update ON __SCHEMA__.storage_scopes;
DROP POLICY IF EXISTS storage_scopes_tenant_delete ON __SCHEMA__.storage_scopes;
CREATE POLICY storage_scopes_tenant_read ON __SCHEMA__.storage_scopes FOR SELECT
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND (
                (
                    scope_key = 'install:local'
                    AND user_id = ''
                    AND tenant_id = ''
                    AND device_id = ''
                    AND labels_json = '{}'::jsonb
                )
                OR (
                    user_id = ''
                    AND tenant_id = ''
                    AND device_id = ''
                    AND install_id = 'local'
                    AND scope_key IN (
                        'install:local|label:customization_key=default|label:customization_scope=builtin',
                        'install:local|label:customization_key=default|label:customization_scope=app'
                    )
                    AND labels_json IN (
                        '{"customization_scope":"builtin","customization_key":"default"}'::jsonb,
                        '{"customization_scope":"app","customization_key":"default"}'::jsonb
                    )
                )
                OR (
                    user_id = ''
                    AND device_id = ''
                    AND install_id = 'local'
                    AND labels_json = '{}'::jsonb
                    AND left(tenant_id, 4) = 'org_'
                    AND tenant_id = (SELECT kombify_ctx.org_id())
                )
                OR (
                    user_id = (SELECT kombify_ctx.subject())
                    AND (
                        (
                            tenant_id IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                            AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                        )
                        OR (
                            COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                            AND tenant_id = (SELECT kombify_ctx.org_id())
                        )
                    )
                )
            )
        )
    );
CREATE POLICY storage_scopes_tenant_write ON __SCHEMA__.storage_scopes FOR INSERT
    WITH CHECK (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND user_id = (SELECT kombify_ctx.subject())
            AND (
                (
                    tenant_id IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                )
                OR (
                    COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND tenant_id = (SELECT kombify_ctx.org_id())
                )
            )
        )
    );
CREATE POLICY storage_scopes_tenant_update ON __SCHEMA__.storage_scopes FOR UPDATE
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND user_id = (SELECT kombify_ctx.subject())
            AND (
                (
                    tenant_id IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                )
                OR (
                    COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND tenant_id = (SELECT kombify_ctx.org_id())
                )
            )
        )
    )
    WITH CHECK (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND user_id = (SELECT kombify_ctx.subject())
            AND (
                (
                    tenant_id IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                )
                OR (
                    COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND tenant_id = (SELECT kombify_ctx.org_id())
                )
            )
        )
    );
CREATE POLICY storage_scopes_tenant_delete ON __SCHEMA__.storage_scopes FOR DELETE
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND user_id = (SELECT kombify_ctx.subject())
            AND (
                (
                    tenant_id IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                )
                OR (
                    COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND tenant_id = (SELECT kombify_ctx.org_id())
                )
            )
        )
    );

-- 2. Dual-keyed owner+scope tables: transcriptions, voice_agent_sessions, recording_sessions
DO $owned$
DECLARE
    t TEXT;
    pred TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['transcriptions', 'voice_agent_sessions', 'recording_sessions']
    LOOP
        EXECUTE format('ALTER TABLE %I.%I ENABLE ROW LEVEL SECURITY', current_schema(), t);
        EXECUTE format('ALTER TABLE %I.%I FORCE ROW LEVEL SECURITY', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_rls', current_schema(), t);
        pred := format(
            $p$(SELECT kombify_ctx.is_system_role())
            OR (
                (SELECT kombify_ctx.subject()) IS NOT NULL
                AND (
                    (
                        owner_user_id <> ''
                        AND owner_user_id = (SELECT kombify_ctx.subject())
                        AND (
                            (
                                owner_org_id IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                                AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                            )
                            OR (
                                COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                                AND owner_org_id = (SELECT kombify_ctx.org_id())
                            )
                        )
                    )
                    OR (
                        owner_user_id = ''
                        AND (
                            owner_org_id = ''
                            OR (
                                owner_org_id IN ('default', 'usr:' || (SELECT kombify_ctx.subject()))
                                AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                            )
                            OR (
                                COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                                AND owner_org_id = (SELECT kombify_ctx.org_id())
                            )
                        )
                        AND EXISTS (
                            SELECT 1 FROM %I.storage_scopes s
                            WHERE s.id = %I.scope_id
                              AND s.user_id = (SELECT kombify_ctx.subject())
                        )
                    )
                )
            )$p$,
            current_schema(), t
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR ALL USING (%s) WITH CHECK (%s)',
            t || '_tenant_rls', current_schema(), t, pred, pred
        );
    END LOOP;
END
$owned$;

-- 3a. Private user-only scope_id-keyed tables (4 tables):
-- Strictly require s.user_id = (SELECT kombify_ctx.subject()) (or system role)
-- so install:local, builtin/app, and org-shared scopes can never expose or
-- accept writes on private user records.
DO $scoped_private$
DECLARE
    t TEXT;
    pred TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'store_stats',
        'quick_notes',
        'user_dictionary_entries',
        'notebooks'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I.%I ENABLE ROW LEVEL SECURITY', current_schema(), t);
        EXECUTE format('ALTER TABLE %I.%I FORCE ROW LEVEL SECURITY', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_rls', current_schema(), t);
        pred := format(
            $p$(SELECT kombify_ctx.is_system_role())
            OR (
                (SELECT kombify_ctx.subject()) IS NOT NULL
                AND EXISTS (
                    SELECT 1 FROM %I.storage_scopes s
                    WHERE s.id = %I.scope_id
                      AND s.user_id = (SELECT kombify_ctx.subject())
                )
            )$p$,
            current_schema(), t
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR ALL USING (%s) WITH CHECK (%s)',
            t || '_tenant_rls', current_schema(), t, pred, pred
        );
    END LOOP;
END
$scoped_private$;

-- 3b. Layered customization tables (4 tables):
-- Split SELECT (own user scope + unkeyed builtin/app catalog + caller's
-- verified Auth0 org_* scope; never install:local or keyed builtin/app) from
-- INSERT/UPDATE/DELETE (strictly own user scope or system role).
DO $scoped_customization$
DECLARE
    t TEXT;
    read_pred TEXT;
    write_pred TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'customization_words',
        'customization_replacements',
        'customization_lexicons',
        'customization_rulesets'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I.%I ENABLE ROW LEVEL SECURITY', current_schema(), t);
        EXECUTE format('ALTER TABLE %I.%I FORCE ROW LEVEL SECURITY', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_rls', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_read', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_write', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_update', current_schema(), t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', t || '_tenant_delete', current_schema(), t);
        read_pred := format(
            $p$(SELECT kombify_ctx.is_system_role())
            OR (
                (SELECT kombify_ctx.subject()) IS NOT NULL
                AND EXISTS (
                    SELECT 1 FROM %I.storage_scopes s
                    WHERE s.id = %I.scope_id
                      AND (
                          s.user_id = (SELECT kombify_ctx.subject())
                          OR (
                              s.user_id = ''
                              AND s.tenant_id = ''
                              AND s.device_id = ''
                              AND s.install_id = 'local'
                              AND s.scope_key IN (
                                  'install:local|label:customization_key=default|label:customization_scope=builtin',
                                  'install:local|label:customization_key=default|label:customization_scope=app'
                              )
                              AND s.labels_json IN (
                                  '{"customization_scope":"builtin","customization_key":"default"}'::jsonb,
                                  '{"customization_scope":"app","customization_key":"default"}'::jsonb
                              )
                          )
                          OR (
                              s.user_id = ''
                              AND s.device_id = ''
                              AND s.install_id = 'local'
                              AND s.labels_json = '{}'::jsonb
                              AND left(s.tenant_id, 4) = 'org_'
                              AND s.tenant_id = (SELECT kombify_ctx.org_id())
                          )
                      )
                )
            )$p$,
            current_schema(), t
        );
        write_pred := format(
            $p$(SELECT kombify_ctx.is_system_role())
            OR (
                (SELECT kombify_ctx.subject()) IS NOT NULL
                AND EXISTS (
                    SELECT 1 FROM %I.storage_scopes s
                    WHERE s.id = %I.scope_id
                      AND s.user_id = (SELECT kombify_ctx.subject())
                )
            )$p$,
            current_schema(), t
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR SELECT USING (%s)',
            t || '_tenant_read', current_schema(), t, read_pred
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR INSERT WITH CHECK (%s)',
            t || '_tenant_write', current_schema(), t, write_pred
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR UPDATE USING (%s) WITH CHECK (%s)',
            t || '_tenant_update', current_schema(), t, write_pred, write_pred
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR DELETE USING (%s)',
            t || '_tenant_delete', current_schema(), t, write_pred
        );
    END LOOP;
END
$scoped_customization$;

-- 4. audio_assets: tightened owner predicate requiring owner_kind/owner_id to
-- reference a visible transcriptions or quick_notes row plus a visible
-- storage_scopes row (which admits the caller's own scope and install:local).
ALTER TABLE __SCHEMA__.audio_assets ENABLE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.audio_assets FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS audio_assets_tenant_rls ON __SCHEMA__.audio_assets;
CREATE POLICY audio_assets_tenant_rls ON __SCHEMA__.audio_assets FOR ALL
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND (
                (owner_kind = 'transcription'
                 AND EXISTS (SELECT 1 FROM __SCHEMA__.transcriptions t WHERE t.id = audio_assets.owner_id))
                OR (owner_kind = 'quick_note'
                 AND EXISTS (SELECT 1 FROM __SCHEMA__.quick_notes q WHERE q.id = audio_assets.owner_id))
            )
            AND EXISTS (SELECT 1 FROM __SCHEMA__.storage_scopes s WHERE s.id = audio_assets.scope_id)
        )
    )
    WITH CHECK (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND (
                (owner_kind = 'transcription'
                 AND EXISTS (SELECT 1 FROM __SCHEMA__.transcriptions t WHERE t.id = audio_assets.owner_id))
                OR (owner_kind = 'quick_note'
                 AND EXISTS (SELECT 1 FROM __SCHEMA__.quick_notes q WHERE q.id = audio_assets.owner_id))
            )
            AND EXISTS (SELECT 1 FROM __SCHEMA__.storage_scopes s WHERE s.id = audio_assets.scope_id)
        )
    );

-- 5. Direct owner-only table: wakeword_activations
ALTER TABLE __SCHEMA__.wakeword_activations ENABLE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.wakeword_activations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS wakeword_activations_tenant_rls ON __SCHEMA__.wakeword_activations;
CREATE POLICY wakeword_activations_tenant_rls ON __SCHEMA__.wakeword_activations FOR ALL
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND owner_user_id <> ''
            AND owner_user_id = (SELECT kombify_ctx.subject())
            AND owner_org_id <> ''
            AND (
                (
                    owner_org_id IN ('default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                )
                OR (
                    COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND owner_org_id = (SELECT kombify_ctx.org_id())
                )
            )
        )
    )
    WITH CHECK (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND owner_user_id <> ''
            AND owner_user_id = (SELECT kombify_ctx.subject())
            AND owner_org_id <> ''
            AND (
                (
                    owner_org_id IN ('default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND COALESCE((SELECT kombify_ctx.org_id()), '') IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                )
                OR (
                    COALESCE((SELECT kombify_ctx.org_id()), '') NOT IN ('', 'default', 'usr:' || (SELECT kombify_ctx.subject()))
                    AND owner_org_id = (SELECT kombify_ctx.org_id())
                )
            )
        )
    );

-- 6. Parent-FK child tables (11 tables; parent table forced RLS governs access)
DO $children$
DECLARE
    spec RECORD;
    pred TEXT;
BEGIN
    FOR spec IN
        SELECT * FROM (VALUES
            ('transcription_audio_assets',        'transcriptions',       'transcription_id'),
            ('quick_note_audio_assets',           'quick_notes',          'quick_note_id'),
            ('voice_agent_session_turns',         'voice_agent_sessions', 'session_id'),
            ('voice_agent_session_summary_items', 'voice_agent_sessions', 'session_id'),
            ('recording_session_segments',        'recording_sessions',   'session_id'),
            ('recording_session_notes',           'recording_sessions',   'session_id'),
            ('recording_session_enhancements',    'recording_sessions',   'session_id'),
            ('meeting_summary_batches',           'recording_sessions',   'session_id'),
            ('recording_session_snapshots',       'recording_sessions',   'session_id'),
            ('recording_session_imports',         'recording_sessions',   'session_id'),
            ('recording_session_exports',         'recording_sessions',   'session_id')
        ) AS v(child_table, parent_table, fk_col)
    LOOP
        EXECUTE format('ALTER TABLE %I.%I ENABLE ROW LEVEL SECURITY', current_schema(), spec.child_table);
        EXECUTE format('ALTER TABLE %I.%I FORCE ROW LEVEL SECURITY', current_schema(), spec.child_table);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I.%I', spec.child_table || '_tenant_rls', current_schema(), spec.child_table);
        pred := format(
            $p$(SELECT kombify_ctx.is_system_role())
            OR (
                (SELECT kombify_ctx.subject()) IS NOT NULL
                AND EXISTS (
                    SELECT 1 FROM %I.%I p
                    WHERE p.id = %I.%I
                )
            )$p$,
            current_schema(), spec.parent_table, spec.child_table, spec.fk_col
        );
        EXECUTE format(
            'CREATE POLICY %I ON %I.%I FOR ALL USING (%s) WITH CHECK (%s)',
            spec.child_table || '_tenant_rls', current_schema(), spec.child_table, pred, pred
        );
    END LOOP;
END
$children$;

-- 7. Erasure protocol tables: subject_erasure_pending_files and subject_erasure_fences
ALTER TABLE __SCHEMA__.subject_erasure_pending_files ENABLE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.subject_erasure_pending_files FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS subject_erasure_pending_files_tenant_rls ON __SCHEMA__.subject_erasure_pending_files;
CREATE POLICY subject_erasure_pending_files_tenant_rls ON __SCHEMA__.subject_erasure_pending_files FOR ALL
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND subject_ref = 'sr1_' || translate(rtrim(encode(sha256(convert_to('kombify:subject:v1:' || (SELECT kombify_ctx.subject()), 'UTF8')), 'base64'), '='), '+/', '-_')
        )
    )
    WITH CHECK (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND subject_ref = 'sr1_' || translate(rtrim(encode(sha256(convert_to('kombify:subject:v1:' || (SELECT kombify_ctx.subject()), 'UTF8')), 'base64'), '='), '+/', '-_')
        )
    );

ALTER TABLE __SCHEMA__.subject_erasure_fences ENABLE ROW LEVEL SECURITY;
ALTER TABLE __SCHEMA__.subject_erasure_fences FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS subject_erasure_fences_read ON __SCHEMA__.subject_erasure_fences;
DROP POLICY IF EXISTS subject_erasure_fences_write ON __SCHEMA__.subject_erasure_fences;
DROP POLICY IF EXISTS subject_erasure_fences_update ON __SCHEMA__.subject_erasure_fences;
DROP POLICY IF EXISTS subject_erasure_fences_delete ON __SCHEMA__.subject_erasure_fences;
-- Runtime roles have zero direct table privileges on subject_erasure_fences;
-- allowing SELECT on the active subject's own fence enables the SECURITY DEFINER
-- fence trigger (which runs under session_user = speechkit_app) to detect and
-- block writes for that subject while erasure is in progress.
CREATE POLICY subject_erasure_fences_read ON __SCHEMA__.subject_erasure_fences FOR SELECT
    USING (
        (SELECT kombify_ctx.is_system_role())
        OR (
            (SELECT kombify_ctx.subject()) IS NOT NULL
            AND subject = (SELECT kombify_ctx.subject())
        )
    );
CREATE POLICY subject_erasure_fences_write ON __SCHEMA__.subject_erasure_fences FOR INSERT
    WITH CHECK ((SELECT kombify_ctx.is_system_role()));
CREATE POLICY subject_erasure_fences_update ON __SCHEMA__.subject_erasure_fences FOR UPDATE
    USING ((SELECT kombify_ctx.is_system_role()))
    WITH CHECK ((SELECT kombify_ctx.is_system_role()));
CREATE POLICY subject_erasure_fences_delete ON __SCHEMA__.subject_erasure_fences FOR DELETE
    USING ((SELECT kombify_ctx.is_system_role()));
