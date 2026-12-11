package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// SettingKeyH3LinePolicy 是 MiniMax-H3 当前走哪条线路的运营开关（settings 表一行）。
//
// 值是 JSON：
//
//	{"line":"compshare","version":7,"updated_at":"2026-12-11T10:00:00Z","updated_by":"运营员工显示名","previous_line":"metaso"}
//
// 行不存在、JSON 损坏、line 不是 compshare / metaso / auto 之一，一律视同 auto（旧名行为：按账号优先级用，
// 明确没建单才换另一家）。线路由运营在 CRM 配置，网关在入口把请求体里的模型名改写成目标线路名，下游一行不用改。
//
// 读取走进程内缓存（3 秒），写入所在实例立即失效；多实例时其他实例最坏滞后一个缓存周期。
// 读库失败时沿用上一次成功读到的值；冷启动且读失败才回落 auto，并记 warn 日志。
const SettingKeyH3LinePolicy = "h3_line_policy"

// 策略里的线路取值。auto 是未配置时的默认，也是运营主动选的「一家明确没接单时换另一家」。
const (
	H3PolicyAuto      = "auto"
	H3PolicyCompShare = "compshare"
	H3PolicyMetaso    = "metaso"
)

// H3LineTestHeader 是管理员单测一条线路用的请求头；只对管理员密钥生效，其他人带了也忽略。
const H3LineTestHeader = "X-H3-Line-Test"

const (
	h3LinePolicyCacheTTL  = 3 * time.Second
	h3LinePolicyDBTimeout = 2 * time.Second
)

// H3LinePolicy 是 settings 里存的那一行。
type H3LinePolicy struct {
	Line         string `json:"line"`
	Version      int    `json:"version"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	UpdatedBy    string `json:"updated_by,omitempty"`
	PreviousLine string `json:"previous_line,omitempty"`
	// 以下两个只用于事后追溯（管理接口的审计中间件会把 PUT 请求体脱敏），不在 GET 里返回。
	UpdatedByID string `json:"updated_by_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// LineModel 返回策略线路对应的模型名；auto 返回空串（走旧名行为）。
func (p H3LinePolicy) LineModel() string { return h3PolicyLineModel(p.Line) }

func h3PolicyLineModel(line string) string {
	switch line {
	case H3PolicyCompShare:
		return H3LineCompShareModel
	case H3PolicyMetaso:
		return H3LineMetasoModel
	}
	return ""
}

// H3PolicyLineOfModel 把线路的模型名转回策略值；不是线路名返回空串。
func H3PolicyLineOfModel(model string) string {
	switch strings.TrimSpace(model) {
	case H3LineCompShareModel:
		return H3PolicyCompShare
	case H3LineMetasoModel:
		return H3PolicyMetaso
	}
	return ""
}

// NormalizeH3PolicyLine 规范化外部传入的策略值；不是三个取值之一时 ok=false。
func NormalizeH3PolicyLine(line string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case H3PolicyCompShare:
		return H3PolicyCompShare, true
	case H3PolicyMetaso:
		return H3PolicyMetaso, true
	case H3PolicyAuto:
		return H3PolicyAuto, true
	}
	return "", false
}

// parseH3LinePolicy 解析存储值；损坏或线路不合法时按 auto 处理，版本号尽量保留。
func parseH3LinePolicy(raw string) H3LinePolicy {
	raw = strings.TrimSpace(raw)
	var policy H3LinePolicy
	if raw == "" || json.Unmarshal([]byte(raw), &policy) != nil {
		return H3LinePolicy{Line: H3PolicyAuto}
	}
	line, ok := NormalizeH3PolicyLine(policy.Line)
	if !ok {
		line = H3PolicyAuto
	}
	policy.Line = line
	if policy.Version < 0 {
		policy.Version = 0
	}
	return policy
}

type cachedH3LinePolicy struct {
	value     H3LinePolicy
	expiresAt int64
}

