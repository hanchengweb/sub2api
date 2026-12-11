package service

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// H3 线路的管理接口背后的服务：读当前线路与各线路状态，以及运营在 CRM 切换线路。
// 网关是这个值唯一的所有者；CRM 只负责转发与审计（见 contract 4.1.1）。

const (
	// H3LineErrVersionConflict 等是管理接口的固定错误码（响应体的 message），CRM 按「状态码 + 错误码」同时对上才认。
	H3LineErrVersionConflict = "h3_line_version_conflict"
	H3LineErrNoAccount       = "h3_line_no_account"
	H3LineErrInvalid         = "h3_line_invalid"
	H3LineErrOperatorMissing = "h3_line_operator_required"

	h3LineReasonMaxRunes = 200
)

// H3LineAccountLister 列出平台下的账号（含已暂停的），用来数每条线路有几个账号在服务。
type H3LineAccountLister interface {
	ListByPlatform(ctx context.Context, platform string) ([]Account, error)
}

type H3LineAdminService struct {
	settings *SettingService
	accounts H3LineAccountLister
	now      func() time.Time
}

func NewH3LineAdminService(settings *SettingService, accounts H3LineAccountLister) *H3LineAdminService {
	return &H3LineAdminService{settings: settings, accounts: accounts, now: time.Now}
}

// ProvideH3LineAdminService 是 Wire 用的构造函数：账号仓库满足 H3LineAccountLister。
func ProvideH3LineAdminService(settings *SettingService, accounts AccountRepository) *H3LineAdminService {
	return NewH3LineAdminService(settings, accounts)
}

// H3LineAccounts 是一条线路的账号数。total 是这家上游在网关里的 H3 账号数；
// schedulable 是其中现在能接单的（可调度，且账号映射里有这条线路的名字）；paused 是其余的。
type H3LineAccounts struct {
	Total       int `json:"total"`
	Schedulable int `json:"schedulable"`
	Paused      int `json:"paused"`
}

type H3LineInfo struct {
	ID       string         `json:"id"`
	Label    string         `json:"label"`
	Serving  bool           `json:"serving"`
	Accounts H3LineAccounts `json:"accounts"`
	Spec     H3LineSpec     `json:"spec"`
}

// H3LineState 是 GET 与 PUT 成功时返回的结构。
type H3LineState struct {
	// Line 是运营配置：compshare / metaso / auto。
	Line string `json:"line"`
	// Effective 是现在新任务实际会走的线路；auto 时是账号优先级最高的那一家，没有可用账号时省略。
	Effective    string  `json:"effective,omitempty"`
	Version      int     `json:"version"`
	UpdatedAt    *string `json:"updated_at"`
	UpdatedBy    *string `json:"updated_by"`
	PreviousLine *string `json:"previous_line"`
	// Lines 固定两项：compshare、metaso。
	Lines []H3LineInfo `json:"lines"`
	// EffectiveAfterSeconds 只在 PUT 成功时出现：其他网关实例最迟这么久之后也会读到新值。
	EffectiveAfterSeconds int `json:"effective_after_seconds,omitempty"`
}

// H3LineError 是管理接口的业务错误：状态码与错误码固定；冲突类错误带着当前完整状态。
type H3LineError struct {
	Status  int
	Code    string
	Message string
	State   *H3LineState
}

func (e *H3LineError) Error() string { return e.Code }

// H3LineSwitchRequest 是 PUT 的请求；ExpectedVersion 必须等于当前版本。
type H3LineSwitchRequest struct {
	Line            string
	ExpectedVersion int
	OperatorID      string
	OperatorName    string
	Reason          string
}

var h3LineLabels = map[string]string{H3PolicyCompShare: "优云", H3PolicyMetaso: "秘塔"}

