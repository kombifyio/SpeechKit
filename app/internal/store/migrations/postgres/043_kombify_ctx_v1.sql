-- Verified tenant context schema (v1 wire format) for forced row-level security.
--
-- Executed inside its ledger transaction by kombifyCtxStep as the migration
-- (schema owner) role. Never grant ownership or SELECT on kombify_ctx.keys to
-- any runtime or system role, and never grant schema/table/function privileges
-- to PUBLIC (so isolated roles such as speechkit_subject_rights keep zero
-- access to non-catalog objects outside their explicit surface).
SET LOCAL lock_timeout = '2000ms';
SET LOCAL statement_timeout = '60000ms';

CREATE SCHEMA IF NOT EXISTS kombify_ctx;
REVOKE ALL ON SCHEMA kombify_ctx FROM PUBLIC;

CREATE TABLE IF NOT EXISTS kombify_ctx.keys (
    key_id     text PRIMARY KEY CHECK (key_id ~ '^[A-Za-z0-9_-]{1,64}$'),
    secret     bytea NOT NULL CHECK (length(secret) >= 32),
    not_before timestamptz NOT NULL DEFAULT now(),
    not_after  timestamptz,
    audiences  text[] NOT NULL CONSTRAINT context_key_audiences_nonempty CHECK (
        cardinality(audiences) > 0
        AND array_position(audiences, NULL) IS NULL
        AND array_position(audiences, '') IS NULL
    ),
    created_at timestamptz NOT NULL DEFAULT now()
);
REVOKE ALL ON TABLE kombify_ctx.keys FROM PUBLIC;

CREATE TABLE IF NOT EXISTS kombify_ctx.role_class (
    role_name  name PRIMARY KEY,
    class      text NOT NULL CHECK (class IN ('runtime', 'system')),
    created_at timestamptz NOT NULL DEFAULT now()
);
REVOKE ALL ON TABLE kombify_ctx.role_class FROM PUBLIC;

DO $ctx_type$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
        WHERE n.nspname = 'kombify_ctx' AND t.typname = 'context'
    ) THEN
        CREATE TYPE kombify_ctx.context AS (
            subject    text,
            org_id     text,
            key_id     text,
            expires_at timestamptz
        );
    END IF;
END
$ctx_type$;

-- HMAC-SHA256 (RFC 2104) on core sha256(), needing no extension.
CREATE OR REPLACE FUNCTION kombify_ctx.hmac_sha256(key bytea, msg bytea)
RETURNS bytea
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $hmac$
DECLARE
    k    bytea := key;
    ipad bytea;
    opad bytea;
    b    int;