// H3LinePolicy 返回当前策略。在网关热路径上调用，读的是进程内缓存。
func (s *SettingService) H3LinePolicy(ctx context.Context) H3LinePolicy {
	if s == nil {
		return H3LinePolicy{Line: H3PolicyAuto}
	}
	if cached, ok := s.h3LinePolicyCache.Load().(*cachedH3LinePolicy); ok && cached != nil && time.Now().UnixNano() < cached.expiresAt {
		return cached.value
	}
	result, _, _ := s.h3LinePolicySF.Do(SettingKeyH3LinePolicy, func() (any, error) {
		previous, _ := s.h3LinePolicyCache.Load().(*cachedH3LinePolicy)
		if previous != nil && time.Now().UnixNano() < previous.expiresAt {
			return previous.value, nil
		}
		generation := s.h3LinePolicyGeneration.Load()
		value, _, err := s.ReadH3LinePolicyFresh(ctx)
		if err != nil {
			if previous != nil {
				// 读库失败（不是「没配」）：沿用上一次读到的值，瞬时的库抖动不该让新任务悄悄改走另一条线路。
				value = previous.value
			} else {
				value = H3LinePolicy{Line: H3PolicyAuto}
			}
			logger.L().Warn("h3_line_policy.read_failed", zap.Error(err), zap.Bool("kept_previous", previous != nil))
		}
		// 读的过程中有人写入并失效了缓存：这次读到的可能是旧值，不放进缓存。
		if s.h3LinePolicyGeneration.Load() == generation {
			s.h3LinePolicyCache.Store(&cachedH3LinePolicy{value: value, expiresAt: time.Now().Add(h3LinePolicyCacheTTL).UnixNano()})
		}
		return value, nil
	})
	value, _ := result.(H3LinePolicy)
	if value.Line == "" {
		value.Line = H3PolicyAuto
	}
	return value
}

// InvalidateH3LinePolicyCache 让本进程下一次读取重新读库。
func (s *SettingService) InvalidateH3LinePolicyCache() {
	if s == nil {
		return
	}
	s.h3LinePolicyGeneration.Add(1)
	s.h3LinePolicyCache.Store((*cachedH3LinePolicy)(nil))
}

// ReadH3LinePolicyFresh 绕过缓存直接读库，并返回读到的原始值（行不存在时 raw 为 nil）。
// 管理接口用它取当前版本，并把 raw 作为写入时的比较基准。
func (s *SettingService) ReadH3LinePolicyFresh(ctx context.Context) (policy H3LinePolicy, raw *string, err error) {
	if s == nil || s.settingRepo == nil {
		return H3LinePolicy{Line: H3PolicyAuto}, nil, nil
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h3LinePolicyDBTimeout)
	defer cancel()
	value, err := s.settingRepo.GetValue(dbCtx, SettingKeyH3LinePolicy)
	if errors.Is(err, ErrSettingNotFound) {
		return H3LinePolicy{Line: H3PolicyAuto}, nil, nil
	}
	if err != nil {
		return H3LinePolicy{}, nil, err
	}
	return parseH3LinePolicy(value), &value, nil
}

// SettingCompareAndSwapper 是 settings 仓库的可选能力：仅当这一行当前的整条值等于 expected 时才写入。
// expected 为 nil 表示这一行必须还不存在。策略值里带版本号，所以整条值比较就是版本比较。
type SettingCompareAndSwapper interface {
	CompareAndSwapValue(ctx context.Context, key string, expected *string, next string) (bool, error)
}

// ErrH3LinePolicyCASUnsupported 表示 settings 仓库不支持比较后写入，这时拒绝写策略，而不是退回无保护的覆盖写。
var ErrH3LinePolicyCASUnsupported = errors.New("h3 line policy store does not support compare-and-swap")

// WriteH3LinePolicy 在 expectedRaw 仍是当前值时写入新策略，返回是否写入。成功后本进程缓存立即失效。
func (s *SettingService) WriteH3LinePolicy(ctx context.Context, expectedRaw *string, next H3LinePolicy) (bool, error) {
	if s == nil || s.settingRepo == nil {
		return false, ErrH3LinePolicyCASUnsupported
	}
	swapper, ok := s.settingRepo.(SettingCompareAndSwapper)
	if !ok {
		return false, ErrH3LinePolicyCASUnsupported
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h3LinePolicyDBTimeout)
	defer cancel()
	swapped, err := swapper.CompareAndSwapValue(dbCtx, SettingKeyH3LinePolicy, expectedRaw, string(encoded))
	if err != nil {
		return false, err
	}
	if swapped {
		s.InvalidateH3LinePolicyCache()
	}
	return swapped, nil
}