// State 读当前状态：绕过缓存直接读库，所以刚写入的值立刻可见。
func (s *H3LineAdminService) State(ctx context.Context) (*H3LineState, error) {
	policy, _, err := s.settings.ReadH3LinePolicyFresh(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := s.listAccounts(ctx)
	if err != nil {
		return nil, err
	}
	return buildH3LineState(policy, accounts), nil
}

// Switch 切换线路。读-改-写按整条值做比较后写入：两人同时改，只有一个成功，另一个得到版本冲突与最新状态。
func (s *H3LineAdminService) Switch(ctx context.Context, req H3LineSwitchRequest) (*H3LineState, error) {
	target, ok := NormalizeH3PolicyLine(req.Line)
	if !ok {
		return nil, &H3LineError{Status: http.StatusBadRequest, Code: H3LineErrInvalid, Message: "line must be compshare, metaso or auto"}
	}
	if req.ExpectedVersion < 0 {
		return nil, &H3LineError{Status: http.StatusBadRequest, Code: H3LineErrInvalid, Message: "expected_version must not be negative"}
	}
	if utf8.RuneCountInString(req.Reason) > h3LineReasonMaxRunes {
		return nil, &H3LineError{Status: http.StatusBadRequest, Code: H3LineErrInvalid, Message: "reason must be at most 200 characters"}
	}
	operatorName := strings.TrimSpace(req.OperatorName)
	operatorID := strings.TrimSpace(req.OperatorID)
	if operatorName == "" && operatorID == "" {
		return nil, &H3LineError{Status: http.StatusUnprocessableEntity, Code: H3LineErrOperatorMissing, Message: "operator is required"}
	}

	current, raw, err := s.settings.ReadH3LinePolicyFresh(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := s.listAccounts(ctx)
	if err != nil {
		return nil, err
	}
	if current.Version != req.ExpectedVersion {
		return nil, &H3LineError{Status: http.StatusConflict, Code: H3LineErrVersionConflict, Message: "the line was changed by someone else", State: buildH3LineState(current, accounts)}
	}
	// 不允许切到没有可用账号的线路：新任务会全部落到「暂时不可用」。auto 不指定线路，不受此限。
	if target != H3PolicyAuto && !h3LineServing(accounts, target) {
		return nil, &H3LineError{Status: http.StatusConflict, Code: H3LineErrNoAccount, Message: "the target line has no account that can serve it", State: buildH3LineState(current, accounts)}
	}

	previous := current.Line
	if target == current.Line {
		previous = current.PreviousLine
	}
	updatedBy := operatorName
	if updatedBy == "" {
		updatedBy = operatorID
	}
	next := H3LinePolicy{
		Line: target, Version: current.Version + 1, UpdatedAt: s.now().UTC().Format(time.RFC3339),
		UpdatedBy: updatedBy, PreviousLine: previous, UpdatedByID: operatorID, Reason: strings.TrimSpace(req.Reason),
	}
	swapped, err := s.settings.WriteH3LinePolicy(ctx, raw, next)
	if err != nil {
		return nil, err
	}
	if !swapped {
		// 读到写入之间有人改了：读最新的值，让调用方带着它重新确认。
		latest, _, readErr := s.settings.ReadH3LinePolicyFresh(ctx)
		if readErr != nil {
			return nil, readErr
		}
		return nil, &H3LineError{Status: http.StatusConflict, Code: H3LineErrVersionConflict, Message: "the line was changed by someone else", State: buildH3LineState(latest, accounts)}
	}
	state := buildH3LineState(next, accounts)
	state.EffectiveAfterSeconds = int(h3LinePolicyCacheTTL / time.Second)
	return state, nil
}

func (s *H3LineAdminService) listAccounts(ctx context.Context) ([]Account, error) {
	if s.accounts == nil {
		return nil, nil
	}
	return s.accounts.ListByPlatform(ctx, PlatformGrok)
}

// h3LineAccounts 数这条线路的账号。线路名固定一家上游；账号映射里没有线路名就是停接。
func h3LineAccounts(accounts []Account, policyLine string) H3LineAccounts {
	model := h3PolicyLineModel(policyLine)
	var counts H3LineAccounts
	for i := range accounts {
		a := &accounts[i]
		if !a.IsH3VideoAccount() || h3Vendor(a) != H3LineVendor(model) {
			continue
		}
		counts.Total++
		if a.IsSchedulable() && H3AccountServesLine(a, model) {
			counts.Schedulable++
		}
	}
	counts.Paused = counts.Total - counts.Schedulable
	return counts
}

func h3LineServing(accounts []Account, policyLine string) bool {
	return h3LineAccounts(accounts, policyLine).Schedulable > 0
}

// h3AutoEffectiveLine 是「自动」下新任务会先走的线路：能接 H3 的可调度账号里优先级最高（数值最小）的那一家。
func h3AutoEffectiveLine(accounts []Account) string {
	best, line := 0, ""
	for i := range accounts {
		a := &accounts[i]
		if !a.IsH3VideoAccount() || !a.IsSchedulable() || a.GetMappedModel(CompShareH3Model) != CompShareH3Model {
			continue
		}
		if line == "" || a.Priority < best {
			best = a.Priority
			if a.IsMetasoH3Account() {
				line = H3PolicyMetaso
			} else {
				line = H3PolicyCompShare
			}
		}
	}
	return line
}

func buildH3LineState(policy H3LinePolicy, accounts []Account) *H3LineState {
	state := &H3LineState{
		Line:         policy.Line,
		Version:      policy.Version,
		UpdatedAt:    nonEmpty(policy.UpdatedAt),
		UpdatedBy:    nonEmpty(policy.UpdatedBy),
		PreviousLine: nonEmpty(policy.PreviousLine),
	}
	switch policy.Line {
	case H3PolicyCompShare, H3PolicyMetaso:
		state.Effective = policy.Line
	default:
		state.Effective = h3AutoEffectiveLine(accounts)
	}
	for _, id := range []string{H3PolicyCompShare, H3PolicyMetaso} {
		counts := h3LineAccounts(accounts, id)
		state.Lines = append(state.Lines, H3LineInfo{
			ID: id, Label: h3LineLabels[id], Serving: counts.Schedulable > 0, Accounts: counts, Spec: H3SpecForLine(h3PolicyLineModel(id)),
		})
	}
	return state
}

func nonEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
