BEGIN;

ALTER TYPE action_type ADD VALUE IF NOT EXISTS 'sm_credentials_update';
ALTER TYPE action_type ADD VALUE IF NOT EXISTS 'btp_secret_sync';

COMMIT;
