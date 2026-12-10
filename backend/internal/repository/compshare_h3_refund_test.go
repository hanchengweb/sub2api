//go:build unit

package repository

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/h3refund"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 退款工具对真实 PostgreSQL 的测试：库、表与迁移用 compShareH3PostgresTestDB 那套一次性夹具。
// 夹具没配好时 compShareH3PostgresTestDB 会 SKIP，评审时以 PASS 为准。

var _ service.CompShareH3RefundBilling = (*usageBillingRepository)(nil)

type recordingAuthCache struct {
	mu    sync.Mutex
	users []int64
}

func (r *recordingAuthCache) InvalidateAuthCacheByUserID(_ context.Context, userID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users = append(r.users, userID)
}

func (r *recordingAuthCache) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.users)
}

type h3RefundHarness struct {
	h3QuotaFixture
	auth      *recordingAuthCache
	refunder  *service.CompShareH3Refunder
	refunders h3refund.Refunder
}

func newH3RefundHarness(f h3QuotaFixture) *h3RefundHarness {
	auth := &recordingAuthCache{}
	refunder := service.NewCompShareH3Refunder(f.repo, nil, nil, nil, auth)
	return &h3RefundHarness{h3QuotaFixture: f, auth: auth, refunder: refunder, refunders: refunder}
}

func h3RefundEntry(cmd *service.UsageBillingCommand, org bool) h3refund.Entry {
	s := cmd.CompShareH3
	return h3refund.Entry{RequestID: cmd.RequestID, UserID: s.UserID, APIKeyID: s.APIKeyID, AccountID: s.AccountID,
		Resolution: "4k", Seconds: s.Duration, Credits: s.Credits, OrgQuota: org}
}

func (h *h3RefundHarness) run(t *testing.T, r h3refund.Refunder, entries []h3refund.Entry, opts h3refund.Options) (*h3refund.Summary, string) {
	t.Helper()
	var out bytes.Buffer
	summary, err := h3refund.Run(context.Background(), entries, r, opts, &out)
	require.NoError(t, err)
	return summary, out.String()
}

type h3Ledgers struct {
	balance, keyQuotaUsed, accountQuotaUsed float64
	orgReserved, orgConsumed                int64
}

func (h *h3RefundHarness) ledgers(t *testing.T) h3Ledgers {
	t.Helper()
	var l h3Ledgers
	require.NoError(t, h.db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&l.balance))
	require.NoError(t, h.db.QueryRow(`SELECT quota_used FROM api_keys WHERE id=7`).Scan(&l.keyQuotaUsed))
	require.NoError(t, h.db.QueryRow(`SELECT COALESCE((extra->>'quota_used')::numeric,0) FROM accounts WHERE id=18`).Scan(&l.accountQuotaUsed))
	require.NoError(t, h.db.QueryRow(`SELECT COALESCE(sum(reserved),0),COALESCE(sum(consumed),0) FROM organization_media_lots WHERE kind='video'`).Scan(&l.orgReserved, &l.orgConsumed))
	return l
}

func (h *h3RefundHarness) receipt(t *testing.T, id string) (settled bool, status string, refunded float64) {
	t.Helper()
	require.NoError(t, h.db.QueryRow(`SELECT settled_at IS NOT NULL,COALESCE(settled_status,''),COALESCE(refunded_credits,0) FROM media_task_charges WHERE request_id=$1`, id).Scan(&settled, &status, &refunded))
	return
}