BEGIN
    IF length(k) > 64 THEN
        k := sha256(k);
    END IF;
    k := k || decode(repeat('00', 64 - length(k)), 'hex');
    ipad := k;
    opad := k;
    FOR i IN 0..63 LOOP
        b := get_byte(k, i);
        ipad := set_byte(ipad, i, b # 54);
        opad := set_byte(opad, i, b # 92);
    END LOOP;
    RETURN sha256(opad || sha256(ipad || msg));
END
$hmac$;

CREATE OR REPLACE FUNCTION kombify_ctx.b64url_decode(txt text)
RETURNS bytea
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $b64$
DECLARE
    s text;
BEGIN
    IF txt !~ '^[A-Za-z0-9_-]*$' OR length(txt) % 4 = 1 THEN
        RETURN NULL;
    END IF;
    s := translate(txt, '-_', '+/');
    RETURN decode(s || repeat('=', (4 - length(s) % 4) % 4), 'base64');
EXCEPTION WHEN others THEN
    RETURN NULL;
END
$b64$;

-- verified_context returns the verified claims of kombify.ctx_token, or NULL.
-- SECURITY DEFINER so it can read kombify_ctx.keys; it checks session_user,
-- which SECURITY DEFINER does not change, against the token's audience list.
CREATE OR REPLACE FUNCTION kombify_ctx.verified_context()
RETURNS kombify_ctx.context
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $verify$
DECLARE
    tok           text := current_setting('kombify.ctx_token', true);
    parts         text[];
    key_sec       bytea;
    key_audiences text[];
    sig           bytea;
    payload       jsonb;
    now_ts        timestamptz := statement_timestamp();
    iat_ts        timestamptz;
    exp_ts        timestamptz;
    result        kombify_ctx.context;
BEGIN
    IF tok IS NULL OR tok = '' OR length(tok) > 4096 THEN
        RETURN NULL;
    END IF;
    parts := string_to_array(tok, '.');
    IF array_length(parts, 1) IS DISTINCT FROM 4 OR parts[1] <> 'v1'
       OR parts[2] !~ '^[A-Za-z0-9_-]{1,64}$' THEN
        RETURN NULL;
    END IF;

    SELECT k.secret, k.audiences INTO key_sec, key_audiences
    FROM kombify_ctx.keys k
    WHERE k.key_id = parts[2]
      AND k.not_before <= now_ts
      AND (k.not_after IS NULL OR k.not_after > now_ts);
    IF key_sec IS NULL THEN
        RETURN NULL;
    END IF;

    sig := kombify_ctx.b64url_decode(parts[4]);
    IF sig IS NULL OR sig IS DISTINCT FROM kombify_ctx.hmac_sha256(
        key_sec, convert_to(parts[1] || '.' || parts[2] || '.' || parts[3], 'UTF8')) THEN
        RETURN NULL;
    END IF;

    payload := convert_from(kombify_ctx.b64url_decode(parts[3]), 'UTF8')::jsonb;
    IF jsonb_typeof(payload) IS DISTINCT FROM 'object'
       OR jsonb_typeof(payload -> 'sub') IS DISTINCT FROM 'string'
       OR payload ->> 'sub' = ''
       OR jsonb_typeof(payload -> 'org') IS DISTINCT FROM 'string'
       OR jsonb_typeof(payload -> 'aud') IS DISTINCT FROM 'array'
       OR jsonb_typeof(payload -> 'iat') IS DISTINCT FROM 'number'
       OR jsonb_typeof(payload -> 'exp') IS DISTINCT FROM 'number' THEN
        RETURN NULL;
    END IF;

    IF NOT (payload -> 'aud') @> to_jsonb(ARRAY[session_user::text])
       OR key_audiences IS NULL
       OR NOT session_user::text = ANY(key_audiences)
       OR NOT (payload -> 'aud') <@ to_jsonb(key_audiences) THEN
        RETURN NULL;
    END IF;

    iat_ts := to_timestamp((payload ->> 'iat')::numeric);
    exp_ts := to_timestamp((payload ->> 'exp')::numeric);
    IF exp_ts <= now_ts OR iat_ts > now_ts + interval '60 seconds'
       OR exp_ts <= iat_ts OR exp_ts - iat_ts > interval '15 minutes' THEN
        RETURN NULL;
    END IF;

    result.subject := payload ->> 'sub';
    result.org_id := NULLIF(payload ->> 'org', '');
    result.key_id := parts[2];
    result.expires_at := exp_ts;
    RETURN result;
EXCEPTION WHEN others THEN
    RETURN NULL;
END
$verify$;

CREATE OR REPLACE FUNCTION kombify_ctx.subject()
RETURNS text
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $sub$ SELECT (kombify_ctx.verified_context()).subject $sub$;

CREATE OR REPLACE FUNCTION kombify_ctx.org_id()
RETURNS text
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $org$ SELECT (kombify_ctx.verified_context()).org_id $org$;

-- is_system_role reports whether the authenticated database login role
-- (session_user, unchanged by SECURITY DEFINER) is explicitly registered as a
-- cross-tenant system role in kombify_ctx.role_class. No session variable or
-- flag can ever satisfy this predicate.
CREATE OR REPLACE FUNCTION kombify_ctx.is_system_role()
RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $sys$
    SELECT EXISTS (
        SELECT 1 FROM kombify_ctx.role_class rc
        WHERE rc.role_name = session_user AND rc.class = 'system'
    )
$sys$;

REVOKE ALL ON FUNCTION kombify_ctx.hmac_sha256(bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION kombify_ctx.b64url_decode(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION kombify_ctx.verified_context() FROM PUBLIC;
REVOKE ALL ON FUNCTION kombify_ctx.subject() FROM PUBLIC;
REVOKE ALL ON FUNCTION kombify_ctx.org_id() FROM PUBLIC;
REVOKE ALL ON FUNCTION kombify_ctx.is_system_role() FROM PUBLIC;
