-- Service-wide edgeauth replay keys only. No account or tenant data.
SET LOCAL lock_timeout = '2s';
CREATE TABLE IF NOT EXISTS speechkit_edge_nonces (
    nonce_key text PRIMARY KEY,
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS speechkit_edge_nonces_expiry ON speechkit_edge_nonces (expires_at);
REVOKE ALL ON speechkit_edge_nonces FROM PUBLIC;

-- Each signature normally brings a new key. Reclaim expired keys in bounded
-- batches on a small fraction of inserts, without a separate timer or pool.
CREATE OR REPLACE FUNCTION __SCHEMA__.speechkit_edge_nonces_prune() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    DELETE FROM __SCHEMA__.speechkit_edge_nonces
    WHERE nonce_key IN (
        SELECT nonce_key FROM __SCHEMA__.speechkit_edge_nonces
        WHERE expires_at <= now() ORDER BY expires_at LIMIT 1024
        FOR UPDATE SKIP LOCKED
    );
    RETURN NULL;
END;
$$;
CREATE OR REPLACE TRIGGER speechkit_edge_nonces_prune
AFTER INSERT ON speechkit_edge_nonces FOR EACH ROW WHEN (random() < 0.002)
EXECUTE FUNCTION __SCHEMA__.speechkit_edge_nonces_prune();