func TestH3RefundOrgQuotaChainRefundsBalanceAndQuotaTogether(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	cmd := h3QuotaCommand("csh3-refund-org", 6)
	h.apply(t, cmd)
	held := h.ledgers(t)
	require.Equal(t, 940.0, held.balance)
	require.Equal(t, 60.0, held.keyQuotaUsed)
	require.Equal(t, 30.0, held.accountQuotaUsed)
	require.Equal(t, int64(6), held.orgReserved)
	entries := []h3refund.Entry{h3RefundEntry(cmd, true)}

	// 空跑：读得到、算得出，但库里一个字都不变。
	summary, out := h.run(t, h.refunders, entries, h3refund.Options{})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeWillRefund])
	require.Equal(t, held, h.ledgers(t))
	settled, _, _ := h.receipt(t, cmd.RequestID)
	require.False(t, settled)
	require.Zero(t, h.auth.calls())
	require.Contains(t, out, "余额 940.0000 -> 1000.0000（预计）")
	require.Contains(t, out, "用户视频额度预留中 6 -> 0 秒（预计）")

	// 执行：个人余额、密钥额度、账号额度、组织额度预留、用量记录在同一事务里一起退回。
	summary, out = h.run(t, h.refunders, entries, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeRefunded])
	require.False(t, summary.NeedsAttention())
	require.InDelta(t, 60.0, summary.BalanceTotal, 0.000001)
	require.Equal(t, int64(6), summary.OrgSecondsTotal)
	require.Equal(t, h3Ledgers{balance: 1000}, h.ledgers(t), "organization seconds go back to the pool, not to consumed")
	settled, status, refunded := h.receipt(t, cmd.RequestID)
	require.True(t, settled)
	require.Equal(t, "submission_rejected", status)
	require.InDelta(t, 60.0, refunded, 0.000001)
	var usageRefund float64
	require.NoError(t, h.db.QueryRow(`SELECT refunded_credits FROM usage_logs WHERE request_id=$1`, cmd.RequestID).Scan(&usageRefund))
	require.InDelta(t, 60.0, usageRefund, 0.000001)
	var reservationStatus, measurement string
	require.NoError(t, h.db.QueryRow(`SELECT status,measurement FROM organization_media_reservations WHERE request_id=$1`, cmd.RequestID).Scan(&reservationStatus, &measurement))
	require.Equal(t, "failed", reservationStatus)
	require.Equal(t, "submission_rejected", measurement)
	require.Equal(t, 1, h.auth.calls(), "auth snapshot cache is cleared once for the refunded user")
	require.Contains(t, out, "余额 940.0000 -> 1000.0000（实际）")
	require.Contains(t, out, "用户视频额度预留中 6 -> 0 秒（实际）")
	require.Contains(t, out, "这笔预留状态 reserved -> failed")
	require.Contains(t, out, "密钥额度已用: 60.0000 -> 0.0000  账号额度已用: 30.0000 -> 0.0000")
	require.Contains(t, out, "合计（已退）")
}

