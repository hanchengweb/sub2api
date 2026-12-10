package service

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// 退款工具（cmd/h3-refund）用到的服务层部分：
// 把「没有任务号、回执未结算」的 H3 预留整笔退回，走与网关同一条结算事务（submission_rejected），
// 同一事务里退个人余额、密钥额度、账号额度、组织额度预留、usage_logs，之后清同样的缓存。
// 与网关的差别只有一处：事务里在锁下先核对清单上的条件，不符就整笔不动。

// CompShareH3SettleGuard 是清单上的条件，在持有用户行与回执行的锁之后、任何写入之前核对。
type CompShareH3SettleGuard struct {
	AccountID int64
	Credits   float64
	Duration  int
	OrgQuota  bool // 清单上写的「组织额度预留」；必须和回执里冻结的标记一致
}

// CompShareH3GuardError 表示回执与清单不符，整笔未动。
type CompShareH3GuardError struct{ Reason string }

func (e *CompShareH3GuardError) Error() string {
	return "H3 receipt does not match the refund list: " + e.Reason
}

// CompShareH3Ledger 是一笔回执涉及的各账本此刻的数字，用于逐笔输出退前退后。
type CompShareH3Ledger struct {
	Balance            float64 // users.balance
	KeyQuotaUsed       float64 // api_keys.quota_used
	AccountQuotaUsed   float64 // accounts.extra.quota_used
	OrgReservedSeconds int64   // 该用户视频额度池里当前被预留的总秒数
	ReservationStatus  string  // 这笔组织额度预留的状态；没有组织预留时为空
}

// CompShareH3RefundView 是只读检查的结果，也是锁内核对条件时看到的同一份数据。
type CompShareH3RefundView struct {
	Found             bool
	TaskID            string
	Settled           bool
	SettledStatus     string
	AccountID         int64
	Credits           float64
	Duration          int
	OrgQuota          bool
	ReservationUnits  int64
	ReservationStatus string
	Ledger            CompShareH3Ledger
}

// Check 核对条件：任务号为空、回执未结算（已结算由调用方单独处理）、账号、积分、时长、组织额度标记。
// 事务内与空跑使用同一个函数，条件不会出现两套。
func (g *CompShareH3SettleGuard) Check(v *CompShareH3RefundView) error {
	switch {
	case v == nil || !v.Found:
		return &CompShareH3GuardError{Reason: "回执不存在（单号、用户或密钥不匹配）"}
	case v.TaskID != "":
		return &CompShareH3GuardError{Reason: "回执已有任务号，可能已建单"}
	case v.AccountID != g.AccountID:
		return &CompShareH3GuardError{Reason: fmt.Sprintf("账号 %d 与清单要求的 %d 不符", v.AccountID, g.AccountID)}
	case math.Abs(v.Credits-g.Credits) > 0.00001:
		return &CompShareH3GuardError{Reason: fmt.Sprintf("积分 %.4f 与清单 %.4f 不符", v.Credits, g.Credits)}
	case v.Duration != g.Duration:
		return &CompShareH3GuardError{Reason: fmt.Sprintf("时长 %d 秒与清单 %d 秒不符", v.Duration, g.Duration)}
	case v.OrgQuota != g.OrgQuota:
		return &CompShareH3GuardError{Reason: fmt.Sprintf("组织额度预留标记 %t 与清单 %t 不符", v.OrgQuota, g.OrgQuota)}
	case v.OrgQuota && (v.ReservationUnits != int64(g.Duration) || v.ReservationStatus != "reserved"):
		return &CompShareH3GuardError{Reason: fmt.Sprintf("组织额度预留为 %d 秒、状态 %q，与清单不符", v.ReservationUnits, v.ReservationStatus)}
	}
	return nil
}

// CompShareH3SettleReport 是带条件结算的结果。
type CompShareH3SettleReport struct {
	AlreadySettled bool
	Refund         float64
	Before, After  CompShareH3Ledger
	// 结算已提交之后清缓存的失败；退款本身已经成功，不得因此重退。
	CacheErr error
}

// CompShareH3RefundRepository 在 CompShareH3Repository 之上增加只读检查与带条件结算。
// 单独成接口，不改动既有接口，既有的替身与测试不受影响。
type CompShareH3RefundRepository interface {
	CompShareH3Repository
	InspectCompShareH3(ctx context.Context, id string, userID, keyID int64) (*CompShareH3RefundView, error)
	SettleCompShareH3Guarded(ctx context.Context, id string, userID, keyID int64, status, res string, seconds float64, guard *CompShareH3SettleGuard) (*CompShareH3SettleReport, error)
}

