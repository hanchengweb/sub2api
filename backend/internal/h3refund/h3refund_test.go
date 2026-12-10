package h3refund

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const sampleList = `created_beijing,request_id,user_id,api_key_id,account_id,resolution,seconds,images,credits,org_quota_reserved
2026-12-10 17:49:19,csh3-aaa,62,130,27,1080p,6,1,134.4000000000,t
2026-12-10 17:50:51,csh3-bbb,62,130,27,1080p,8,1,179.2000000000,t
2026-12-10 18:24:05,csh3-ccc,6,141,27,480p,4,1,23.6000000000,f
`

func sampleEntries(t *testing.T) []Entry {
	t.Helper()
	entries, err := ParseList(strings.NewReader(sampleList))
	require.NoError(t, err)
	return entries
}

func TestParseListReadsTheReleaseListShape(t *testing.T) {
	entries := sampleEntries(t)
	require.Len(t, entries, 3)
	require.Equal(t, Entry{Line: 2, CreatedAt: "2026-12-10 17:49:19", RequestID: "csh3-aaa", UserID: 62, APIKeyID: 130, AccountID: 27,
		Resolution: "1080p", Seconds: 6, Credits: 134.4, OrgQuota: true}, entries[0])
	require.False(t, entries[2].OrgQuota)
	require.Equal(t, int64(6), entries[2].UserID)
}

func TestParseListRejectsAnythingAmbiguous(t *testing.T) {
	const header = "request_id,user_id,api_key_id,account_id,seconds,credits,org_quota_reserved\n"
	cases := map[string]string{
		"empty file":         "",
		"header only":        header,
		"missing column":     "request_id,user_id,api_key_id,seconds,credits,org_quota_reserved\ncsh3-a,1,2,3,4,5,t\n",
		"duplicate column":   "request_id,request_id,user_id,api_key_id,account_id,seconds,credits,org_quota_reserved\ncsh3-a,csh3-a,1,2,3,4,5,t\n",
		"empty request id":   header + ",1,2,3,4,5,t\n",
		"space in id":        header + "csh3 a,1,2,3,4,5,t\n",
		"duplicate id":       header + "csh3-a,1,2,3,4,5,t\ncsh3-a,1,2,3,4,5,t\n",
		"zero user":          header + "csh3-a,0,2,3,4,5,t\n",
		"non numeric key":    header + "csh3-a,1,x,3,4,5,t\n",
		"zero seconds":       header + "csh3-a,1,2,3,0,5,t\n",
		"fractional seconds": header + "csh3-a,1,2,3,4.5,5,t\n",
		"zero credits":       header + "csh3-a,1,2,3,4,0,t\n",
		"negative credits":   header + "csh3-a,1,2,3,4,-5,t\n",
		"unknown bool":       header + "csh3-a,1,2,3,4,5,maybe\n",
		"short row":          header + "csh3-a,1,2,3,4,5\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseList(strings.NewReader(content))
			require.Error(t, err)
		})
	}
}

