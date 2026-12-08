BEGIN;

-- PostgreSQL does not support removing a value from an enum type,
-- so there is nothing to revert here. The added action_type values
-- ('sm_credentials_update', 'btp_secret_sync') are left in place.

COMMIT;
