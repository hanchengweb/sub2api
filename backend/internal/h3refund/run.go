package h3refund

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Refunder 是服务层的退款入口（*service.CompShareH3Refunder），测试里用替身。
type Refunder interface {
	Inspect(ctx context.Context, requestID string, userID, keyID int64) (*service.CompShareH3RefundView, error)
	Refund(ctx context.Context, requestID string, userID, keyID int64, guard service.CompShareH3SettleGuard) (*service.CompShareH3SettleReport, error)
}

const (
	OutcomeWillRefund = "将退款"
	OutcomeRefunded   = "已退款"
	OutcomeSettled    = "已结算，跳过"
	OutcomeMismatch   = "不符，跳过"
	OutcomeFailed     = "失败"
	OutcomeNotRun     = "未处理"
)

type Options struct {
	Execute bool
	// Only 非空时只处理清单里这一个单号；不在清单里直接报错，什么都不做。
	Only string
	// Timeout 是单笔（只读检查加结算事务）允许的时间，0 表示不限。超时会让该笔事务回滚。
	Timeout time.Duration
}

type Result struct {
	Entry    Entry
	Outcome  string
	Detail   string
	Refund   float64 // 个人余额这一侧：退回的积分
	Before   service.CompShareH3Ledger
	After    service.CompShareH3Ledger
	HasAfter bool // 只有真的执行了结算才有「退后」
	CacheErr error
}

// OrgSeconds 是这一笔释放的组织额度预留秒数；没有组织额度预留的单是 0。
func (r Result) OrgSeconds() int64 {
	if r.Entry.OrgQuota {
		return int64(r.Entry.Seconds)
	}
	return 0
}

type Summary struct {
	Execute bool
	Results []Result
	// 两侧合计只统计「将退款 / 已退款」的单，跳过与失败的不进合计。
	BalanceTotal    float64
	OrgSecondsTotal int64
	Counts          map[string]int
	CacheWarnings   int
}

// NeedsAttention 为真时命令以非零状态退出：有不符、失败、未处理，或退款已提交但缓存清理出错。
// 「已结算，跳过」不算问题：重跑本来就应该什么都不做。
func (s *Summary) NeedsAttention() bool {
	return s.Counts[OutcomeMismatch]+s.Counts[OutcomeFailed]+s.Counts[OutcomeNotRun]+s.CacheWarnings > 0
}

// Run 逐笔处理：先只读检查，再在执行模式下交给服务层在锁内核对并退款。每笔一个事务，提交后才看下一笔。
// 单笔与清单不符只跳过那一笔；数据库或缓存层出错则停下，后面的标「未处理」，重跑会从没结算的那笔接着退。
func Run(ctx context.Context, entries []Entry, refunder Refunder, opts Options, out io.Writer) (*Summary, error) {
	selected := entries
	if opts.Only != "" {
		selected = nil
		for _, e := range entries {
			if e.RequestID == opts.Only {
				selected = append(selected, e)
			}
		}
		if len(selected) == 0 {
			return nil, fmt.Errorf("--only 指定的单号不在清单里: %s", opts.Only)
		}
	}
	mode := "dry-run"
	if opts.Execute {
		mode = "execute"
	}
	fmt.Fprintf(out, "mode=%s list=%d selected=%d\n", mode, len(entries), len(selected))
	// 笔数与合计只来自传入的清单文件，不写死；先打印出来，供核对人和清单制作时的数字对一遍。
	fmt.Fprintf(out, "清单:   %s\n", describe(entries))
	if len(selected) != len(entries) {
		fmt.Fprintf(out, "本次处理: %s\n", describe(selected))
	}
	summary := &Summary{Execute: opts.Execute, Counts: map[string]int{}}
	stopped := false
	for i, e := range selected {
		res := Result{Entry: e}
		if stopped {
			res.Outcome, res.Detail = OutcomeNotRun, "前面有一笔失败，已停止"
		} else {
			res = processWithTimeout(ctx, e, refunder, opts)
			if res.Outcome == OutcomeFailed {
				stopped = true
			}
		}
		summary.Results = append(summary.Results, res)
		summary.Counts[res.Outcome]++
		if res.CacheErr != nil {
			summary.CacheWarnings++
		}
		if res.Outcome == OutcomeWillRefund || res.Outcome == OutcomeRefunded {
			summary.BalanceTotal += res.Refund
			summary.OrgSecondsTotal += res.OrgSeconds()
		}
		printOrder(out, i+1, len(selected), opts.Execute, res)
	}
	printSummary(out, summary)
	return summary, nil
}

// describe 给一批单打一行笔数和两侧合计：个人余额（积分）与组织额度预留（笔数与秒数）。
func describe(entries []Entry) string {
	var credits float64
	var orgOrders int
	var orgSeconds int64
	for _, e := range entries {
		credits += e.Credits
		if e.OrgQuota {
			orgOrders++
			orgSeconds += int64(e.Seconds)
		}
	}
	return fmt.Sprintf("%d 笔  个人余额合计 %.4f 积分  组织额度预留 %d 笔合计 %d 秒", len(entries), credits, orgOrders, orgSeconds)
}

func processWithTimeout(ctx context.Context, e Entry, refunder Refunder, opts Options) Result {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	return process(ctx, e, refunder, opts.Execute)
}

