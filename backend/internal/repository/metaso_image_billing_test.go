package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetasoImagePostgresRefundIsAtomic(t *testing.T) {
	for _, payment := range []string{"balance", "subscription"} {
		t.Run(payment, func(t *testing.T) {
			ctx := context.Background()
			db, quota := mediaQuotaTestDB(t)
			_, err := db.Exec(`
				DROP TABLE media_task_charges;
				ALTER TABLE users ADD COLUMN balance NUMERIC DEFAULT 100, ADD COLUMN updated_at TIMESTAMPTZ;
				CREATE TABLE groups(id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ);
				INSERT INTO groups VALUES(5,NULL);
				CREATE TABLE user_subscriptions(
					id BIGINT PRIMARY KEY, group_id BIGINT, deleted_at TIMESTAMPTZ, updated_at TIMESTAMPTZ,
					daily_window_start TIMESTAMPTZ, weekly_window_start TIMESTAMPTZ, monthly_window_start TIMESTAMPTZ,
					daily_usage_usd NUMERIC, weekly_usage_usd NUMERIC, monthly_usage_usd NUMERIC);
				INSERT INTO user_subscriptions VALUES (4,5,NULL,NOW(),NOW(),NOW(),NOW(),5,5,5);
				CREATE TABLE usage_logs(request_id TEXT, api_key_id BIGINT, total_cost NUMERIC, actual_cost NUMERIC, account_stats_cost NUMERIC);
				INSERT INTO usage_logs VALUES('request-1',7,2.50,2.50,1.25);
				CREATE TABLE usage_billing_dedup(
					id BIGSERIAL PRIMARY KEY, request_id TEXT, api_key_id BIGINT, request_fingerprint TEXT, UNIQUE(request_id,api_key_id));
				CREATE TABLE usage_billing_dedup_archive(request_id TEXT, api_key_id BIGINT, request_fingerprint TEXT);
				CREATE TABLE api_keys(id BIGINT PRIMARY KEY, quota NUMERIC, quota_used NUMERIC, status TEXT, deleted_at TIMESTAMPTZ,
					updated_at TIMESTAMPTZ, usage_5h NUMERIC, usage_1d NUMERIC, usage_7d NUMERIC,
					window_5h_start TIMESTAMPTZ, window_1d_start TIMESTAMPTZ, window_7d_start TIMESTAMPTZ);
				INSERT INTO api_keys VALUES (7,2,1,'active',NULL,NOW(),0,0,0,NULL,NULL,NULL);
				CREATE TABLE accounts(id BIGINT PRIMARY KEY, extra JSONB, deleted_at TIMESTAMPTZ, updated_at TIMESTAMPTZ);
				INSERT INTO accounts VALUES (3,'{"quota_used":5,"quota_daily_limit":100,"quota_daily_used":4,"quota_weekly_limit":100,"quota_weekly_used":3}',NULL,NOW());
				UPDATE accounts SET extra=extra||jsonb_build_object('quota_daily_start',NOW()::text,'quota_weekly_start',NOW()::text) WHERE id=3;
				CREATE TABLE scheduler_outbox(event_type TEXT, account_id BIGINT, group_id BIGINT, payload JSONB, dedup_key TEXT);
				CREATE UNIQUE INDEX ON scheduler_outbox(dedup_key) WHERE dedup_key IS NOT NULL;
			`)
			require.NoError(t, err)
			for _, migration := range []string{"057_add_idempotency_records.sql", "191_media_task_charges.sql", "192_toapis_task_webhook.sql", "195_usage_logs_refund.sql", "251_compshare_h3_settlement.sql"} {
				body, err := os.ReadFile("../../migrations/" + migration)
				require.NoError(t, err)
				_, err = db.Exec(string(body))
				require.NoError(t, err)
			}
			_, err = quota.Grant(ctx, 1, mediaGrant("image-refund", 1, 0))
			require.NoError(t, err)
			_, err = quota.Reserve(ctx, mediaClaim("request-1", "image", 1))
			require.NoError(t, err)
			require.NoError(t, quota.Bind(ctx, 1, "request-1", "task-1"))
			repo := &usageBillingRepository{db: db}
			key := service.OpenAIImageTaskChargeHash("task-1", 1, 7)
			task := &service.MetasoMediaTask{TaskID: "task-1", UserID: 1, APIKeyID: 7, QuotaRequestID: "request-1"}
			cmd := &service.UsageBillingCommand{RequestID: "request-1", UserID: 1, APIKeyID: 7, AccountID: 3,
				AccountType: service.AccountTypeAPIKey, APIKeyQuotaCost: 2.5, APIKeyRateLimitCost: 2.5, AccountQuotaCost: 1.5,
				MetasoImageCharge: &service.MediaTaskChargeCommand{TaskKey: key, TaskID: task.TaskID, UserID: 1, APIKeyID: 7,
					Credits: 2.5, RequestID: "request-1", QuotaRequestID: task.QuotaRequestID}}
			if payment == "subscription" {
				id := int64(4)
				cmd.SubscriptionID, cmd.SubscriptionCost = &id, 2.5
			} else {
				cmd.BalanceCost = 2.5
				_, err = db.Exec(`UPDATE users SET balance=1 WHERE id=1`)
				require.NoError(t, err)
				_, err = repo.Apply(ctx, cmd)
				require.ErrorIs(t, err, service.ErrInsufficientBalance)
				applied, err := repo.MetasoImageBillingApplied(ctx, cmd.RequestID, cmd.APIKeyID)
				require.NoError(t, err)
				require.False(t, applied)
				_, err = db.Exec(`UPDATE users SET balance=100 WHERE id=1`)
				require.NoError(t, err)
			}
			applied, err := repo.Apply(ctx, cmd)
			require.NoError(t, err)
			require.True(t, applied.Applied)
			replay, err := repo.Apply(ctx, cmd)
			require.NoError(t, err)
			require.False(t, replay.Applied)
			// A later quota window must retain its own usage. Force a failure
			// after all refund updates to verify the whole transition rolls back.
			_, err = db.Exec(`
				UPDATE api_keys SET window_5h_start=NOW()+INTERVAL '1 day',usage_5h=8 WHERE id=7;
				UPDATE accounts SET extra=extra||'{"quota_daily_start":"2099-01-01T00:00:00Z","quota_daily_used":10}'::jsonb WHERE id=3;
				ALTER TABLE usage_logs ADD CONSTRAINT fixture_reject_refund CHECK (refunded_at IS NULL);
			`)
			require.NoError(t, err)
			refunded, err := repo.RefundMetasoImageCharge(ctx, task)
			require.Error(t, err)
			require.False(t, refunded)
			var lockedQuota, lockedAccount float64
			require.NoError(t, db.QueryRow(`SELECT quota_used FROM api_keys WHERE id=7`).Scan(&lockedQuota))
			require.NoError(t, db.QueryRow(`SELECT (extra->>'quota_used')::numeric FROM accounts WHERE id=3`).Scan(&lockedAccount))
			require.Equal(t, 3.5, lockedQuota)
			require.Equal(t, 6.5, lockedAccount)
			lockedSummary, err := quota.Summary(ctx, 1, 1)
			require.NoError(t, err)
			require.EqualValues(t, 1, lockedSummary.Images.Reserved)
			_, err = db.Exec(`ALTER TABLE usage_logs DROP CONSTRAINT fixture_reject_refund`)
			require.NoError(t, err)
			var refunds atomic.Int32
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Go(func() {
					refunded, err := repo.RefundMetasoImageCharge(ctx, task)
					if err != nil {
						t.Error(err)
					}
					if refunded {
						refunds.Add(1)
					}
				})
			}
			wg.Wait()
			require.EqualValues(t, 1, refunds.Load())
			s, err := quota.Summary(ctx, 1, 1)
			require.NoError(t, err)
			require.EqualValues(t, 1, s.Images.Available)
			var balance, usage, cost, refundedCredits float64
			require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
			require.NoError(t, db.QueryRow(`SELECT daily_usage_usd FROM user_subscriptions WHERE id=4`).Scan(&usage))
			require.NoError(t, db.QueryRow(`SELECT actual_cost,refunded_credits FROM usage_logs WHERE request_id='request-1'`).Scan(&cost, &refundedCredits))
			require.Equal(t, 100.0, balance)
			require.Equal(t, 5.0, usage)
			require.Zero(t, cost)
			require.Equal(t, 2.5, refundedCredits)
			var quotaUsed, fiveHours, oneDay, sevenDays, total, daily, weekly float64
			var state string
			require.NoError(t, db.QueryRow(`SELECT quota_used,usage_5h,usage_1d,usage_7d,status FROM api_keys WHERE id=7`).
				Scan(&quotaUsed, &fiveHours, &oneDay, &sevenDays, &state))
			require.Equal(t, []float64{1, 8, 0, 0}, []float64{quotaUsed, fiveHours, oneDay, sevenDays})
			require.Equal(t, "active", state)
			require.NoError(t, db.QueryRow(`SELECT (extra->>'quota_used')::numeric,(extra->>'quota_daily_used')::numeric,(extra->>'quota_weekly_used')::numeric FROM accounts WHERE id=3`).
				Scan(&total, &daily, &weekly))
			require.Equal(t, []float64{5, 10, 3}, []float64{total, daily, weekly})
		})
	}
}

