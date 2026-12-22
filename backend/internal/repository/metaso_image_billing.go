package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Freeze the original payment source in the existing H3 receipt column.
type metasoImageChargeSnapshot struct {
	Kind           string `json:"media_kind"`
	SubscriptionID *int64 `json:"subscription_id,omitempty"`
}

func bindMetasoImageCharge(ctx context.Context, tx *sql.Tx, billing *service.UsageBillingCommand) error {
	charge := billing.MetasoImageCharge
	if charge.Credits <= 0 {
		return nil
	}
	snapshot := metasoImageChargeSnapshot{Kind: "image"}
	if billing.SubscriptionCost > 0 {
		snapshot.SubscriptionID = billing.SubscriptionID
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	// Async providers share a legacy unique task_id index. Use the scoped
	// charge key for this receipt because this provider uses owner polling.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO media_task_charges (task_key,user_id,api_key_id,group_id,credits,request_id,h3_snapshot)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		charge.TaskKey, charge.UserID, charge.APIKeyID, charge.GroupID, charge.Credits, charge.RequestID, string(raw))
	return err
}

func (r *usageBillingRepository) RefundMetasoImageCharge(ctx context.Context, taskKey string) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var receipt service.MediaTaskChargeTaken
	var raw []byte
	var chargedAt time.Time
	err = tx.QueryRowContext(ctx, `
		UPDATE media_task_charges SET refunded_at=NOW(),refunded_credits=credits
		WHERE task_key=$1 AND refunded_at IS NULL AND h3_snapshot->>'media_kind'='image'
		RETURNING user_id,api_key_id,credits,request_id,h3_snapshot,created_at`, taskKey).
		Scan(&receipt.UserID, &receipt.APIKeyID, &receipt.Credits, &receipt.RequestID, &raw, &chargedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var snapshot metasoImageChargeSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return false, err
	}
	var updated sql.Result
	if snapshot.SubscriptionID == nil {
		updated, err = tx.ExecContext(ctx, `UPDATE users SET balance=balance+$1,updated_at=NOW() WHERE id=$2`,
			receipt.Credits, receipt.UserID)
	} else {
		updated, err = tx.ExecContext(ctx, `
			UPDATE user_subscriptions SET
				daily_usage_usd=CASE WHEN daily_window_start>$3 THEN daily_usage_usd ELSE GREATEST(daily_usage_usd-$1,0) END,
				weekly_usage_usd=CASE WHEN weekly_window_start>$3 THEN weekly_usage_usd ELSE GREATEST(weekly_usage_usd-$1,0) END,
				monthly_usage_usd=CASE WHEN monthly_window_start>$3 THEN monthly_usage_usd ELSE GREATEST(monthly_usage_usd-$1,0) END,
				updated_at=NOW() WHERE id=$2`, receipt.Credits, *snapshot.SubscriptionID, chargedAt)
	}
	if err != nil {
		return false, err
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return false, fmt.Errorf("H3 image refund payment source update failed (%d rows)", n)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE usage_logs SET refunded_at=NOW(),refunded_credits=$3,
			total_cost=GREATEST(total_cost-$3,0),actual_cost=GREATEST(actual_cost-$3,0),account_stats_cost=0
		WHERE request_id=$1 AND api_key_id=$2 AND refunded_at IS NULL`,
		receipt.RequestID, receipt.APIKeyID, receipt.Credits); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
