//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 下线账号后，已有任务的查询和下载仍要能走原账号。
// 这里走真实的下线路径（handleGrokAccountUpstreamError / tempUnscheduleGrok），
// 同时带上进程内运行时封锁与持久化的 TempUnschedulable 状态，而不是只改账号字段。
func TestH3ParkedAccountStillServesLookupOfExistingTasks(t *testing.T) {
	group := int64(4)
	for _, tc := range []struct {
		name   string
		vendor func() *Account
		park   func(*OpenAIGatewayService, *Account)
		reads  bool
	}{
		{"metaso 402 payment required", metasoH3TestAccount, func(s *OpenAIGatewayService, a *Account) {
			s.handleGrokAccountUpstreamError(context.Background(), a, http.StatusPaymentRequired, http.Header{}, []byte(`{"type":"error"}`))
		}, true},
		{"compshare payment required", compShareH3TestAccount, func(s *OpenAIGatewayService, a *Account) {
			s.tempUnscheduleGrok(context.Background(), a, 30*time.Minute, h3ParkReasonPayment)
		}, true},
		{"compshare space full", compShareH3TestAccount, func(s *OpenAIGatewayService, a *Account) {
			s.tempUnscheduleGrok(context.Background(), a, 10*time.Minute, h3ParkReasonSpaceFull)
		}, true},
		{"compshare account restricted", compShareH3TestAccount, func(s *OpenAIGatewayService, a *Account) {
			s.tempUnscheduleGrok(context.Background(), a, 30*time.Minute, h3ParkReasonAccount)
		}, true},
		// 凭据失效：上游本身也读不了，保持原有的封锁。
		{"compshare credentials unauthorized", compShareH3TestAccount, func(s *OpenAIGatewayService, a *Account) {
			s.tempUnscheduleGrok(context.Background(), a, 10*time.Minute, "grok credentials unauthorized")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := tc.vendor()
			account.ID, account.GroupIDs, account.Concurrency = 6, []int64{4}, 2
			repo := &h3ParkRepo{mediaRecoveryRepo: mediaRecoveryRepo{account: account}}
			cache := &mediaRecoveryCache{}
			svc := &OpenAIGatewayService{accountRepo: repo, cache: cache}
			cache.key = svc.openAISessionCacheKey(GrokMediaVideoRequestSessionHash("original-task", 6, 6))

			tc.park(svc, account)
			// 与真实仓库一致：持久化状态写回账号，随后的读取看到的是下线后的账号。
			account.TempUnschedulableUntil, account.TempUnschedulableReason = &repo.until, repo.reason
			require.NotEmpty(t, repo.reason, "the park must have gone through the real account-exception path")
			require.True(t, svc.isOpenAIAccountRuntimeBlocked(account), "new generations must be blocked")
			require.False(t, account.IsSchedulable())

			selection, err := svc.SelectGrokMediaVideoLookupAccount(context.Background(), &group, "original-task", 6, 6)
			if tc.reads {
				require.NoError(t, err)
				require.Equal(t, int64(6), selection.Account.ID)
				selection.ReleaseFunc()
				require.True(t, svc.isOpenAIAccountRuntimeBlocked(account), "lookup must not clear the shared cooldown")
			} else {
				require.Error(t, err)
				require.Nil(t, selection)
			}
		})
	}
}

type h3ParkRepo struct {
	mediaRecoveryRepo
	until  time.Time
	reason string
}

func (r *h3ParkRepo) SetTempUnschedulable(_ context.Context, _ int64, until time.Time, reason string) error {
	r.until, r.reason = until, reason
	r.tempCalls++
	return nil
}

// 暂停到期后：新单恢复可调度，读取豁免随封锁一起清掉，不留下永久豁免。
func TestH3ParkedAccountRecoversAfterExpiry(t *testing.T) {
	group := int64(4)
	account := metasoH3TestAccount()
	account.ID, account.GroupIDs, account.Concurrency = 6, []int64{4}, 2
	repo := &h3ParkRepo{mediaRecoveryRepo: mediaRecoveryRepo{account: account}}
	cache := &mediaRecoveryCache{}
	svc := &OpenAIGatewayService{accountRepo: repo, cache: cache}
	cache.key = svc.openAISessionCacheKey(GrokMediaVideoRequestSessionHash("original-task", 6, 6))

	svc.tempUnscheduleGrok(context.Background(), account, 80*time.Millisecond, h3ParkReasonPayment)
	account.TempUnschedulableUntil, account.TempUnschedulableReason = &repo.until, repo.reason
	require.True(t, svc.isOpenAIAccountRuntimeBlocked(account), "new orders are blocked while paused")
	require.False(t, account.IsSchedulable())
	selection, err := svc.SelectGrokMediaVideoLookupAccount(context.Background(), &group, "original-task", 6, 6)
	require.NoError(t, err, "existing tasks stay readable while paused")
	selection.ReleaseFunc()

	time.Sleep(120 * time.Millisecond)

	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "the in-memory block lapses by itself")
	require.True(t, account.IsSchedulable(), "the persisted pause has lapsed too")
	_, stillAllowed := svc.openaiAccountRuntimeVideoReadAllowed.Load(account.ID)
	require.False(t, stillAllowed, "the read exception must not outlive the block")
	selection, err = svc.SelectGrokMediaVideoLookupAccount(context.Background(), &group, "original-task", 6, 6)
	require.NoError(t, err)
	selection.ReleaseFunc()
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
}

// 读取豁免只给「因余额、空间、账号状态暂停的 H3 账号」。
// 人工停用、报错下线、非 H3 账号、凭据失效类暂停都保持旧规则。
func TestH3ReadExemptionDoesNotWeakenOtherBlocks(t *testing.T) {
	group := int64(4)
	for _, tc := range []struct {
		name   string
		mutate func(a *Account)
		reason string
	}{
		{"manually disabled h3 account", func(a *Account) { a.Schedulable = false }, h3ParkReasonPayment},
		{"errored h3 account", func(a *Account) { a.Status = StatusError }, h3ParkReasonSpaceFull},
		{"non-h3 grok account with the same reason", func(a *Account) {
			a.Credentials["base_url"] = "https://api.x.ai"
		}, h3ParkReasonPayment},
		{"h3 account paused for revoked credentials", func(*Account) {}, "grok credentials unauthorized"},
		{"h3 account paused for entitlement denial", func(*Account) {}, "grok access or entitlement denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := compShareH3TestAccount()
			account.ID, account.GroupIDs, account.Concurrency = 6, []int64{4}, 2
			repo := &h3ParkRepo{mediaRecoveryRepo: mediaRecoveryRepo{account: account}}
			cache := &mediaRecoveryCache{}
			svc := &OpenAIGatewayService{accountRepo: repo, cache: cache}
			cache.key = svc.openAISessionCacheKey(GrokMediaVideoRequestSessionHash("original-task", 6, 6))
			svc.tempUnscheduleGrok(context.Background(), account, 10*time.Minute, tc.reason)
			account.TempUnschedulableUntil, account.TempUnschedulableReason = &repo.until, repo.reason
			tc.mutate(account)

			selection, err := svc.SelectGrokMediaVideoLookupAccount(context.Background(), &group, "original-task", 6, 6)

			require.Error(t, err)
			require.Nil(t, selection)
		})
	}
}