func metasoImageTestLedger(t *testing.T) (*sql.DB, service.OrganizationMediaQuotaRepository) {
	t.Helper()
	db, quota := mediaQuotaTestDB(t)
	_, err := db.Exec(`
		DROP TABLE media_task_charges;
		ALTER TABLE users ADD COLUMN balance NUMERIC DEFAULT 100, ADD COLUMN updated_at TIMESTAMPTZ;
		CREATE TABLE usage_logs(request_id TEXT,api_key_id BIGINT,total_cost NUMERIC,actual_cost NUMERIC,account_stats_cost NUMERIC);
		CREATE TABLE usage_billing_dedup(id BIGSERIAL PRIMARY KEY,request_id TEXT,api_key_id BIGINT,request_fingerprint TEXT,UNIQUE(request_id,api_key_id));
		CREATE TABLE usage_billing_dedup_archive(request_id TEXT,api_key_id BIGINT,request_fingerprint TEXT);
	`)
	require.NoError(t, err)
	for _, migration := range []string{"057_add_idempotency_records.sql", "191_media_task_charges.sql", "195_usage_logs_refund.sql", "251_compshare_h3_settlement.sql"} {
		body, err := os.ReadFile("../../migrations/" + migration)
		require.NoError(t, err)
		_, err = db.Exec(string(body))
		require.NoError(t, err)
	}
	return db, quota
}

