-- Wake-word handles are scoped to the clip's directory: speechkit_file_handle
-- now gives hex(sha256("<org>/<user>")) + "/<id>.wav" (store.FileHandle), so
-- the remover looks only in the one directory with that hash and a clip of the
-- same id in another account's directory is never touched. Records an earlier
-- step kept as a path with its directory become handles; a record that is
-- already a scoped or unclean handle, or a bare file name, stays. Runs once
-- (sqliteOnceMigration): SQLite steps otherwise replay on every open.
INSERT OR IGNORE INTO subject_erasure_pending_files (subject_ref, kind, path, created_at)
SELECT subject_ref, kind, speechkit_file_handle(path), created_at FROM subject_erasure_pending_files
WHERE kind = 'wakeword' AND (instr(path, '/') > 0 OR instr(path, '\') > 0)
  AND path NOT LIKE 'unclean:%' AND NOT (length(path) > 65 AND substr(path, 65, 1) = '/' AND substr(path, 1, 64) NOT GLOB '*[^0-9a-f]*'
           AND instr(substr(path, 66), '/') = 0 AND instr(substr(path, 66), '\') = 0);
DELETE FROM subject_erasure_pending_files
WHERE kind = 'wakeword' AND (instr(path, '/') > 0 OR instr(path, '\') > 0)
  AND path NOT LIKE 'unclean:%' AND NOT (length(path) > 65 AND substr(path, 65, 1) = '/' AND substr(path, 1, 64) NOT GLOB '*[^0-9a-f]*'
           AND instr(substr(path, 66), '/') = 0 AND instr(substr(path, 66), '\') = 0);
