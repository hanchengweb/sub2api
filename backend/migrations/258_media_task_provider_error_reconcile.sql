SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';

-- The supplier's own error code and a short redacted message, kept for diagnosis.
-- They are never part of a task response; error_code stays the normalized code.
ALTER TABLE organization_media_tasks
    ADD COLUMN IF NOT EXISTS provider_error_code VARCHAR(32) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS provider_error_message VARCHAR(200) NOT NULL DEFAULT '';

-- Reconciliation of audio tasks left unresolved with no output. One row per task
-- settled that way: what it was before, and what was released.
CREATE TABLE IF NOT EXISTS organization_media_task_reconciliations (
    task_id VARCHAR(64) PRIMARY KEY REFERENCES organization_media_tasks(id),
    user_id BIGINT NOT NULL,
    previous_status VARCHAR(20) NOT NULL,
    previous_error_code VARCHAR(80) NOT NULL DEFAULT '',
    provider_error_code VARCHAR(32) NOT NULL DEFAULT '',
    quantity BIGINT NOT NULL,
    settlement_units BIGINT NOT NULL DEFAULT 0,
    released_units BIGINT NOT NULL DEFAULT 0,
    unresolved_since TIMESTAMPTZ NOT NULL,
    reconciled_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS organization_media_task_reconciliations_user_time
    ON organization_media_task_reconciliations(user_id, reconciled_at DESC);

-- Serves the reconciliation scan without touching the output bytes.
CREATE INDEX IF NOT EXISTS organization_media_tasks_unresolved
    ON organization_media_tasks(updated_at) WHERE status = 'indeterminate' AND kind = 'audio';