func TestMetasoImagePostgresReceiptAndCompletion(t *testing.T) {
	ctx := context.Background()
	db, quota := metasoImageTestLedger(t)
	_, err := quota.Grant(ctx, 1, mediaGrant("image-completion", 1, 0))
	require.NoError(t, err)
	claim := mediaClaim("original-request", "image", 1)
	claim.Model = service.MetasoImageModel
	_, err = quota.Reserve(ctx, claim)
	require.NoError(t, err)
	task := &service.MetasoMediaTask{
		Key: service.OpenAIImageTaskSessionHash("task-1", 1, 7), TaskID: "task-1", UserID: 1, APIKeyID: 7,
		QuotaRequestID: claim.RequestID, RequestID: "provider-request-1", SubmissionKey: "fixture-submission",
		PayloadHash: "fixture-payload", CreatedAt: time.Now().UTC(), BillingPending: true,
	}
	repo := &usageBillingRepository{db: db}
	const ttl = 7 * 24 * time.Hour
	saved, err := repo.SaveMetasoImageReceipt(ctx, task, ttl)
	require.NoError(t, err)
	require.Equal(t, task, saved)
	// A separate repository instance can recover both indexes and the unpushed
	// work from PostgreSQL alone.
	repo = &usageBillingRepository{db: db}
	found, err := repo.GetMetasoImageReceipt(ctx, "", task.SubmissionKey)
	require.NoError(t, err)
	require.Equal(t, saved, found)
	pending, err := repo.PendingMetasoImageReceipts(ctx, 32)
	require.NoError(t, err)
	require.Equal(t, []*service.MetasoMediaTask{saved}, pending)
	require.NoError(t, quota.Bind(ctx, claim.UserID, claim.RequestID, task.TaskID))
	require.NoError(t, quota.Settle(ctx, claim.UserID, claim.RequestID, task.TaskID, 0, "submission_rejected"))
	reservation, err := quota.Reserve(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "submitted", reservation.Status)

	out := service.MetasoImageTaskResponse{ID: task.TaskID, TaskID: task.TaskID, Status: "completed"}
	_, err = repo.CompleteMetasoImage(ctx, task, out, ttl)
	require.ErrorIs(t, err, service.ErrMediaQuotaConflict)
	key := service.OpenAIImageTaskChargeHash(task.TaskID, task.UserID, task.APIKeyID)
	cmd := &service.UsageBillingCommand{RequestID: task.RequestID, UserID: task.UserID, APIKeyID: task.APIKeyID, BalanceCost: 2.5,
		MetasoImageCharge: &service.MediaTaskChargeCommand{TaskKey: key, TaskID: task.TaskID, UserID: task.UserID, APIKeyID: task.APIKeyID,
			Credits: 2.5, RequestID: task.RequestID, QuotaRequestID: task.QuotaRequestID}}
	applied, err := repo.Apply(ctx, cmd)
	require.NoError(t, err)
	require.True(t, applied.Applied)
	_, err = db.Exec(`ALTER TABLE idempotency_records ADD CONSTRAINT fixture_no_completion CHECK (response_body NOT LIKE '%"Completed"%')`)
	require.NoError(t, err)
	_, err = repo.CompleteMetasoImage(ctx, task, out, ttl)
	require.Error(t, err)
	summary, err := quota.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, summary.Images.Reserved)
	require.Zero(t, summary.Images.Consumed)
	_, err = db.Exec(`ALTER TABLE idempotency_records DROP CONSTRAINT fixture_no_completion`)
	require.NoError(t, err)

	completed, err := repo.CompleteMetasoImage(ctx, task, out, ttl)
	require.NoError(t, err)
	require.Equal(t, &out, completed.Completed)
	// An older enqueue acknowledgement cannot clear the completion cleanup.
	require.NoError(t, repo.MarkMetasoImageReceiptSynced(ctx, saved))
	pending, err = repo.PendingMetasoImageReceipts(ctx, 32)
	require.NoError(t, err)
	require.Equal(t, []*service.MetasoMediaTask{completed}, pending)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			refunded, err := repo.RefundMetasoImageCharge(ctx, task)
			if refunded || !errors.Is(err, service.ErrMetasoImageAlreadyCompleted) {
				t.Errorf("conflicting refund returned %v, %v", refunded, err)
			}
		})
	}
	wg.Wait()
	var balance float64
	var status string
	var refunded bool
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.NoError(t, db.QueryRow(`SELECT settled_status,refunded_at IS NOT NULL FROM media_task_charges WHERE task_key=$1`, key).Scan(&status, &refunded))
	require.Equal(t, 97.5, balance)
	require.Equal(t, "succeeded", status)
	require.False(t, refunded)
	summary, err = quota.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.Zero(t, summary.Images.Reserved)
	require.EqualValues(t, 1, summary.Images.Consumed)
	require.NoError(t, repo.MarkMetasoImageReceiptSynced(ctx, completed))
	pending, err = repo.PendingMetasoImageReceipts(ctx, 32)
	require.NoError(t, err)
	require.Empty(t, pending)
}

