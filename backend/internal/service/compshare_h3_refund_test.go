//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCompShareH3SettleGuardCheck(t *testing.T) {
	good := func() *CompShareH3RefundView {
		return &CompShareH3RefundView{Found: true, AccountID: 27, Credits: 134.4, Duration: 6, OrgQuota: true, ReservationUnits: 6, ReservationStatus: "reserved"}
	}
	guard := CompShareH3SettleGuard{AccountID: 27, Credits: 134.4, Duration: 6, OrgQuota: true}
	require.NoError(t, guard.Check(good()))

	personal := &CompShareH3RefundView{Found: true, AccountID: 27, Credits: 23.6, Duration: 4}
	require.NoError(t, (&CompShareH3SettleGuard{AccountID: 27, Credits: 23.6, Duration: 4}).Check(personal))

	cases := map[string]func(v *CompShareH3RefundView){
		"not found":           func(v *CompShareH3RefundView) { v.Found = false },
		"task id present":     func(v *CompShareH3RefundView) { v.TaskID = "task-1" },
		"other account":       func(v *CompShareH3RefundView) { v.AccountID = 28 },
		"credits differ":      func(v *CompShareH3RefundView) { v.Credits = 134.5 },
		"duration differs":    func(v *CompShareH3RefundView) { v.Duration = 7 },
		"org marker flipped":  func(v *CompShareH3RefundView) { v.OrgQuota = false },
		"reservation seconds": func(v *CompShareH3RefundView) { v.ReservationUnits = 7 },
		"reservation status":  func(v *CompShareH3RefundView) { v.ReservationStatus = "failed" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := good()
			mutate(v)
			var guardErr *CompShareH3GuardError
			require.ErrorAs(t, guard.Check(v), &guardErr)
			require.NotEmpty(t, guardErr.Reason)
		})
	}
	var guardErr *CompShareH3GuardError
	require.ErrorAs(t, guard.Check(nil), &guardErr)
	// 积分按 1e-5 容差比较：清单里的十位小数与库里的 numeric 读回来可能差一点浮点误差。
	require.NoError(t, guard.Check(&CompShareH3RefundView{Found: true, AccountID: 27, Credits: 134.4000000001, Duration: 6, OrgQuota: true, ReservationUnits: 6, ReservationStatus: "reserved"}))
}

type refundBillingStub struct {
	UsageBillingRepository // 退款路径不会用到，留空
	snap                   *CompShareH3Snapshot
	report                 *CompShareH3SettleReport
	err                    error
	settleCalls            int
	status                 string
	seconds                float64
}

func (s *refundBillingStub) GetCompShareH3(context.Context, string, int64, int64) (*CompShareH3Snapshot, error) {
	return s.snap, nil
}
func (s *refundBillingStub) ClaimCompShareH3(context.Context, string) (bool, error) {
	return false, nil
}
func (s *refundBillingStub) BindCompShareH3(context.Context, string, string) error { return nil }
func (s *refundBillingStub) SettleCompShareH3(context.Context, string, int64, int64, string, string, float64) (float64, error) {
	return 0, errors.New("the refund tool must use the guarded settle")
}
func (s *refundBillingStub) InspectCompShareH3(context.Context, string, int64, int64) (*CompShareH3RefundView, error) {
	return &CompShareH3RefundView{Found: true}, nil
}
func (s *refundBillingStub) SettleCompShareH3Guarded(_ context.Context, _ string, _, _ int64, status, _ string, seconds float64, _ *CompShareH3SettleGuard) (*CompShareH3SettleReport, error) {
	s.settleCalls++
	s.status, s.seconds = status, seconds
	return s.report, s.err
}

type countingBillingCache struct {
	BillingCache
	users, keys []int64
	err         error
}

func (c *countingBillingCache) InvalidateUserBalance(_ context.Context, id int64) error {
	c.users = append(c.users, id)
	return c.err
}
func (c *countingBillingCache) InvalidateAPIKeyRateLimit(_ context.Context, id int64) error {
	c.keys = append(c.keys, id)
	return nil
}

type countingSchedulerCache struct {
	SchedulerCache
	accounts []int64
}

func (c *countingSchedulerCache) SetAccount(_ context.Context, a *Account) error {
	c.accounts = append(c.accounts, a.ID)
	return nil
}

type accountLookupStub struct {
	AccountRepository
}

func (accountLookupStub) GetByID(_ context.Context, id int64) (*Account, error) {
	return &Account{ID: id}, nil
}

type countingAuthCache struct{ users []int64 }