func TestH3RefundPersonalBalanceChainHasNoOrgSide(t *testing.T) {
	db := compShareH3PostgresTestDB(t)
	h := newH3RefundHarness(h3QuotaFixture{db: db, repo: &usageBillingRepository{db: db}, quota: &organizationMediaQuotaRepository{db: db}})
	cmd := h3QuotaCommand("csh3-refund-personal", 4)
	h.apply(t, cmd)
	require.Empty(t, cmd.CompShareH3.MediaQuotaRequestID)
	require.Equal(t, 960.0, h.ledgers(t).balance)

	summary, out := h.run(t, h.refunders, []h3refund.Entry{h3RefundEntry(cmd, false)}, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeRefunded])
	require.InDelta(t, 40.0, summary.BalanceTotal, 0.000001)
	require.Zero(t, summary.OrgSecondsTotal)
	require.Equal(t, h3Ledgers{balance: 1000}, h.ledgers(t))
	settled, status, refunded := h.receipt(t, cmd.RequestID)
	require.True(t, settled)
	require.Equal(t, "submission_rejected", status)
	require.InDelta(t, 40.0, refunded, 0.000001)
	var reservations int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM organization_media_reservations`).Scan(&reservations))
	require.Zero(t, reservations)
	require.Contains(t, out, "组织额度预留: -（这笔没有组织额度预留）")
	require.Contains(t, out, "余额 960.0000 -> 1000.0000（实际）")
}

func TestH3RefundRepeatRunRefundsOnce(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	cmd := h3QuotaCommand("csh3-refund-repeat", 6)
	h.apply(t, cmd)
	entries := []h3refund.Entry{h3RefundEntry(cmd, true)}
	h.run(t, h.refunders, entries, h3refund.Options{Execute: true})
	done := h.ledgers(t)
	require.Equal(t, h3Ledgers{balance: 1000}, done)

	summary, out := h.run(t, h.refunders, entries, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeSettled])
	require.Zero(t, summary.Counts[h3refund.OutcomeRefunded])
	require.Zero(t, summary.BalanceTotal)
	require.False(t, summary.NeedsAttention())
	require.Contains(t, out, "结果: 已结算，跳过")
	require.Equal(t, done, h.ledgers(t))
	require.Equal(t, 1, h.auth.calls(), "a skipped receipt touches no cache")

	// 绕过只读检查直接再退一次（模拟两个进程同时进到锁前）：事务内发现已结算，什么都不动。
	report, err := h.refunder.Refund(context.Background(), cmd.RequestID, 1, 7, service.CompShareH3SettleGuard{AccountID: 18, Credits: 60, Duration: 6, OrgQuota: true})
	require.NoError(t, err)
	require.True(t, report.AlreadySettled)
	require.Equal(t, done, h.ledgers(t))
	require.Equal(t, 1, h.auth.calls())
}

func TestH3RefundConcurrentRunsRefundOnce(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	cmd := h3QuotaCommand("csh3-refund-concurrent", 6)
	h.apply(t, cmd)
	guard := service.CompShareH3SettleGuard{AccountID: 18, Credits: 60, Duration: 6, OrgQuota: true}
	var refunded, skipped atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report, err := h.refunder.Refund(context.Background(), cmd.RequestID, 1, 7, guard)
			if err != nil {
				t.Errorf("refund: %v", err)
				return
			}
			if report.AlreadySettled {
				skipped.Add(1)
			} else {
				refunded.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), refunded.Load())
	require.Equal(t, int32(5), skipped.Load())
	require.Equal(t, h3Ledgers{balance: 1000}, h.ledgers(t))
}

func TestH3RefundSkipsAReceiptThatDoesNotMatchTheList(t *testing.T) {
	cases := map[string]func(e *h3refund.Entry){
		"list says another account": func(e *h3refund.Entry) { e.AccountID = 19 },
		"list says other credits":   func(e *h3refund.Entry) { e.Credits = 59.99 },
		"list says other seconds":   func(e *h3refund.Entry) { e.Seconds = 7 },
		"list says no org quota":    func(e *h3refund.Entry) { e.OrgQuota = false },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h := newH3RefundHarness(newH3QuotaFixture(t, 30))
			cmd := h3QuotaCommand("csh3-refund-mismatch", 6)
			h.apply(t, cmd)
			held := h.ledgers(t)
			entry := h3RefundEntry(cmd, true)
			mutate(&entry)
			summary, out := h.run(t, h.refunders, []h3refund.Entry{entry}, h3refund.Options{Execute: true})
			require.Equal(t, 1, summary.Counts[h3refund.OutcomeMismatch])
			require.True(t, summary.NeedsAttention())
			require.Contains(t, out, "结果: 不符，跳过")
			require.Equal(t, held, h.ledgers(t))
			settled, _, _ := h.receipt(t, cmd.RequestID)
			require.False(t, settled)
			require.Zero(t, h.auth.calls())
		})
	}
}

func TestH3RefundSkipsAReceiptThatAlreadyHasATaskID(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	cmd := h3QuotaCommand("csh3-refund-has-task", 6)
	h.apply(t, cmd)
	require.NoError(t, h.repo.BindCompShareH3(context.Background(), cmd.RequestID, "provider-task-1"))
	held := h.ledgers(t)
	summary, out := h.run(t, h.refunders, []h3refund.Entry{h3RefundEntry(cmd, true)}, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeMismatch])
	require.Contains(t, out, "回执已有任务号")
	require.Equal(t, held, h.ledgers(t))
}

// racingRefunder 在只读检查通过之后、结算事务开始之前，让网关抢先给这笔回执绑定任务号。
type racingRefunder struct {
	h3refund.Refunder
	race func()
}

func (r racingRefunder) Refund(ctx context.Context, id string, userID, keyID int64, guard service.CompShareH3SettleGuard) (*service.CompShareH3SettleReport, error) {
	r.race()
	return r.Refunder.Refund(ctx, id, userID, keyID, guard)
}

func TestH3RefundChecksTheListInsideTheLockNotOnlyBeforeIt(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	cmd := h3QuotaCommand("csh3-refund-race", 6)
	h.apply(t, cmd)
	held := h.ledgers(t)
	racer := racingRefunder{Refunder: h.refunders, race: func() {
		require.NoError(t, h.repo.BindCompShareH3(context.Background(), cmd.RequestID, "provider-task-raced"))
	}}
	summary, out := h.run(t, racer, []h3refund.Entry{h3RefundEntry(cmd, true)}, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeMismatch], "the pre-check passed; only the in-lock check can catch this")
	require.Zero(t, summary.Counts[h3refund.OutcomeFailed])
	require.Contains(t, out, "锁内核对不符")
	require.Equal(t, held.balance, h.ledgers(t).balance)
	require.Equal(t, held.orgReserved, h.ledgers(t).orgReserved)
	settled, _, _ := h.receipt(t, cmd.RequestID)
	require.False(t, settled)
	require.Zero(t, h.auth.calls())
}

func TestH3RefundGuardRejectsDirectCallsWithAWrongList(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	cmd := h3QuotaCommand("csh3-refund-direct", 6)
	h.apply(t, cmd)
	held := h.ledgers(t)
	_, err := h.refunder.Refund(context.Background(), cmd.RequestID, 1, 7, service.CompShareH3SettleGuard{AccountID: 99, Credits: 60, Duration: 6, OrgQuota: true})
	var guardErr *service.CompShareH3GuardError
	require.ErrorAs(t, err, &guardErr)
	require.Equal(t, held, h.ledgers(t))
	_, err = h.refunder.Refund(context.Background(), "csh3-no-such-receipt", 1, 7, service.CompShareH3SettleGuard{AccountID: 18, Credits: 60, Duration: 6})
	require.ErrorAs(t, err, &guardErr)
	_, err = h.refunder.Refund(context.Background(), cmd.RequestID, 2, 7, service.CompShareH3SettleGuard{AccountID: 18, Credits: 60, Duration: 6, OrgQuota: true})
	require.ErrorAs(t, err, &guardErr, "the receipt must belong to the user and key named in the list")
}

func TestH3RefundMidRunFailureLeavesCompletedOrdersAndResumes(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	var entries []h3refund.Entry
	for i, seconds := range []int{4, 5, 6} {
		cmd := h3QuotaCommand(fmt.Sprintf("csh3-refund-resume-%d", i+1), seconds)
		h.apply(t, cmd)
		entries = append(entries, h3RefundEntry(cmd, true))
	}
	require.Equal(t, h3Ledgers{balance: 850, keyQuotaUsed: 150, accountQuotaUsed: 75, orgReserved: 15}, h.ledgers(t))
	// 第二笔的用量记录更新会被库拒绝：结算事务整体回滚，第一笔已提交、第三笔不处理。
	_, err := h.db.Exec(`ALTER TABLE usage_logs ADD CONSTRAINT reject_second_refund CHECK(request_id<>'csh3-refund-resume-2' OR refunded_credits=0)`)
	require.NoError(t, err)

	summary, out := h.run(t, h.refunders, entries, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeRefunded])
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeFailed])
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeNotRun])
	require.True(t, summary.NeedsAttention())
	require.Contains(t, out, "该笔事务已回滚")
	require.Equal(t, h3Ledgers{balance: 890, keyQuotaUsed: 110, accountQuotaUsed: 55, orgReserved: 11}, h.ledgers(t),
		"only the first order was refunded; the failed one rolled back every ledger")
	for i, wantSettled := range []bool{true, false, false} {
		settled, _, _ := h.receipt(t, entries[i].RequestID)
		require.Equal(t, wantSettled, settled, entries[i].RequestID)
	}

	_, err = h.db.Exec(`ALTER TABLE usage_logs DROP CONSTRAINT reject_second_refund`)
	require.NoError(t, err)
	summary, out = h.run(t, h.refunders, entries, h3refund.Options{Execute: true})
	require.Equal(t, 1, summary.Counts[h3refund.OutcomeSettled])
	require.Equal(t, 2, summary.Counts[h3refund.OutcomeRefunded])
	require.False(t, summary.NeedsAttention())
	require.InDelta(t, 110.0, summary.BalanceTotal, 0.000001) // 只有第二、三笔：50 + 60
	require.Equal(t, int64(11), summary.OrgSecondsTotal)
	require.Contains(t, out, "结果: 已结算，跳过")
	require.Equal(t, h3Ledgers{balance: 1000}, h.ledgers(t), "every order refunded exactly once")
	var refundedTotal float64
	require.NoError(t, h.db.QueryRow(`SELECT sum(refunded_credits) FROM media_task_charges`).Scan(&refundedTotal))
	require.InDelta(t, 150.0, refundedTotal, 0.000001)
}

func TestH3RefundOnlyTouchesTheNamedReceipt(t *testing.T) {
	h := newH3RefundHarness(newH3QuotaFixture(t, 30))
	first, second := h3QuotaCommand("csh3-refund-only-1", 4), h3QuotaCommand("csh3-refund-only-2", 5)
	h.apply(t, first)
	h.apply(t, second)
	entries := []h3refund.Entry{h3RefundEntry(first, true), h3RefundEntry(second, true)}

	summary, _ := h.run(t, h.refunders, entries, h3refund.Options{Execute: true, Only: second.RequestID})
	require.Len(t, summary.Results, 1)
	require.InDelta(t, 50.0, summary.BalanceTotal, 0.000001)
	settledFirst, _, _ := h.receipt(t, first.RequestID)
	settledSecond, _, _ := h.receipt(t, second.RequestID)
	require.False(t, settledFirst)
	require.True(t, settledSecond)
	require.Equal(t, h3Ledgers{balance: 960, keyQuotaUsed: 40, accountQuotaUsed: 20, orgReserved: 4}, h.ledgers(t))

	rest, out := h.run(t, h.refunders, entries, h3refund.Options{Execute: true})
	require.Equal(t, 1, rest.Counts[h3refund.OutcomeSettled])
	require.Equal(t, 1, rest.Counts[h3refund.OutcomeRefunded])
	require.Contains(t, out, "已结算，跳过")
	require.Equal(t, h3Ledgers{balance: 1000}, h.ledgers(t))
}
