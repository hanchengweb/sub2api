//go:build unit

package repository

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 真实 PostgreSQL（H3_TEST_POSTGRES_DSN 指向一次性夹具）：线路回执的组织额度预留、认领、失败整笔退款只一次、成功结算一次。
// 线路由运营配置之后，预留的 model 一律是用户可见的 MiniMax-H3，线路只记在快照的 line 字段里；
// 旧名（Line 为空）的快照里没有 line 字段。上线前按线路名预留、仍在途的任务结算时仍认。
func TestCompShareH3LinesQuotaModelRefundAndSettlement(t *testing.T) {
	for _, line := range []string{"", service.H3LineCompShareModel, service.H3LineMetasoModel} {
		wantModel := service.CompShareH3Model
		name := "legacy"
		if line != "" {
			name = line
		}
		reservationModel := func(t *testing.T, f h3QuotaFixture, id string) string {
			t.Helper()
			var model string
			require.NoError(t, f.db.QueryRow(`SELECT model FROM organization_media_reservations WHERE request_id=$1`, id).Scan(&model))
			return model
		}
		snapshotLine := func(t *testing.T, f h3QuotaFixture, id string) sql.NullString {
			t.Helper()
			var got sql.NullString
			require.NoError(t, f.db.QueryRow(`SELECT h3_snapshot->>'line' FROM media_task_charges WHERE request_id=$1`, id).Scan(&got))
			return got
		}
		refunded := func(t *testing.T, f h3QuotaFixture, id string) float64 {
			t.Helper()
			var amount float64
			require.NoError(t, f.db.QueryRow(`SELECT COALESCE(refunded_credits,0) FROM usage_logs WHERE request_id=$1`, id).Scan(&amount))
			return amount
		}

		t.Run(name+": rejection refunds the whole reservation exactly once", func(t *testing.T) {
			f := newH3QuotaFixture(t, 4)
			ctx := context.Background()
			cmd := h3QuotaCommand("csh3-line-reject", 4)
			cmd.CompShareH3.Line = line

			f.apply(t, cmd)

			require.Equal(t, 960.0, f.balance(t))
			f.checkQuota(t, 4, 0)
			require.Equal(t, wantModel, reservationModel(t, f, cmd.RequestID))
			got := snapshotLine(t, f, cmd.RequestID)
			require.Equal(t, line != "", got.Valid, "only line receipts carry a line field")
			require.Equal(t, line, got.String)
			claimed, err := f.repo.ClaimCompShareH3(ctx, cmd.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)

			refund, err := f.repo.SettleCompShareH3(ctx, cmd.RequestID, 1, 7, "submission_rejected", "", 0)
			require.NoError(t, err)
			require.Equal(t, 40.0, refund)
			require.Equal(t, 1000.0, f.balance(t))
			f.checkQuota(t, 0, 0)
			for _, status := range []string{"submission_rejected", "submission_failover", "failed"} {
				again, err := f.repo.SettleCompShareH3(ctx, cmd.RequestID, 1, 7, status, "", 0)
				require.NoError(t, err)
				require.Zero(t, again, "a settled reservation never refunds twice (%s)", status)
			}
			require.Equal(t, 1000.0, f.balance(t))
			require.Equal(t, 40.0, refunded(t, f, cmd.RequestID))
		})

		t.Run(name+": success settles once and keeps the quota consumed", func(t *testing.T) {
			f := newH3QuotaFixture(t, 4)
			ctx := context.Background()
			cmd := h3QuotaCommand("csh3-line-ok", 4)
			cmd.CompShareH3.Line = line
			f.apply(t, cmd)
			claimed, err := f.repo.ClaimCompShareH3(ctx, cmd.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)
			require.NoError(t, f.repo.BindCompShareH3(ctx, cmd.RequestID, "provider-task"))

			for i := 0; i < 2; i++ {
				refund, err := f.repo.SettleCompShareH3(ctx, cmd.RequestID, 1, 7, "succeeded", "4K", 4)
				require.NoError(t, err)
				require.Zero(t, refund)
			}

			require.Equal(t, 960.0, f.balance(t), "the net charge is one order")
			f.checkQuota(t, 0, 4)
			require.Zero(t, refunded(t, f, cmd.RequestID))
		})

		t.Run(name+": a reservation recorded under another model name fails closed", func(t *testing.T) {
			f := newH3QuotaFixture(t, 4)
			cmd := h3QuotaCommand("csh3-line-tampered", 4)
			cmd.CompShareH3.Line = line
			f.apply(t, cmd)
			other := service.H3LineMetasoModel
			if line == service.H3LineMetasoModel {
				other = service.H3LineCompShareModel
			}
			_, err := f.db.Exec(`UPDATE organization_media_reservations SET model=$2 WHERE request_id=$1`, cmd.RequestID, other)
			require.NoError(t, err)

			claimed, err := f.repo.ClaimCompShareH3(context.Background(), cmd.RequestID)

			require.False(t, claimed)
			require.ErrorIs(t, err, service.ErrMediaQuotaConflict)
		})

		if line == "" {
			continue
		}
		t.Run(name+": a task reserved under the line name before the policy existed still claims and settles", func(t *testing.T) {
			f := newH3QuotaFixture(t, 4)
			ctx := context.Background()
			cmd := h3QuotaCommand("csh3-line-inflight", 4)
			cmd.CompShareH3.Line = line
			f.apply(t, cmd)
			_, err := f.db.Exec(`UPDATE organization_media_reservations SET model=$2 WHERE request_id=$1`, cmd.RequestID, line)
			require.NoError(t, err)

			claimed, err := f.repo.ClaimCompShareH3(ctx, cmd.RequestID)
			require.NoError(t, err)
			require.True(t, claimed)
			require.NoError(t, f.repo.BindCompShareH3(ctx, cmd.RequestID, "provider-task"))
			refund, err := f.repo.SettleCompShareH3(ctx, cmd.RequestID, 1, 7, "succeeded", "4K", 4)

			require.NoError(t, err)
			require.Zero(t, refund)
			f.checkQuota(t, 0, 4)
		})
	}
}

// 预留里存的模型名与回执的对应关系（不需要数据库）：新预留是 MiniMax-H3；上线前的线路回执存的是线路名，仍认；别的线路名不认。
func TestH3QuotaModelMatches(t *testing.T) {
	legacy := &service.CompShareH3Snapshot{}
	metaso := &service.CompShareH3Snapshot{Line: service.H3LineMetasoModel}

	require.True(t, h3QuotaModelMatches(service.CompShareH3Model, legacy))
	require.False(t, h3QuotaModelMatches(service.H3LineMetasoModel, legacy), "a legacy receipt never matches a line name")
	require.True(t, h3QuotaModelMatches(service.CompShareH3Model, metaso))
	require.True(t, h3QuotaModelMatches(service.H3LineMetasoModel, metaso), "reserved before the policy existed")
	require.False(t, h3QuotaModelMatches(service.H3LineCompShareModel, metaso), "the other line's name is never accepted")
	require.False(t, h3QuotaModelMatches("kling-v3", metaso))
	require.False(t, h3QuotaModelMatches("", metaso))
}