func TestParseListToleratesAByteOrderMark(t *testing.T) {
	entries, err := ParseList(strings.NewReader(utf8BOM + "request_id,user_id,api_key_id,account_id,seconds,credits,org_quota_reserved\ncsh3-a,1,2,3,4,5,f\n"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// fakeRefunder 模拟服务层：每笔回执有一个视图；退款成功后视图变成已结算，和真实库里一样。
type fakeRefunder struct {
	views      map[string]*service.CompShareH3RefundView
	refundErr  map[string]error
	cacheErr   map[string]error
	inspectErr map[string]error
	refunds    []string
	guards     map[string]service.CompShareH3SettleGuard
	inspects   int
}

func newFakeRefunder(entries []Entry) *fakeRefunder {
	f := &fakeRefunder{views: map[string]*service.CompShareH3RefundView{}, refundErr: map[string]error{}, cacheErr: map[string]error{},
		inspectErr: map[string]error{}, guards: map[string]service.CompShareH3SettleGuard{}}
	for _, e := range entries {
		v := &service.CompShareH3RefundView{Found: true, AccountID: e.AccountID, Credits: e.Credits, Duration: e.Seconds, OrgQuota: e.OrgQuota,
			Ledger: service.CompShareH3Ledger{Balance: 1000, KeyQuotaUsed: e.Credits, AccountQuotaUsed: e.Credits / 2, OrgReservedSeconds: 100}}
		if e.OrgQuota {
			v.ReservationUnits, v.ReservationStatus, v.Ledger.ReservationStatus = int64(e.Seconds), "reserved", "reserved"
		}
		f.views[e.RequestID] = v
	}
	return f
}

func (f *fakeRefunder) Inspect(_ context.Context, id string, _, _ int64) (*service.CompShareH3RefundView, error) {
	f.inspects++
	if err := f.inspectErr[id]; err != nil {
		return nil, err
	}
	v, ok := f.views[id]
	if !ok {
		return &service.CompShareH3RefundView{}, nil
	}
	cp := *v
	return &cp, nil
}

func (f *fakeRefunder) Refund(_ context.Context, id string, _, _ int64, guard service.CompShareH3SettleGuard) (*service.CompShareH3SettleReport, error) {
	f.refunds = append(f.refunds, id)
	f.guards[id] = guard
	if err := f.refundErr[id]; err != nil {
		return nil, err
	}
	v := f.views[id]
	if v.Settled {
		return &service.CompShareH3SettleReport{AlreadySettled: true}, nil
	}
	if err := guard.Check(v); err != nil {
		return nil, err
	}
	before := v.Ledger
	after := before
	after.Balance += v.Credits
	after.KeyQuotaUsed, after.AccountQuotaUsed = 0, 0
	if v.OrgQuota {
		after.OrgReservedSeconds -= int64(v.Duration)
		after.ReservationStatus = "failed"
	}
	v.Settled, v.SettledStatus, v.Ledger = true, "submission_rejected", after
	return &service.CompShareH3SettleReport{Refund: v.Credits, Before: before, After: after, CacheErr: f.cacheErr[id]}, nil
}

func run(t *testing.T, entries []Entry, f *fakeRefunder, opts Options) (*Summary, string) {
	t.Helper()
	var out bytes.Buffer
	summary, err := Run(context.Background(), entries, f, opts, &out)
	require.NoError(t, err)
	return summary, out.String()
}

func TestDryRunWritesNothingAndListsTwoColumnsWithTotals(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	summary, out := run(t, entries, f, Options{})

	require.Empty(t, f.refunds, "dry run must never reach the settle path")
	require.Contains(t, out, "mode=dry-run")
	require.Contains(t, out, "清单:   3 笔  个人余额合计 337.2000 积分  组织额度预留 2 笔合计 14 秒")
	require.NotContains(t, out, "本次处理", "when the whole list is selected the second line would only repeat the first")
	require.Contains(t, out, "个人余额(积分)")
	require.Contains(t, out, "组织额度预留(秒)")
	require.Contains(t, out, "合计（将退）")
	require.InDelta(t, 337.2, summary.BalanceTotal, 0.00001) // 134.4 + 179.2 + 23.6
	require.Equal(t, int64(14), summary.OrgSecondsTotal)     // 6 + 8，没有组织额度预留的那笔不算
	require.Equal(t, 3, summary.Counts[OutcomeWillRefund])
	require.Contains(t, out, "337.2000")
	require.Contains(t, out, "这是空跑")
	require.Contains(t, out, "余额 1000.0000 -> 1134.4000（预计）")
	require.Contains(t, out, "组织额度预留: -（这笔没有组织额度预留）")
	require.False(t, summary.NeedsAttention())
}

func TestExecuteRefundsBothSidesAndPrintsRealBeforeAfter(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	summary, out := run(t, entries, f, Options{Execute: true})

	require.Equal(t, []string{"csh3-aaa", "csh3-bbb", "csh3-ccc"}, f.refunds)
	require.Equal(t, service.CompShareH3SettleGuard{AccountID: 27, Credits: 134.4, Duration: 6, OrgQuota: true}, f.guards["csh3-aaa"])
	require.Equal(t, service.CompShareH3SettleGuard{AccountID: 27, Credits: 23.6, Duration: 4, OrgQuota: false}, f.guards["csh3-ccc"])
	require.Contains(t, out, "mode=execute")
	require.Contains(t, out, "合计（已退）")
	require.Equal(t, 3, summary.Counts[OutcomeRefunded])
	require.InDelta(t, 337.2, summary.BalanceTotal, 0.00001)
	require.Equal(t, int64(14), summary.OrgSecondsTotal)
	require.Contains(t, out, "余额 1000.0000 -> 1134.4000（实际）")
	require.Contains(t, out, "用户视频额度预留中 100 -> 94 秒（实际）")
	require.Contains(t, out, "这笔预留状态 reserved -> failed")
	require.Contains(t, out, "密钥额度已用: 134.4000 -> 0.0000")
	require.NotContains(t, out, "这是空跑")
	require.False(t, summary.NeedsAttention())
}

func TestSecondRunPrintsAlreadySettledAndDoesNothing(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	run(t, entries, f, Options{Execute: true})
	require.Len(t, f.refunds, 3)

	summary, out := run(t, entries, f, Options{Execute: true})
	require.Len(t, f.refunds, 3, "a second run must not reach the settle path again")
	require.Equal(t, 3, summary.Counts[OutcomeSettled])
	require.Zero(t, summary.Counts[OutcomeRefunded])
	require.Zero(t, summary.BalanceTotal)
	require.Zero(t, summary.OrgSecondsTotal)
	require.Equal(t, 3, strings.Count(out, "结果: 已结算，跳过"))
	require.False(t, summary.NeedsAttention(), "skipping settled receipts is the expected outcome of a rerun")
}

func TestOnlyProcessesOneListedReceipt(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	summary, out := run(t, entries, f, Options{Execute: true, Only: "csh3-ccc"})
	require.Equal(t, []string{"csh3-ccc"}, f.refunds)
	require.Len(t, summary.Results, 1)
	require.InDelta(t, 23.6, summary.BalanceTotal, 0.00001)
	require.Zero(t, summary.OrgSecondsTotal)
	require.Contains(t, out, "selected=1")
	require.Contains(t, out, "清单:   3 笔  个人余额合计 337.2000 积分  组织额度预留 2 笔合计 14 秒")
	require.Contains(t, out, "本次处理: 1 笔  个人余额合计 23.6000 积分  组织额度预留 0 笔合计 0 秒")
	require.False(t, f.views["csh3-aaa"].Settled)

	// 随后再跑其余的：先退过的那笔显示已结算，其余照常退。
	rest, _ := run(t, entries, f, Options{Execute: true})
	require.Equal(t, 1, rest.Counts[OutcomeSettled])
	require.Equal(t, 2, rest.Counts[OutcomeRefunded])
	require.InDelta(t, 313.6, rest.BalanceTotal, 0.00001)
}

func TestOnlyOutsideTheListIsRejectedWithoutTouchingAnything(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	var out bytes.Buffer
	_, err := Run(context.Background(), entries, f, Options{Execute: true, Only: "csh3-not-listed"}, &out)
	require.Error(t, err)
	require.Empty(t, f.refunds)
	require.Zero(t, f.inspects)
}

func TestReceiptThatNoLongerMatchesTheListIsSkippedAndTheRestContinue(t *testing.T) {
	entries := sampleEntries(t)
	for name, mutate := range map[string]func(*service.CompShareH3RefundView){
		"has task id":      func(v *service.CompShareH3RefundView) { v.TaskID = "task-123" },
		"other account":    func(v *service.CompShareH3RefundView) { v.AccountID = 28 },
		"other credits":    func(v *service.CompShareH3RefundView) { v.Credits += 1 },
		"other duration":   func(v *service.CompShareH3RefundView) { v.Duration++ },
		"org flag flipped": func(v *service.CompShareH3RefundView) { v.OrgQuota = !v.OrgQuota },
		"missing":          func(v *service.CompShareH3RefundView) { v.Found = false },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRefunder(entries)
			mutate(f.views["csh3-aaa"])
			summary, out := run(t, entries, f, Options{Execute: true})
			require.Equal(t, []string{"csh3-bbb", "csh3-ccc"}, f.refunds)
			require.Equal(t, 1, summary.Counts[OutcomeMismatch])
			require.Equal(t, 2, summary.Counts[OutcomeRefunded])
			require.Contains(t, out, "结果: 不符，跳过")
			require.True(t, summary.NeedsAttention())
		})
	}
}

func TestMismatchFoundInsideTheLockIsSkippedNotFailed(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	f.refundErr["csh3-aaa"] = &service.CompShareH3GuardError{Reason: "回执已有任务号，可能已建单"}
	summary, out := run(t, entries, f, Options{Execute: true})
	require.Equal(t, 1, summary.Counts[OutcomeMismatch])
	require.Zero(t, summary.Counts[OutcomeFailed])
	require.Equal(t, 2, summary.Counts[OutcomeRefunded])
	require.Contains(t, out, "锁内核对不符")
}

func TestInfrastructureFailureStopsTheRunAndRerunResumes(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	f.refundErr["csh3-bbb"] = errors.New("connection reset")
	summary, out := run(t, entries, f, Options{Execute: true})
	require.Equal(t, []string{"csh3-aaa", "csh3-bbb"}, f.refunds)
	require.Equal(t, 1, summary.Counts[OutcomeRefunded])
	require.Equal(t, 1, summary.Counts[OutcomeFailed])
	require.Equal(t, 1, summary.Counts[OutcomeNotRun])
	require.Contains(t, out, "该笔事务已回滚")
	require.True(t, summary.NeedsAttention())
	require.InDelta(t, 134.4, summary.BalanceTotal, 0.00001, "only the committed receipt counts toward the total")

	delete(f.refundErr, "csh3-bbb")
	resumed, _ := run(t, entries, f, Options{Execute: true})
	require.Equal(t, 1, resumed.Counts[OutcomeSettled])
	require.Equal(t, 2, resumed.Counts[OutcomeRefunded])
	require.InDelta(t, 202.8, resumed.BalanceTotal, 0.00001) // 179.2 + 23.6
	require.False(t, resumed.NeedsAttention())
}

func TestInspectFailureStopsEvenInDryRun(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	f.inspectErr["csh3-aaa"] = errors.New("dial tcp: i/o timeout")
	summary, _ := run(t, entries, f, Options{})
	require.Equal(t, 1, summary.Counts[OutcomeFailed])
	require.Equal(t, 2, summary.Counts[OutcomeNotRun])
	require.True(t, summary.NeedsAttention())
}

// 清单是什么就处理什么：笔数、合计都来自文件，换一份更长的清单不用改工具。
func TestCountsAndTotalsComeFromTheSuppliedList(t *testing.T) {
	var b strings.Builder
	b.WriteString("request_id,user_id,api_key_id,account_id,seconds,credits,org_quota_reserved\n")
	var credits float64
	var orgSeconds int64
	for i := 1; i <= 25; i++ {
		seconds := 4 + i%6
		flag := "t"
		if i == 7 { // 其中一笔不带组织额度预留
			flag = "f"
		} else {
			orgSeconds += int64(seconds)
		}
		c := float64(seconds) * 22.4
		credits += c
		fmt.Fprintf(&b, "csh3-n%02d,62,130,27,%d,%.4f,%s\n", i, seconds, c, flag)
	}
	entries, err := ParseList(strings.NewReader(b.String()))
	require.NoError(t, err)
	require.Len(t, entries, 25)
	f := newFakeRefunder(entries)
	summary, out := run(t, entries, f, Options{})
	require.Contains(t, out, "list=25 selected=25")
	require.Contains(t, out, fmt.Sprintf("清单:   25 笔  个人余额合计 %.4f 积分  组织额度预留 24 笔合计 %d 秒", credits, orgSeconds))
	require.Equal(t, 25, summary.Counts[OutcomeWillRefund])
	require.InDelta(t, credits, summary.BalanceTotal, 0.0001)
	require.Equal(t, orgSeconds, summary.OrgSecondsTotal)
}

func TestCacheFailureAfterCommitIsReportedButNotRetriedAsARefund(t *testing.T) {
	entries := sampleEntries(t)
	f := newFakeRefunder(entries)
	f.cacheErr["csh3-bbb"] = errors.New("user balance cache: connection refused")
	summary, out := run(t, entries, f, Options{Execute: true})
	require.Equal(t, 3, summary.Counts[OutcomeRefunded])
	require.Equal(t, 1, summary.CacheWarnings)
	require.Contains(t, out, "退款已提交，但缓存清理出错")
	require.True(t, summary.NeedsAttention())

	_, out = run(t, entries, f, Options{Execute: true})
	require.Len(t, f.refunds, 3)
	require.Contains(t, out, "已结算，跳过")
}
