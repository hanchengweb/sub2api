SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';

-- The gateway now accepts X-Client-Request-ID values of up to 96 bytes. The billing
-- request key adds a "client:" prefix (7 bytes), so the persisted key reaches 103
-- bytes and no longer fits VARCHAR(64). Before this migration the billing dedup
-- row (VARCHAR(255)) was written and the balance charged, then the usage_logs
-- insert failed on length, leaving a charge with no usage_logs row.
--
-- Widening VARCHAR(n) to VARCHAR(m) with m > n only changes the column typmod in
-- the catalog: PostgreSQL does not rewrite the table and reuses the existing
-- indexes (including the unique (request_id, api_key_id) index on usage_logs),
-- so the ACCESS EXCLUSIVE lock is held for milliseconds. The one exception is a
-- partial or expression index that references a widened column, which PostgreSQL
-- always rebuilds: that is only idx_media_task_h3_request on media_task_charges
-- (rows with an H3 snapshot), a small table. The repository test
-- TestRequestIDWidthMigrationIsMetadataOnlyPostgres asserts that the heap and the
-- indexes of usage_logs and ops_error_logs keep their relfilenode across this
-- statement list and that no other partial index depends on a widened column.
--
-- The least busy tables are altered first so that the hot usage_logs table lock
-- is acquired last and is released at commit right after it is taken. If the lock
-- cannot be obtained within lock_timeout the migration fails and is retried on the
-- next start; it never queues behind a long reader for longer than 2 seconds.
--
-- Rollback: no schema rollback is needed. The previous application version keeps
-- working with the wider columns. Shrinking back is only possible when no row
-- holds a longer value:
--   ALTER TABLE usage_logs ALTER COLUMN request_id TYPE VARCHAR(64);
-- (see the pull request description for the full procedure and pre-check).
--
-- audit_logs.request_id is intentionally not widened: audit_log_repo.go already
-- truncates it to 64 bytes before insert, so no row is dropped.
-- usage_billing_dedup(_archive).request_id is already VARCHAR(255).

ALTER TABLE media_task_charges
    ALTER COLUMN request_id TYPE VARCHAR(128);

ALTER TABLE ops_error_logs
    ALTER COLUMN request_id TYPE VARCHAR(128),
    ALTER COLUMN client_request_id TYPE VARCHAR(128);

ALTER TABLE usage_logs
    ALTER COLUMN request_id TYPE VARCHAR(128);
