package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Freeze the original payment source in the existing H3 receipt column.
type metasoImageChargeSnapshot struct {
	Kind           string        `json:"media_kind"`
	SubscriptionID *int64        `json:"subscription_id,omitempty"`
	Money          *float64      `json:"money,omitempty"`
	QuotaRequestID string        `json:"quota_request_id,omitempty"`
	KeyQuota       float64       `json:"key_quota,omitempty"`
	KeyRate        float64       `json:"key_rate,omitempty"`
	KeyWindows     [3]*time.Time `json:"key_windows"`
	SubWindows     [3]*time.Time `json:"subscription_windows"`
	AccountID      int64         `json:"account_id,omitempty"`
	AccountQuota   float64       `json:"account_quota,omitempty"`
	AccountDaily   *string       `json:"account_daily_start,omitempty"`
	AccountWeekly  *string       `json:"account_weekly_start,omitempty"`
}

func (r *usageBillingRepository) MetasoImageBillingApplied(ctx context.Context, requestID string, apiKeyID int64) (bool, error) {
	return metasoImageBillingApplied(ctx, r.db, requestID, apiKeyID)
}

func metasoImageBillingApplied(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, requestID string, apiKeyID int64) (bool, error) {
	var applied bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM usage_billing_dedup WHERE request_id=$1 AND api_key_id=$2
		UNION ALL
		SELECT 1 FROM usage_billing_dedup_archive WHERE request_id=$1 AND api_key_id=$2
	)`, requestID, apiKeyID).Scan(&applied)
	return applied, err
}

func bindMetasoImageCharge(ctx context.Context, tx *sql.Tx, billing *service.UsageBillingCommand) error {
	charge := billing.MetasoImageCharge
	money := billing.BalanceCost
	snapshot := metasoImageChargeSnapshot{
		Kind: "image", Money: &money, QuotaRequestID: charge.QuotaRequestID,
		KeyQuota: billing.APIKeyQuotaCost, KeyRate: billing.APIKeyRateLimitCost,
	}
	if billing.SubscriptionCost > 0 && billing.SubscriptionID != nil {
		money += billing.SubscriptionCost
		snapshot.SubscriptionID = billing.SubscriptionID
		if err := tx.QueryRowContext(ctx, `SELECT daily_window_start, weekly_window_start, monthly_window_start
			FROM user_subscriptions WHERE id=$1`, *billing.SubscriptionID).
			Scan(&snapshot.SubWindows[0], &snapshot.SubWindows[1], &snapshot.SubWindows[2]); err != nil {
			return err
		}
	}
	if snapshot.KeyRate > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT window_5h_start, window_1d_start, window_7d_start
			FROM api_keys WHERE id=$1`, billing.APIKeyID).
			Scan(&snapshot.KeyWindows[0], &snapshot.KeyWindows[1], &snapshot.KeyWindows[2]); err != nil {
			return err
		}
	}
	if billing.AccountQuotaCost > 0 && (strings.EqualFold(billing.AccountType, service.AccountTypeAPIKey) || strings.EqualFold(billing.AccountType, service.AccountTypeBedrock)) {
		snapshot.AccountID, snapshot.AccountQuota = billing.AccountID, billing.AccountQuotaCost
		if err := tx.QueryRowContext(ctx, `SELECT
				CASE WHEN COALESCE((extra->>'quota_daily_limit')::numeric,0)>0 THEN extra->>'quota_daily_start' END,
				CASE WHEN COALESCE((extra->>'quota_weekly_limit')::numeric,0)>0 THEN extra->>'quota_weekly_start' END
			FROM accounts WHERE id=$1`, billing.AccountID).
			Scan(&snapshot.AccountDaily, &snapshot.AccountWeekly); err != nil {
			return err
		}
	}
	credits := max(money, snapshot.KeyQuota, snapshot.KeyRate, snapshot.AccountQuota)
	if credits <= 0 {
		return nil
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
		charge.TaskKey, charge.UserID, charge.APIKeyID, charge.GroupID, credits, charge.RequestID, string(raw))
	return err
}

