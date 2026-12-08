SET LOCAL lock_timeout = '1000ms';
SET LOCAL statement_timeout = '5000ms';
-- Files an account erasure still has to remove, keyed by the opaque subject
-- reference (SubjectReference), never the account id. The inventory commits
-- before any row of the subject is deleted, so a failed or interrupted file
-- cleanup stays visible to the next attempt instead of reading as nothing held.
CREATE TABLE subject_erasure_pending_files (
    subject_ref TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('managed', 'wakeword')),
    path TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (subject_ref, kind, path)
);
REVOKE ALL ON subject_erasure_pending_files FROM PUBLIC;
