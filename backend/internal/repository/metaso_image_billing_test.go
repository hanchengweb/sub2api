package repository

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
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
			`)
			require.NoError(t, err)
			for _, migration := range []string{"191_media_task_charges.sql", "192_toapis_task_webhook.sql", "195_usage_logs_refund.sql", "251_compshare_h3_settlement.sql"} {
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
			cmd := &service.UsageBillingCommand{RequestID: "request-1", UserID: 1, APIKeyID: 7, AccountID: 3,
				MetasoImageCharge: &service.MediaTaskChargeCommand{TaskKey: key, TaskID: "task-1", UserID: 1, APIKeyID: 7, Credits: 2.5, RequestID: "request-1"}}
			if payment == "subscription" {
				id := int64(4)
				cmd.SubscriptionID, cmd.SubscriptionCost = &id, 2.5
			} else {
				cmd.BalanceCost = 2.5
			}
			applied, err := repo.Apply(ctx, cmd)
			require.NoError(t, err)
			require.True(t, applied.Applied)
			replay, err := repo.Apply(ctx, cmd)
			require.NoError(t, err)
			require.False(t, replay.Applied)
			var refunds atomic.Int32
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Go(func() {
					refunded, err := repo.RefundMetasoImageCharge(ctx, key)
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
			require.NoError(t, quota.Settle(ctx, 1, "", "task-1", 0, "provider_failure"))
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
		})
	}
}