func metasoImageReceiptInTx(ctx context.Context, tx *sql.Tx, key string) (*service.MetasoMediaTask, error) {
	return scanMetasoImageReceipt(tx.QueryRowContext(ctx, `
		SELECT response_body FROM idempotency_records WHERE scope=$1 AND idempotency_key_hash=$2 FOR UPDATE`, h3ImageTaskScope, key))
}

func lockMetasoImageUser(ctx context.Context, tx *sql.Tx, userID int64) error {
	var owner int64
	return tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, userID).Scan(&owner)
}

func metasoImageChargeState(ctx context.Context, tx *sql.Tx, taskKey string) (status, quotaRequestID string, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT CASE WHEN refunded_at IS NOT NULL THEN 'failed' ELSE COALESCE(settled_status,'') END,
			COALESCE(h3_snapshot->>'quota_request_id','')
		FROM media_task_charges WHERE task_key=$1 AND h3_snapshot->>'media_kind'='image'`, taskKey).Scan(&status, &quotaRequestID)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func checkMetasoImageChargeOpen(ctx context.Context, tx *sql.Tx, charge *service.MediaTaskChargeCommand) error {
	receipt, err := metasoImageReceiptInTx(ctx, tx, service.OpenAIImageTaskSessionHash(charge.TaskID, charge.UserID, charge.APIKeyID))
	if err != nil {
		return err
	}
	if receipt != nil && (receipt.Completed != nil || receipt.Failed != nil) {
		return service.ErrMediaQuotaConflict
	}
	status, _, err := metasoImageChargeState(ctx, tx, charge.TaskKey)
	if err != nil {
		return err
	}
	if status != "" {
		return service.ErrMediaQuotaConflict
	}
	return nil
}

func (r *usageBillingRepository) CompleteMetasoImage(ctx context.Context, task *service.MetasoMediaTask, out service.MetasoImageTaskResponse, ttl time.Duration) (*service.MetasoMediaTask, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMetasoImageUser(ctx, tx, task.UserID); err != nil {
		return nil, err
	}
	stored, err := saveMetasoImageReceipt(ctx, tx, task, ttl)
	if err != nil {
		return nil, err
	}
	if stored.Completed != nil {
		return stored, tx.Commit()
	}
	taskKey := service.OpenAIImageTaskChargeHash(task.TaskID, task.UserID, task.APIKeyID)
	state, quotaID, err := metasoImageChargeState(ctx, tx, taskKey)
	if err != nil {
		return nil, err
	}
	if quotaID == "" {
		quotaID = stored.QuotaRequestID
	}
	quotaState, err := metasoImageQuotaStatus(ctx, tx, stored, quotaID)
	if err != nil {
		return nil, err
	}
	if stored.Failed != nil || state == "failed" ||
		(quotaID != "" && quotaState != "reserved" && quotaState != "submitted" && quotaState != "completed") {
		return nil, service.ErrMediaQuotaConflict
	}
	paid, err := metasoImageBillingApplied(ctx, tx, stored.RequestID, stored.APIKeyID)
	if err != nil {
		return nil, err
	}
	if !paid {
		return nil, service.ErrMediaQuotaConflict
	}
	if quotaID != "" {
		if err := settleOrganizationMediaQuota(ctx, tx, stored.UserID, quotaID, stored.TaskID, 1, "provider_output"); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE media_task_charges SET settled_status='succeeded',settled_at=COALESCE(settled_at,NOW())
		WHERE task_key=$1 AND h3_snapshot->>'media_kind'='image'`, taskKey); err != nil {
		return nil, err
	}
	stored.Completed, stored.PendingCompletion, stored.Settled, stored.BillingPending = &out, nil, true, false
	if err := writeMetasoImageOutcome(ctx, tx, stored, h3ImageSyncPending); err != nil {
		return nil, err
	}
	return stored, tx.Commit()
}

