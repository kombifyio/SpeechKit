SET LOCAL lock_timeout = '1000ms';
SET LOCAL statement_timeout = '5000ms';
-- A subject under erasure. While a row names the subject, inserts of its owner
-- rows and storage scopes are refused (035), so nothing new lands between the
-- deletion and the finished file cleanup. The row holds the account id only
-- until the erasure is complete (no pending file, no owner row left).
CREATE TABLE IF NOT EXISTS subject_erasure_fences (
    subject TEXT PRIMARY KEY,
    subject_ref TEXT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS subject_erasure_fences_ref ON subject_erasure_fences(subject_ref);
REVOKE ALL ON subject_erasure_fences FROM PUBLIC;
