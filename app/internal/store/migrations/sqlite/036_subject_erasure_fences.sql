-- A subject under erasure: while a row names the subject, inserts (and owner
-- changes) of every row that names an account (owner_user_id or user_id) are
-- refused, so nothing new lands between the deletion and the finished file
-- cleanup. SQLite admits one writer at a time and the erasure's transaction
-- writes first, so no writer interleaves with it; a writer whose snapshot
-- predates the fence cannot write at all (SQLITE_BUSY_SNAPSHOT). The row holds
-- the account id only until the erasure is complete.
CREATE TABLE IF NOT EXISTS subject_erasure_fences (
    subject     TEXT PRIMARY KEY,
    subject_ref TEXT NOT NULL,
    created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS subject_erasure_fences_ref ON subject_erasure_fences(subject_ref);

CREATE TRIGGER IF NOT EXISTS transcriptions_subject_erasure_fence BEFORE INSERT ON transcriptions
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS transcriptions_subject_erasure_fence_owner BEFORE UPDATE OF owner_user_id ON transcriptions
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS recording_sessions_subject_erasure_fence BEFORE INSERT ON recording_sessions
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS recording_sessions_subject_erasure_fence_owner BEFORE UPDATE OF owner_user_id ON recording_sessions
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS voice_agent_sessions_subject_erasure_fence BEFORE INSERT ON voice_agent_sessions
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS voice_agent_sessions_subject_erasure_fence_owner BEFORE UPDATE OF owner_user_id ON voice_agent_sessions
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS wakeword_activations_subject_erasure_fence BEFORE INSERT ON wakeword_activations
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS wakeword_activations_subject_erasure_fence_owner BEFORE UPDATE OF owner_user_id ON wakeword_activations
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS voice_turn_receipts_subject_erasure_fence BEFORE INSERT ON voice_turn_receipts
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS voice_turn_receipts_subject_erasure_fence_owner BEFORE UPDATE OF owner_user_id ON voice_turn_receipts
WHEN NEW.owner_user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.owner_user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS storage_scopes_subject_erasure_fence BEFORE INSERT ON storage_scopes
WHEN NEW.user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;
CREATE TRIGGER IF NOT EXISTS storage_scopes_subject_erasure_fence_owner BEFORE UPDATE OF user_id ON storage_scopes
WHEN NEW.user_id <> '' AND EXISTS (SELECT 1 FROM subject_erasure_fences WHERE subject = NEW.user_id)
BEGIN SELECT RAISE(ABORT, 'speechkit: subject erasure in progress'); END;

-- audio_assets names its owner polymorphically, without a foreign key; this is
-- that key: an asset for a transcription or quick note that no longer exists
-- (an erased subject's) is refused.
CREATE TRIGGER IF NOT EXISTS audio_assets_owner_exists BEFORE INSERT ON audio_assets
WHEN (NEW.owner_kind = 'transcription' AND NOT EXISTS (SELECT 1 FROM transcriptions WHERE id = NEW.owner_id))
  OR (NEW.owner_kind = 'quick_note' AND NOT EXISTS (SELECT 1 FROM quick_notes WHERE id = NEW.owner_id))
BEGIN SELECT RAISE(ABORT, 'speechkit: audio asset owner does not exist'); END;