func (r *usageBillingRepository) RefundMetasoImageCharge(ctx context.Context, task *service.MetasoMediaTask) (bool, error) {
	taskKey := service.OpenAIImageTaskChargeHash(task.TaskID, task.UserID, task.APIKeyID)
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// The user lock also serializes the organization quantity ledger. Acquire
	// it before the receipt/payment rows, in the same order as image billing.
	userID := task.UserID
	if err := lockMetasoImageUser(ctx, tx, userID); err != nil {
		return false, err
	}
	stored, err := metasoImageReceiptInTx(ctx, tx, task.Key)
	if err != nil {
		return false, err
	}
	state, quotaRequestID, err := metasoImageChargeState(ctx, tx, taskKey)
	if err != nil {
		return false, err
	}
	if quotaRequestID == "" {
		quotaRequestID = task.QuotaRequestID
	}
	quotaState, err := metasoImageQuotaStatus(ctx, tx, task, quotaRequestID)
	if err != nil {
		return false, err
	}
	if state == "succeeded" || quotaState == "completed" || (stored != nil && stored.Completed != nil) {
		return false, service.ErrMetasoImageAlreadyCompleted
	}
	if stored != nil && stored.Failed == nil && task.Failed != nil {
		stored.Failed, stored.Settled = task.Failed, task.Settled
		stored.RefundPending, stored.BillingPending = false, false
		syncStatus := "succeeded"
		if stored.ReadyToDequeue() {
			syncStatus = h3ImageSyncPending
		}
		if err := writeMetasoImageOutcome(ctx, tx, stored, syncStatus); err != nil {
			return false, err
		}
	}
	var receipt service.MediaTaskChargeTaken
	var raw []byte
	var chargedAt time.Time
	err = tx.QueryRowContext(ctx, `
		UPDATE media_task_charges SET settled_status='failed',settled_at=NOW(),refunded_at=NOW(),refunded_credits=COALESCE((h3_snapshot->>'money')::numeric,credits)
		WHERE task_key=$1 AND user_id=$2 AND api_key_id=$3 AND refunded_at IS NULL AND h3_snapshot->>'media_kind'='image'
		RETURNING user_id,api_key_id,refunded_credits,request_id,h3_snapshot,created_at`, taskKey, userID, task.APIKeyID).
		Scan(&receipt.UserID, &receipt.APIKeyID, &receipt.Credits, &receipt.RequestID, &raw, &chargedAt)
	if errors.Is(err, sql.ErrNoRows) {
		if quotaRequestID != "" {
			if err := settleOrganizationMediaQuota(ctx, tx, userID, quotaRequestID, task.TaskID, 0, "provider_failure"); err != nil {
				return false, err
			}
		}
		return false, tx.Commit()
	}
	if err != nil {
		return false, err
	}
	var snapshot metasoImageChargeSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return false, err
	}
	if receipt.Credits > 0 {
		if err := refundMetasoImagePayment(ctx, tx, receipt, snapshot, chargedAt); err != nil {
			return false, err
		}
	}
	if err := refundMetasoImageLimits(ctx, tx, receipt.APIKeyID, snapshot); err != nil {
		return false, err
	}
	if quotaRequestID != "" {
		if err := settleOrganizationMediaQuota(ctx, tx, userID, quotaRequestID, task.TaskID, 0, "provider_failure"); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE usage_logs SET refunded_at=NOW(),refunded_credits=$3,
			total_cost=GREATEST(total_cost-$3,0),actual_cost=GREATEST(actual_cost-$3,0),account_stats_cost=0
		WHERE request_id=$1 AND api_key_id=$2 AND refunded_at IS NULL`,
		receipt.RequestID, receipt.APIKeyID, receipt.Credits); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func refundMetasoImagePayment(ctx context.Context, tx *sql.Tx, receipt service.MediaTaskChargeTaken, snapshot metasoImageChargeSnapshot, chargedAt time.Time) error {
	var updated sql.Result
	var err error
	switch {
	case snapshot.SubscriptionID == nil:
		updated, err = tx.ExecContext(ctx, `UPDATE users SET balance=balance+$1,updated_at=NOW() WHERE id=$2`, receipt.Credits, receipt.UserID)
	case snapshot.Money == nil:
		// Older receipts only recorded the charge time.
		updated, err = tx.ExecContext(ctx, `
			UPDATE user_subscriptions SET
				daily_usage_usd=CASE WHEN daily_window_start>$3 THEN daily_usage_usd ELSE GREATEST(daily_usage_usd-$1,0) END,
				weekly_usage_usd=CASE WHEN weekly_window_start>$3 THEN weekly_usage_usd ELSE GREATEST(weekly_usage_usd-$1,0) END,
				monthly_usage_usd=CASE WHEN monthly_window_start>$3 THEN monthly_usage_usd ELSE GREATEST(monthly_usage_usd-$1,0) END,
				updated_at=NOW() WHERE id=$2`, receipt.Credits, *snapshot.SubscriptionID, chargedAt)
	default:
		updated, err = tx.ExecContext(ctx, `
			UPDATE user_subscriptions SET
				daily_usage_usd=CASE WHEN daily_window_start IS NOT DISTINCT FROM $3 THEN GREATEST(daily_usage_usd-$1,0) ELSE daily_usage_usd END,
				weekly_usage_usd=CASE WHEN weekly_window_start IS NOT DISTINCT FROM $4 THEN GREATEST(weekly_usage_usd-$1,0) ELSE weekly_usage_usd END,
				monthly_usage_usd=CASE WHEN monthly_window_start IS NOT DISTINCT FROM $5 THEN GREATEST(monthly_usage_usd-$1,0) ELSE monthly_usage_usd END,
				updated_at=NOW() WHERE id=$2`, receipt.Credits, *snapshot.SubscriptionID,
			snapshot.SubWindows[0], snapshot.SubWindows[1], snapshot.SubWindows[2])
	}
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("H3 image refund payment source update failed (%d rows)", n)
	}
	return nil
}

func refundMetasoImageLimits(ctx context.Context, tx *sql.Tx, keyID int64, snapshot metasoImageChargeSnapshot) error {
	if snapshot.KeyQuota > 0 || snapshot.KeyRate > 0 {
		_, err := tx.ExecContext(ctx, `
			UPDATE api_keys SET quota_used=GREATEST(quota_used-$2,0),
				status=CASE WHEN $2::numeric>0 AND status=$7 AND (quota<=0 OR GREATEST(quota_used-$2,0)<quota) THEN $8 ELSE status END,
				usage_5h=CASE WHEN $3::numeric>0 AND window_5h_start IS NOT DISTINCT FROM $4 THEN GREATEST(usage_5h-$3,0) ELSE usage_5h END,
				usage_1d=CASE WHEN $3::numeric>0 AND window_1d_start IS NOT DISTINCT FROM $5 THEN GREATEST(usage_1d-$3,0) ELSE usage_1d END,
				usage_7d=CASE WHEN $3::numeric>0 AND window_7d_start IS NOT DISTINCT FROM $6 THEN GREATEST(usage_7d-$3,0) ELSE usage_7d END,
				updated_at=NOW() WHERE id=$1`, keyID, snapshot.KeyQuota, snapshot.KeyRate,
			snapshot.KeyWindows[0], snapshot.KeyWindows[1], snapshot.KeyWindows[2], service.StatusAPIKeyQuotaExhausted, service.StatusAPIKeyActive)
		if err != nil {
			return err
		}
	}
	if snapshot.AccountQuota > 0 {
		_, err := tx.ExecContext(ctx, `
			UPDATE accounts SET extra=COALESCE(extra,'{}'::jsonb)
				|| jsonb_build_object('quota_used',GREATEST(COALESCE((extra->>'quota_used')::numeric,0)-$2,0))
				|| CASE WHEN $3::text IS NOT NULL AND extra->>'quota_daily_start'=$3
					THEN jsonb_build_object('quota_daily_used',GREATEST(COALESCE((extra->>'quota_daily_used')::numeric,0)-$2,0)) ELSE '{}'::jsonb END
				|| CASE WHEN $4::text IS NOT NULL AND extra->>'quota_weekly_start'=$4
					THEN jsonb_build_object('quota_weekly_used',GREATEST(COALESCE((extra->>'quota_weekly_used')::numeric,0)-$2,0)) ELSE '{}'::jsonb END,
				updated_at=NOW() WHERE id=$1`, snapshot.AccountID, snapshot.AccountQuota, snapshot.AccountDaily, snapshot.AccountWeekly)
		if err != nil {
			return err
		}
		return enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &snapshot.AccountID, nil, nil)
	}
	return nil
}