// invalidateAfterCompShareH3Settle 是结算提交之后的缓存清理，网关与退款工具共用同一份：
// Redis 里的用户余额缓存、密钥限速用量缓存，以及（有退款时）调度快照里的账号额度。
func (s *OpenAIGatewayService) invalidateAfterCompShareH3Settle(ctx context.Context, snap *CompShareH3Snapshot, refund float64) error {
	var errs []error
	if s.billingCacheService != nil {
		if err := s.billingCacheService.InvalidateUserBalance(ctx, snap.UserID); err != nil {
			errs = append(errs, fmt.Errorf("user balance cache: %w", err))
		}
		if err := s.billingCacheService.InvalidateAPIKeyRateLimit(ctx, snap.APIKeyID); err != nil {
			errs = append(errs, fmt.Errorf("api key rate limit cache: %w", err))
		}
	}
	if refund > 0 && s.schedulerSnapshot != nil && s.accountRepo != nil {
		account, err := s.accountRepo.GetByID(ctx, snap.AccountID)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("load account for scheduler snapshot: %w", err))
		case account != nil:
			if err := s.schedulerSnapshot.UpdateAccountInCache(ctx, account); err != nil {
				errs = append(errs, fmt.Errorf("scheduler snapshot: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}

// refundCompShareH3Guarded 与 settleCompShareH3(snap, "submission_rejected", "", 0) 是同一笔结算：
// 同一个事务函数、同一个状态、同一份缓存清理；多出来的只有锁内的清单核对。
func (s *OpenAIGatewayService) refundCompShareH3Guarded(ctx context.Context, snap *CompShareH3Snapshot, guard *CompShareH3SettleGuard) (*CompShareH3SettleReport, error) {
	repo, ok := s.usageBillingRepo.(CompShareH3RefundRepository)
	if !ok {
		return nil, errors.New("H3 billing unavailable")
	}
	report, err := repo.SettleCompShareH3Guarded(ctx, snap.RequestID, snap.UserID, snap.APIKeyID, "submission_rejected", "", 0, guard)
	if err != nil {
		return nil, err
	}
	if !report.AlreadySettled {
		report.CacheErr = s.invalidateAfterCompShareH3Settle(ctx, snap, report.Refund)
	}
	return report, nil
}

// H3AuthCacheInvalidator 清 API Key 认证缓存（含用户余额快照、密钥已用额度），由 APIKeyService 实现。
// 网关在 H3 请求结束时对该密钥做同样的事；独立进程没有明文密钥，按用户整体清。
type H3AuthCacheInvalidator interface {
	InvalidateAuthCacheByUserID(ctx context.Context, userID int64)
}

// CompShareH3Refunder 是 cmd/h3-refund 的服务层入口。
type CompShareH3Refunder struct {
	gateway   *OpenAIGatewayService
	repo      CompShareH3RefundRepository
	authCache H3AuthCacheInvalidator
}

// CompShareH3RefundBilling 是退款工具需要的账务仓储：网关用的那一个，加上只读检查与带条件结算。
type CompShareH3RefundBilling interface {
	UsageBillingRepository
	CompShareH3RefundRepository
}

// NewCompShareH3Refunder 的缓存相关依赖都可以为 nil（测试里用），生产里全部必须给。
func NewCompShareH3Refunder(repo CompShareH3RefundBilling, accounts AccountRepository, billing *BillingCacheService, scheduler *SchedulerSnapshotService, auth H3AuthCacheInvalidator) *CompShareH3Refunder {
	return &CompShareH3Refunder{
		gateway:   &OpenAIGatewayService{usageBillingRepo: repo, accountRepo: accounts, billingCacheService: billing, schedulerSnapshot: scheduler},
		repo:      repo,
		authCache: auth,
	}
}

// Inspect 只读：回执当前状态与各账本数字。
func (r *CompShareH3Refunder) Inspect(ctx context.Context, requestID string, userID, keyID int64) (*CompShareH3RefundView, error) {
	return r.repo.InspectCompShareH3(ctx, requestID, userID, keyID)
}

// Refund 在事务里核对清单条件后整笔退回；已结算的返回 AlreadySettled 且什么都不做，不符的返回 *CompShareH3GuardError。
func (r *CompShareH3Refunder) Refund(ctx context.Context, requestID string, userID, keyID int64, guard CompShareH3SettleGuard) (*CompShareH3SettleReport, error) {
	snap, err := r.repo.GetCompShareH3(ctx, requestID, userID, keyID)
	if err != nil {
		return nil, err
	}
	if snap == nil || snap.RequestID != requestID {
		return nil, &CompShareH3GuardError{Reason: "回执不存在（单号、用户或密钥不匹配）"}
	}
	report, err := r.gateway.refundCompShareH3Guarded(ctx, snap, &guard)
	if err != nil {
		return nil, err
	}
	if !report.AlreadySettled && r.authCache != nil {
		r.authCache.InvalidateAuthCacheByUserID(ctx, userID)
	}
	return report, nil
}