type unavailableMetasoImageAccount struct{ service.AccountRepository }

func (unavailableMetasoImageAccount) GetByID(context.Context, int64) (*service.Account, error) {
	return nil, errors.New("fixture account temporarily unavailable")
}

func TestMetasoImagePostgresRecoveredTerminalsDoNotStarveReconciliation(t *testing.T) {
	ctx := context.Background()
	db, quota := metasoImageTestLedger(t)
	repo := &usageBillingRepository{db: db}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := &gatewayCache{rdb: client}
	gateway := service.NewOpenAIGatewayService(unavailableMetasoImageAccount{}, nil, repo, nil, nil, nil, store,
		&config.Config{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	now := time.Now()
	const ttl = 7 * 24 * time.Hour
	save := func(id string, created time.Time, quotaID string) *service.MetasoMediaTask {
		t.Helper()
		task := &service.MetasoMediaTask{Key: service.OpenAIImageTaskSessionHash(id, 1, 7), TaskID: id,
			UserID: 1, APIKeyID: 7, AccountID: 3, CreatedAt: created, RequestID: id, SubmissionKey: "submit-" + id,
			Lease: service.MetasoMediaLease{UID: "fixture-uid", ID: "lease-" + id}, QuotaRequestID: quotaID, BillingPending: true}
		stored, err := repo.SaveMetasoImageReceipt(ctx, task, ttl)
		require.NoError(t, err)
		return stored
	}
	oldTasks := make([]*service.MetasoMediaTask, 35)
	for i := range oldTasks {
		task := save(fmt.Sprintf("closed-%02d", i), now.Add(-2*time.Hour), "")
		task.Failed, task.Settled, task.RefundPending = &service.MetasoImageFailure{Code: "image_generation_failed"}, true, true
		refunded, err := repo.RefundMetasoImageCharge(ctx, task)
		require.NoError(t, err)
		require.False(t, refunded, "the old fixture has no monetary charge")
		oldTasks[i] = task
	}
	pending, err := repo.PendingMetasoImageReceipts(ctx, 32)
	require.NoError(t, err)
	require.Len(t, pending, 32)
	// An old enqueue acknowledgement cannot clear the newly committed refund cleanup.
	stale := *oldTasks[0]
	stale.Settled = false
	require.NoError(t, repo.MarkMetasoImageReceiptSynced(ctx, &stale))
	first, err := repo.PendingMetasoImageReceipts(ctx, 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, oldTasks[0].Key, first[0].Key)
	for _, task := range oldTasks[:33] {
		out, _, err := gateway.LookupMetasoImageTask(ctx, nil, task.TaskID, task.UserID, task.APIKeyID)
		require.NoError(t, err)
		require.Equal(t, "failed", out.Status)
		cached, err := store.GetMetasoImageSubmission(ctx, task.SubmissionKey)
		require.NoError(t, err)
		require.True(t, cached.ReadyToDequeue())
	}
	due, err := store.DueMetasoMediaTasks(ctx, now, 32)
	require.NoError(t, err)
	require.Empty(t, due, "recovering 35 settled tasks must not fill a polling batch")
	pending, err = repo.PendingMetasoImageReceipts(ctx, 32)
	require.NoError(t, err)
	require.Len(t, pending, 2, "the last two receipts will be restored by the background worker")

	orphan := save("orphan", now.Add(-time.Hour), "")
	orphan.Failed = &service.MetasoImageFailure{Code: "image_wait_expired"}
	_, err = repo.RefundMetasoImageCharge(ctx, orphan)
	require.NoError(t, err)
	out, _, err := gateway.LookupMetasoImageTask(ctx, nil, orphan.TaskID, orphan.UserID, orphan.APIKeyID)
	require.NoError(t, err)
	require.Equal(t, "failed", out.Status)

	_, err = quota.Grant(ctx, 1, mediaGrant("image-refund-after-restore", 1, 0))
	require.NoError(t, err)
	claim := mediaClaim("paid-timeout", "image", 1)
	claim.Model = service.MetasoImageModel
	_, err = quota.Reserve(ctx, claim)
	require.NoError(t, err)
	expired := save("paid-timeout", now.Add(-16*time.Minute), claim.RequestID)
	require.NoError(t, quota.Bind(ctx, 1, claim.RequestID, expired.TaskID))
	chargeKey := service.OpenAIImageTaskChargeHash(expired.TaskID, 1, 7)
	_, err = repo.Apply(ctx, &service.UsageBillingCommand{RequestID: expired.RequestID, UserID: 1, APIKeyID: 7, BalanceCost: 2.5,
		MetasoImageCharge: &service.MediaTaskChargeCommand{TaskKey: chargeKey, TaskID: expired.TaskID, UserID: 1, APIKeyID: 7,
			Credits: 2.5, RequestID: expired.RequestID, QuotaRequestID: claim.RequestID}})
	require.NoError(t, err)
	var balance float64
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.Equal(t, 97.5, balance)
	active := save("active", now.Add(-time.Minute), "")
	for _, task := range []*service.MetasoMediaTask{expired, active} {
		_, err := store.TrackMetasoMediaTask(ctx, task, now, ttl)
		require.NoError(t, err)
		require.NoError(t, repo.MarkMetasoImageReceiptSynced(ctx, task))
	}
	due, err = store.DueMetasoMediaTasks(ctx, now, 32)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{orphan.Key, expired.Key, active.Key}, due)

	gateway.StartMetasoMediaReconciliation(quota, nil)
	t.Cleanup(gateway.StopMetasoMediaReconciliation)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		due, err := store.DueMetasoMediaTasks(ctx, time.Now(), 32)
		assert.NoError(c, err)
		assert.Empty(c, due)
		cached, err := store.GetMetasoMediaTask(ctx, expired.Key)
		if assert.NoError(c, err) && assert.NotNil(c, cached) && assert.NotNil(c, cached.Failed) {
			assert.Equal(c, "image_wait_expired", cached.Failed.Code)
			assert.False(c, cached.RefundPending)
		}
	}, 15*time.Second, 100*time.Millisecond)
	for _, task := range []*service.MetasoMediaTask{orphan, expired, active} {
		at, err := client.ZScore(ctx, metasoMediaDueKey, task.Key).Result()
		require.NoError(t, err)
		require.Greater(t, at, float64(now.UnixMilli()))
	}
	for _, task := range oldTasks[33:] {
		cached, err := store.GetMetasoImageSubmission(ctx, task.SubmissionKey)
		require.NoError(t, err)
		require.NotNil(t, cached)
		require.True(t, cached.ReadyToDequeue())
	}
	var refunds int
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM media_task_charges WHERE task_key=$1 AND refunded_credits=2.5`, chargeKey).Scan(&refunds))
	require.Equal(t, 100.0, balance)
	require.Equal(t, 1, refunds)
	summary, err := quota.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, summary.Images.Available)
	require.Zero(t, summary.Images.Reserved)
}