func process(ctx context.Context, e Entry, refunder Refunder, execute bool) Result {
	res := Result{Entry: e}
	view, err := refunder.Inspect(ctx, e.RequestID, e.UserID, e.APIKeyID)
	if err != nil {
		res.Outcome, res.Detail = OutcomeFailed, "只读检查出错: "+err.Error()
		return res
	}
	res.Before = view.Ledger
	if view.Found && view.Settled {
		res.Outcome, res.Detail = OutcomeSettled, "该回执已按 "+view.SettledStatus+" 结算，本次没有任何改动"
		return res
	}
	guard := service.CompShareH3SettleGuard{AccountID: e.AccountID, Credits: e.Credits, Duration: e.Seconds, OrgQuota: e.OrgQuota}
	if err := guard.Check(view); err != nil {
		res.Outcome, res.Detail = OutcomeMismatch, guardReason(err)
		return res
	}
	if !execute {
		res.Outcome, res.Refund = OutcomeWillRefund, e.Credits
		return res
	}
	report, err := refunder.Refund(ctx, e.RequestID, e.UserID, e.APIKeyID, guard)
	var guardErr *service.CompShareH3GuardError
	switch {
	case errors.As(err, &guardErr):
		// 只读检查通过之后、拿到锁之前被别人改了：锁内的核对挡住了，这一笔没有动。
		res.Outcome, res.Detail = OutcomeMismatch, "锁内核对不符: "+guardErr.Reason
	case err != nil:
		res.Outcome, res.Detail = OutcomeFailed, "结算出错（该笔事务已回滚）: "+err.Error()
	case report.AlreadySettled:
		res.Outcome, res.Detail = OutcomeSettled, "回执在核对之后被别处结算，本次没有任何改动"
	default:
		res.Outcome, res.Refund = OutcomeRefunded, report.Refund
		res.Before, res.After, res.HasAfter, res.CacheErr = report.Before, report.After, true, report.CacheErr
	}
	return res
}

func guardReason(err error) string {
	var g *service.CompShareH3GuardError
	if errors.As(err, &g) {
		return g.Reason
	}
	return err.Error()
}

func printOrder(out io.Writer, n, total int, execute bool, r Result) {
	e := r.Entry
	fmt.Fprintf(out, "[%02d/%02d] %s  user=%d key=%d account=%d  %s %ds\n", n, total, e.RequestID, e.UserID, e.APIKeyID, e.AccountID, e.Resolution, e.Seconds)
	fmt.Fprintf(out, "    结果: %s", r.Outcome)
	if r.Detail != "" {
		fmt.Fprintf(out, "（%s）", r.Detail)
	}
	fmt.Fprintln(out)
	if r.Outcome != OutcomeWillRefund && r.Outcome != OutcomeRefunded {
		return
	}
	label := "预计"
	if execute {
		label = "实际"
	}
	balanceAfter := r.Before.Balance + r.Refund
	orgAfter := r.Before.OrgReservedSeconds - r.OrgSeconds()
	if r.HasAfter {
		balanceAfter, orgAfter = r.After.Balance, r.After.OrgReservedSeconds
	}
	fmt.Fprintf(out, "    个人余额:     退回 %.4f 积分  余额 %.4f -> %.4f（%s）\n", r.Refund, r.Before.Balance, balanceAfter, label)
	if e.OrgQuota {
		fmt.Fprintf(out, "    组织额度预留: 释放 %d 秒  用户视频额度预留中 %d -> %d 秒（%s）", r.OrgSeconds(), r.Before.OrgReservedSeconds, orgAfter, label)
		if r.HasAfter {
			fmt.Fprintf(out, "  这笔预留状态 %s -> %s", r.Before.ReservationStatus, r.After.ReservationStatus)
		}
		fmt.Fprintln(out)
	} else {
		fmt.Fprintln(out, "    组织额度预留: -（这笔没有组织额度预留）")
	}
	if r.HasAfter {
		fmt.Fprintf(out, "    密钥额度已用: %.4f -> %.4f  账号额度已用: %.4f -> %.4f\n",
			r.Before.KeyQuotaUsed, r.After.KeyQuotaUsed, r.Before.AccountQuotaUsed, r.After.AccountQuotaUsed)
	}
	if r.CacheErr != nil {
		fmt.Fprintf(out, "    警告: 退款已提交，但缓存清理出错，缓存最迟随自然过期更新: %v\n", r.CacheErr)
	}
}

func printSummary(out io.Writer, s *Summary) {
	totalLabel := "合计（将退）"
	if s.Execute {
		totalLabel = "合计（已退）"
	}
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "序号\t单号\t用户\t个人余额(积分)\t组织额度预留(秒)\t结果")
	for i, r := range s.Results {
		balance, org := "-", "-"
		if r.Outcome == OutcomeWillRefund || r.Outcome == OutcomeRefunded {
			balance = fmt.Sprintf("%.4f", r.Refund)
			if r.Entry.OrgQuota {
				org = fmt.Sprintf("%d", r.OrgSeconds())
			}
		}
		fmt.Fprintf(tw, "%d\t%s\t%d\t%s\t%s\t%s\n", i+1, r.Entry.RequestID, r.Entry.UserID, balance, org, r.Outcome)
	}
	fmt.Fprintf(tw, "\t%s\t\t%.4f\t%d\t\n", totalLabel, s.BalanceTotal, s.OrgSecondsTotal)
	_ = tw.Flush()
	fmt.Fprintf(out, "\n将退款=%d 已退款=%d 已结算跳过=%d 不符跳过=%d 失败=%d 未处理=%d 缓存告警=%d\n",
		s.Counts[OutcomeWillRefund], s.Counts[OutcomeRefunded], s.Counts[OutcomeSettled], s.Counts[OutcomeMismatch], s.Counts[OutcomeFailed], s.Counts[OutcomeNotRun], s.CacheWarnings)
	if !s.Execute {
		fmt.Fprintln(out, "这是空跑，没有任何写入。确认无误后加 --execute 才会退款。")
	}
}