func (c *countingAuthCache) InvalidateAuthCacheByUserID(_ context.Context, id int64) {
	c.users = append(c.users, id)
}

type refundHarness struct {
	repo      *refundBillingStub
	billing   *countingBillingCache
	scheduler *countingSchedulerCache
	auth      *countingAuthCache
	refunder  *CompShareH3Refunder
}

func newRefundHarness(t *testing.T, report *CompShareH3SettleReport, settleErr error) *refundHarness {
	t.Helper()
	h := &refundHarness{
		repo:      &refundBillingStub{snap: &CompShareH3Snapshot{RequestID: "csh3-1", UserID: 62, APIKeyID: 130, AccountID: 27}, report: report, err: settleErr},
		billing:   &countingBillingCache{},
		scheduler: &countingSchedulerCache{},
		auth:      &countingAuthCache{},
	}
	billingSvc := NewBillingCacheService(h.billing, nil, nil, nil, nil, nil, &config.Config{}, nil)
	t.Cleanup(billingSvc.Stop)
	schedulerSvc := NewSchedulerSnapshotService(h.scheduler, nil, nil, nil, &config.Config{})
	h.refunder = NewCompShareH3Refunder(h.repo, accountLookupStub{}, billingSvc, schedulerSvc, h.auth)
	return h
}

func TestRefunderClearsTheSameCachesAsTheGatewaySettlePath(t *testing.T) {
	h := newRefundHarness(t, &CompShareH3SettleReport{Refund: 134.4}, nil)
	report, err := h.refunder.Refund(context.Background(), "csh3-1", 62, 130, CompShareH3SettleGuard{AccountID: 27, Credits: 134.4, Duration: 6})
	require.NoError(t, err)
	require.NoError(t, report.CacheErr)
	require.Equal(t, 1, h.repo.settleCalls)
	require.Equal(t, "submission_rejected", h.repo.status, "same terminal status as the gateway's rejected-submission path")
	require.Zero(t, h.repo.seconds)
	require.Equal(t, []int64{62}, h.billing.users)
	require.Equal(t, []int64{130}, h.billing.keys)
	require.Equal(t, []int64{27}, h.scheduler.accounts)
	require.Equal(t, []int64{62}, h.auth.users)
}

func TestRefunderTouchesNoCacheWhenNothingWasSettled(t *testing.T) {
	for name, tc := range map[string]struct {
		report *CompShareH3SettleReport
		err    error
	}{
		"already settled": {report: &CompShareH3SettleReport{AlreadySettled: true}},
		"guard mismatch":  {err: &CompShareH3GuardError{Reason: "x"}},
		"database error":  {err: errors.New("deadlock detected")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRefundHarness(t, tc.report, tc.err)
			report, err := h.refunder.Refund(context.Background(), "csh3-1", 62, 130, CompShareH3SettleGuard{AccountID: 27, Credits: 134.4, Duration: 6})
			if tc.err != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.True(t, report.AlreadySettled)
			}
			require.Empty(t, h.billing.users)
			require.Empty(t, h.billing.keys)
			require.Empty(t, h.scheduler.accounts)
			require.Empty(t, h.auth.users)
		})
	}
}

func TestRefunderReportsACacheFailureWithoutFailingTheCommittedRefund(t *testing.T) {
	h := newRefundHarness(t, &CompShareH3SettleReport{Refund: 134.4}, nil)
	h.billing.err = errors.New("redis: connection refused")
	report, err := h.refunder.Refund(context.Background(), "csh3-1", 62, 130, CompShareH3SettleGuard{AccountID: 27, Credits: 134.4, Duration: 6})
	require.NoError(t, err, "the ledger is already committed; this must not look like a failed refund")
	require.Error(t, report.CacheErr)
	require.Contains(t, report.CacheErr.Error(), "user balance cache")
	require.Equal(t, []int64{130}, h.billing.keys, "one failing cache must not stop the others")
	require.Equal(t, []int64{27}, h.scheduler.accounts)
	require.Equal(t, []int64{62}, h.auth.users)
}

func TestRefunderRefusesAReceiptThatIsNotThere(t *testing.T) {
	h := newRefundHarness(t, &CompShareH3SettleReport{}, nil)
	h.repo.snap = nil
	_, err := h.refunder.Refund(context.Background(), "csh3-1", 62, 130, CompShareH3SettleGuard{})
	var guardErr *CompShareH3GuardError
	require.ErrorAs(t, err, &guardErr)
	require.Zero(t, h.repo.settleCalls)
}
