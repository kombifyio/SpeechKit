SET LOCAL lock_timeout = '2000ms';
SET LOCAL statement_timeout = '60000ms';
-- The erasure deletes by account under the erasure lock: index every column
-- that names an account so those deletes never scan a whole table.
-- wakeword_activations, voice_turn_receipts and the execution journal are
-- already indexed by owner.
CREATE INDEX IF NOT EXISTS idx_transcriptions_owner_user ON transcriptions(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_recording_sessions_owner_user ON recording_sessions(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_voice_agent_sessions_owner_user ON voice_agent_sessions(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_storage_scopes_user ON storage_scopes(user_id);
CREATE INDEX IF NOT EXISTS idx_subject_erasure_pending_files_path ON subject_erasure_pending_files(path);
