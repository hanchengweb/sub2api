package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const (
	h3ImageTaskScope    = "h3_image_task"
	h3ImageRequestScope = "h3_image_request"
	h3ImageSyncPending  = "h3_image_sync_pending"
)

var _ service.MetasoImageReceiptRepository = (*usageBillingRepository)(nil)

// Keep the accepted receipt in the existing idempotency ledger. An accepted
// task can precede payment, so it has no row in the monetary charge ledger yet.
func (r *usageBillingRepository) SaveMetasoImageReceipt(ctx context.Context, task *service.MetasoMediaTask, ttl time.Duration) (*service.MetasoMediaTask, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	stored, err := saveMetasoImageReceipt(ctx, tx, task, ttl)
	if err != nil {
		return nil, err
	}
	return stored, tx.Commit()
}

func saveMetasoImageReceipt(ctx context.Context, tx *sql.Tx, task *service.MetasoMediaTask, ttl time.Duration) (*service.MetasoMediaTask, error) {
	raw, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}
	expires := task.CreatedAt.Add(ttl)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO idempotency_records (scope,idempotency_key_hash,request_fingerprint,status,response_body,locked_until,expires_at)
		VALUES ($1,$2,$3,$4,$5,NOW(),$6)
		ON CONFLICT (scope,idempotency_key_hash) DO NOTHING`,
		h3ImageTaskScope, task.Key, task.PayloadHash, h3ImageSyncPending, string(raw), expires); err != nil {
		return nil, err
	}
	stored, err := scanMetasoImageReceipt(tx.QueryRowContext(ctx, `
		SELECT response_body FROM idempotency_records WHERE scope=$1 AND idempotency_key_hash=$2 FOR UPDATE`, h3ImageTaskScope, task.Key))
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.TaskID != task.TaskID || stored.UserID != task.UserID || stored.APIKeyID != task.APIKeyID ||
		stored.GroupID != task.GroupID || stored.AccountID != task.AccountID || stored.RequestID != task.RequestID ||
		stored.SubmissionKey != task.SubmissionKey || stored.PayloadHash != task.PayloadHash || stored.QuotaRequestID != task.QuotaRequestID {
		return nil, service.ErrMediaQuotaConflict
	}
	if task.SubmissionKey != "" {
		var bound string
		err := tx.QueryRowContext(ctx, `
			INSERT INTO idempotency_records (scope,idempotency_key_hash,request_fingerprint,status,response_body,expires_at)
			VALUES ($1,$2,$3,'succeeded',$4,$5)
			ON CONFLICT (scope,idempotency_key_hash) DO UPDATE
			SET response_body=idempotency_records.response_body RETURNING response_body`,
			h3ImageRequestScope, task.SubmissionKey, task.PayloadHash, task.Key, expires).Scan(&bound)
		if err != nil {
			return nil, err
		}
		if bound != task.Key {
			return nil, service.ErrMediaQuotaConflict
		}
	}
	return stored, nil
}

func (r *usageBillingRepository) GetMetasoImageReceipt(ctx context.Context, key, submission string) (*service.MetasoMediaTask, error) {
	if submission != "" {
		task, err := scanMetasoImageReceipt(r.db.QueryRowContext(ctx, `
			SELECT task.response_body FROM idempotency_records request JOIN idempotency_records task
				ON task.scope=$1 AND task.idempotency_key_hash=request.response_body
			WHERE request.scope=$2 AND request.idempotency_key_hash=$3 AND task.expires_at>NOW()`,
			h3ImageTaskScope, h3ImageRequestScope, submission))
		if task != nil || err != nil {
			return task, err
		}
	}
	if key == "" {
		return nil, nil
	}
	return scanMetasoImageReceipt(r.db.QueryRowContext(ctx, `
		SELECT response_body FROM idempotency_records WHERE scope=$1 AND idempotency_key_hash=$2 AND expires_at>NOW()`,
		h3ImageTaskScope, key))
}

func scanMetasoImageReceipt(row interface{ Scan(...any) error }) (*service.MetasoMediaTask, error) {
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var task service.MetasoMediaTask
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

func (r *usageBillingRepository) PendingMetasoImageReceipts(ctx context.Context, limit int) ([]*service.MetasoMediaTask, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT response_body FROM idempotency_records
		WHERE status=$1 AND locked_until<=NOW() AND scope=$2 AND expires_at>NOW()
		ORDER BY locked_until,id LIMIT $3`, h3ImageSyncPending, h3ImageTaskScope, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tasks []*service.MetasoMediaTask
	for rows.Next() {
		task, err := scanMetasoImageReceipt(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (r *usageBillingRepository) MarkMetasoImageReceiptSynced(ctx context.Context, task *service.MetasoMediaTask) error {
	// An enqueue acknowledgement must not acknowledge later terminal cleanup.
	_, err := r.db.ExecContext(ctx, `
		UPDATE idempotency_records SET status='succeeded',locked_until=NULL,updated_at=NOW()
		WHERE scope=$1 AND idempotency_key_hash=$2 AND status=$3
			AND (response_body::jsonb->>'Completed' IS NOT NULL)=$4
			AND COALESCE((response_body::jsonb->>'Settled')::boolean,FALSE)=$5`,
		h3ImageTaskScope, task.Key, h3ImageSyncPending, task.Completed != nil, task.Settled)
	return err
}

func writeMetasoImageOutcome(ctx context.Context, tx *sql.Tx, task *service.MetasoMediaTask, status string) error {
	raw, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE idempotency_records SET response_body=$3,status=$4,locked_until=NOW(),updated_at=NOW()
		WHERE scope=$1 AND idempotency_key_hash=$2`, h3ImageTaskScope, task.Key, string(raw), status)
	return err
}
