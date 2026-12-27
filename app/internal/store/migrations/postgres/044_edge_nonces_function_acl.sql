-- Revoke PUBLIC EXECUTE on migration 042's trigger function so isolated roles
-- (such as speechkit_subject_rights) retain zero EXECUTE privileges on any
-- non-catalog function (verified by voice_turn_privileges.go). PostgreSQL
-- checks trigger function privileges at CREATE TRIGGER time, so revoking
-- PUBLIC has zero runtime impact on speechkit_app inserts.
SET LOCAL lock_timeout = '2000ms';
SET LOCAL statement_timeout = '60000ms';

REVOKE ALL ON FUNCTION __SCHEMA__.speechkit_edge_nonces_prune() FROM PUBLIC;
