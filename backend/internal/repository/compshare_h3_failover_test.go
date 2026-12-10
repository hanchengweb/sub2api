//go:build unit

package repository

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// 换家的账目链：第一家的预留（余额与组织视频秒数配额）整笔释放，第二家只扣一次。
// 与网关一致：先以 submission_failover 结算第一笔，再以另一个请求号重新预留。
// 个人账户只走余额；组织账户同时走余额与秒数配额，且配额刚好够一次，第一笔不释放第二笔就会预留失败。
func TestCompShareH3FailoverChainReleasesFirstReservationAndChargesSecondOnce(t *testing.T) {
	for _, mode := range []string{"personal balance", "organization quota"} {
		newFixture := func(t *testing.T) h3QuotaFixture {
			if mode == "organization quota" {
				return newH3QuotaFixture(t, 4) // 刚好一次的秒数
			}
			db := compShareH3PostgresTestDB(t)
			return h3QuotaFixture{db: db, repo: &usageBillingRepository{db: db}, quota: &organizationMediaQuotaRepository{db: db}}
		}
		quotaReserved := func(n int64) int64 {
			if mode == "organization quota" {
				return n
			}
			return 0
		}
		refunded := func(t *testing.T, f h3QuotaFixture, id string) float64 {
			t.Helper()
			var amount float64
			require.NoError(t, f.db.QueryRow(`SELECT COALESCE(refunded_credits,0) FROM usage_logs WHERE request_id=$1`, id).Scan(&amount))
			return amount
		}

		t.Run(mode+": failover then second vendor succeeds", func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			first, second := h3QuotaCommand("csh3-chain-first", 4), h3QuotaCommand("csh3-chain-second", 4)

			f.apply(t, first)
			require.Equal(t, 960.0, f.balance(t))
			f.checkQuota(t, quotaReserved(4), 0)
			claimed, err := f.repo.ClaimCompShareH3(ctx, first.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)

			refund, err := f.repo.SettleCompShareH3(ctx, first.RequestID, 1, 7, "submission_failover", "", 0)
			require.NoError(t, err)
			require.Equal(t, 40.0, refund, "the first reservation is released in full")
			require.Equal(t, 1000.0, f.balance(t))
			f.checkQuota(t, 0, 0)
			require.Equal(t, 40.0, refunded(t, f, first.RequestID))

			f.apply(t, second)
			require.Equal(t, 960.0, f.balance(t), "the second vendor is charged exactly once")
			f.checkQuota(t, quotaReserved(4), 0)
			claimed, err = f.repo.ClaimCompShareH3(ctx, second.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)
			require.NoError(t, f.repo.BindCompShareH3(ctx, second.RequestID, "provider-second"))

			// 重放第一笔的结算：不得重复退款。
			for _, status := range []string{"submission_failover", "submission_rejected"} {
				refund, err = f.repo.SettleCompShareH3(ctx, first.RequestID, 1, 7, status, "", 0)
				require.NoError(t, err)
				require.Zero(t, refund, "a settled reservation must not refund twice (%s)", status)
			}
			require.Equal(t, 960.0, f.balance(t))
			f.checkQuota(t, quotaReserved(4), 0)
			require.Equal(t, 40.0, refunded(t, f, first.RequestID))

			refund, err = f.repo.SettleCompShareH3(ctx, second.RequestID, 1, 7, "succeeded", "4K", 4)
			require.NoError(t, err)
			require.Zero(t, refund)
			require.Equal(t, 960.0, f.balance(t), "net charge is one order")
			f.checkQuota(t, 0, quotaReserved(4))
			require.Zero(t, refunded(t, f, second.RequestID))
		})

		t.Run(mode+": both vendors reject and everything is refunded", func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			first, second := h3QuotaCommand("csh3-chain-first", 4), h3QuotaCommand("csh3-chain-second", 4)

			f.apply(t, first)
			claimed, err := f.repo.ClaimCompShareH3(ctx, first.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)
			refund, err := f.repo.SettleCompShareH3(ctx, first.RequestID, 1, 7, "submission_failover", "", 0)
			require.NoError(t, err)
			require.Equal(t, 40.0, refund)
			require.Equal(t, 1000.0, f.balance(t))

			f.apply(t, second)
			require.Equal(t, 960.0, f.balance(t))
			claimed, err = f.repo.ClaimCompShareH3(ctx, second.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)
			refund, err = f.repo.SettleCompShareH3(ctx, second.RequestID, 1, 7, "submission_rejected", "", 0)
			require.NoError(t, err)
			require.Equal(t, 40.0, refund, "the last rejection is refunded in full as well")

			require.Equal(t, 1000.0, f.balance(t), "the user pays nothing when every vendor rejects")
			f.checkQuota(t, 0, 0)
			require.Equal(t, 40.0, refunded(t, f, first.RequestID))
			require.Equal(t, 40.0, refunded(t, f, second.RequestID))
			var open int
			require.NoError(t, f.db.QueryRow(`SELECT count(*) FROM media_task_charges WHERE settled_at IS NULL`).Scan(&open))
			require.Zero(t, open, "no reservation stays open")
		})
	}
}
