package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 秘塔（Metaso）MiniMax-H3 上游：与 CompShare 共用同一套任务记录、扣费、结算与恢复，
// 这里只放两家协议的差异（地址、请求体翻译、结果链接校验、错误语义、故障转移）。
const (
	metasoH3BaseURL = "https://metaso.cn"

	h3VendorCompShare = "compshare"
	h3VendorMetaso    = "metaso"

	// 上游明确没有建单、预留已整笔释放、请求将转给另一家上游。
	h3SubmissionFailoverStatus = "submission_failover"

	// 同一幂等键最多产生的预留次数（每换一家上游一次）。
	h3MaxSubmissionAttempts = 4

	// handler 在转发前写入，表示还有别的 H3 账号可接力；没有时按原样即时拒绝。
	H3FailoverAllowedKey = "h3_failover_allowed"
)

// 请求超出秘塔价格表覆盖范围或能力范围时，不能交给秘塔（价格口径会和用户侧不一致）。
var ErrH3VendorIneligible = errors.New("H3 request is not supported by this upstream")

func (a *Account) IsMetasoH3Account() bool {
	if a == nil || a.Platform != PlatformGrok || a.Type != AccountTypeAPIKey {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(a.GetCredential("base_url")))
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "metaso.cn") &&
		(u.Port() == "" || u.Port() == "443") && u.User == nil && strings.Trim(u.Path, "/") == "" && u.RawQuery == "" && u.Fragment == ""
}

// IsH3VideoAccount 判断账号是否走 H3 异步视频协议（CompShare 或秘塔）。
func (a *Account) IsH3VideoAccount() bool { return a.IsCompShareH3Account() || a.IsMetasoH3Account() }

func h3Vendor(a *Account) string {
	if a.IsMetasoH3Account() {
		return h3VendorMetaso
	}
	return h3VendorCompShare
}

func h3BaseURL(a *Account) string {
	if a.IsMetasoH3Account() {
		return metasoH3BaseURL
	}
	return compShareH3BaseURL
}

// H3UpstreamPath 返回提交端点路径，仅用于用量记录里的上游端点标注。
func H3UpstreamPath(a *Account) string {
	if a.IsMetasoH3Account() {
		return "/api/minimax/v2/video_generation"
	}
	return "/minimax/v2/video_generation"
}

// 秘塔的 H3 单价表按「≤15 秒、≤5 张免费参考图、无参考音视频」计价；
// 超出这些条件的请求在秘塔上价格不同，必须留给 CompShare。
func metasoH3Eligible(canonical []byte) error {
	if reason := metasoH3Violation(canonical); reason != "" {
		return &h3VendorIneligibleError{reason: reason}
	}
	return nil
}

// h3VendorIneligibleError 是 ErrH3VendorIneligible 带上具体原因的形式；文本与此前的 fmt.Errorf("%w: %s") 相同。
type h3VendorIneligibleError struct{ reason string }

func (e *h3VendorIneligibleError) Error() string {
	return ErrH3VendorIneligible.Error() + ": " + e.reason
}
func (e *h3VendorIneligibleError) Unwrap() error { return ErrH3VendorIneligible }

// H3VendorIneligibleSpecError 把「这家上游接不了」转成给用户看的规格说明（中性文案，不含上游名）。
// 没有别的上游可换时回给用户；不是这类错误时 ok=false。
func H3VendorIneligibleSpecError(err error) (*H3SpecError, bool) {
	var ineligible *h3VendorIneligibleError
	if !errors.As(err, &ineligible) {
		return nil, false
	}
	return &H3SpecError{Reason: ineligible.reason, Message: h3SpecMessage(ineligible.reason, metasoH3Spec())}, true
}

// 违反规格的几类原因。字符串同时用作 ErrH3VendorIneligible 的说明（只进日志与内部错误，不回给用户），别改。
const (
	h3ViolationResolution = "resolution"
	h3ViolationDuration   = "duration over 15s"
	h3ViolationAudio      = "reference audio"
	h3ViolationImages     = "image count"
	h3ViolationAdaptive   = "adaptive ratio needs an image"
)

// metasoH3Violation 返回第一条违反秘塔价目范围的原因，没有返回空串。规格数值在 h3_line_spec.go 里只写一份。
func metasoH3Violation(canonical []byte) string { return h3SpecViolation(canonical, metasoH3Spec()) }

// buildMetasoH3Body 把规范化后的请求翻译成秘塔的请求体。
// 付费开关一律显式关闭：fast_mode、Context IR 不传会跟随控制台设置，可能多扣钱。
func buildMetasoH3Body(canonical []byte) ([]byte, error) {
	if err := metasoH3Eligible(canonical); err != nil {
		return nil, err
	}
	var content []map[string]any
	if json.Unmarshal([]byte(gjson.GetBytes(canonical, "content").Raw), &content) != nil || len(content) == 0 {
		return nil, errors.New("invalid H3 content")
	}
	for _, item := range content {
		if item["type"] == "image_url" {
			if role, _ := item["role"].(string); role == "" {
				item["role"] = "first_frame"
			}
		}
	}
	resolution := map[string]string{"480P": "480p", "768P": "768P", "1080P": "1080p", "2K": "2K"}[gjson.GetBytes(canonical, "resolution").String()]
	out := map[string]any{
		"model":               CompShareH3Model,
		"content":             content,
		"resolution":          resolution,
		"duration":            int(gjson.GetBytes(canonical, "duration").Int()),
		"ratio":               gjson.GetBytes(canonical, "ratio").String(),
		"fast_mode":           false,
		"context_ir_enabled":  false,
		"generate_tail_frame": false,
		"generate_audio":      !gjson.GetBytes(canonical, "mute_audio").Bool(),
		"aigc_watermark":      gjson.GetBytes(canonical, "aigc_watermark").Bool(),
	}
	return json.Marshal(out)
}

// 真实冒烟（2026-12-09）观察到：任务查询返回的结果链接主机是 files.metaso.cn，而不是 API 的 metaso.cn；
// 链接自带签名与过期时间（观察到约 7 天），下载时不带 Authorization。
var metasoH3ContentHosts = map[string]bool{"metaso.cn": true, "files.metaso.cn": true}

func metasoH3ContentURL(body []byte) (string, error) {
	if gjson.GetBytes(body, "task.status").String() != "succeeded" {
		return "", errors.New("H3 video is not ready")
	}
	u, err := url.Parse(gjson.GetBytes(body, "task.content.url").String())
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") ||
		!metasoH3ContentHosts[strings.ToLower(u.Hostname())] || !strings.HasPrefix(u.Path, "/api/minimax/v2/video_generation/") {
		return "", errors.New("Metaso returned an unsupported video content URL")
	}
	return u.String(), nil
}

// h3ContentURL 按账号所属上游校验并取出结果视频链接。
func h3ContentURL(a *Account, body []byte) (string, error) {
	if a.IsMetasoH3Account() {
		return metasoH3ContentURL(body)
	}
	return compShareH3ContentURL(body)
}

// 两家的任务状态集合不同：秘塔多一个 processing，对客户端统一报 running。
func h3NormalizeStatus(a *Account, status string) string {
	if a.IsMetasoH3Account() && status == "processing" {
		return "running"
	}
	return status
}

// 同一幂等键第 n 次预留的请求号。第 0 次与历史行为完全一致。
func h3AttemptRequestID(userID, keyID int64, id string, attempt int) string {
	seed := fmt.Sprintf("%d:%d:%s", userID, keyID, id)
	if attempt > 0 {
		seed = fmt.Sprintf("%s#%d", seed, attempt)
	}
	digest := sha256.Sum256([]byte(seed))
	return "csh3-" + hex.EncodeToString(digest[:])[:56]
}

// H3SubmissionFailoverError 表示上游明确没有建单，预留已释放，应交给下一家上游。
// 没有下一家时由调用方用 Status/Code/Message 把拒绝原样回给用户。
type H3SubmissionFailoverError struct {
	RequestID string
	AccountID int64
	Vendor    string
	Status    int
	Code      string
	Message   string
	// 以下只用于日志：HTTP 2xx 里的业务错误分类、对方的 HTTP 状态、对方错误码与请求编号。不回给用户。
	Category          string
	UpstreamStatus    int
	UpstreamCode      string
	UpstreamRequestID string
}

func (e *H3SubmissionFailoverError) Error() string {
	return fmt.Sprintf("%s rejected H3 submission with HTTP %d", e.Vendor, e.Status)
}

func (e *H3SubmissionFailoverError) WriteResponse(c *gin.Context) {
	c.JSON(e.Status, gin.H{"id": e.RequestID, "request_id": e.RequestID, "status": "failed", "error": gin.H{"code": e.Code, "message": e.Message}})
}

// h3SubmissionOutcome 对一次提交的 HTTP 状态分类。
// reject：明确没建单，整笔退回并结束；failover：明确没建单，可换另一家；unknown：不确定，保留预留不重提。
type h3SubmissionOutcome int

const (
	h3SubmissionUnknown h3SubmissionOutcome = iota
	h3SubmissionReject
	h3SubmissionFailover
)

func h3ClassifySubmission(a *Account, status int) h3SubmissionOutcome {
	if a.IsMetasoH3Account() {
		switch status {
		case 400, 401, 402, 403, 429:
			return h3SubmissionFailover
		case 422:
			return h3SubmissionReject
		}
		return h3SubmissionUnknown
	}
	switch status {
	case 401, 403, 429:
		return h3SubmissionFailover
	case 400, 422:
		return h3SubmissionReject
	}
	return h3SubmissionUnknown
}

// 拒绝信息不得暴露上游身份细节：401/402/403 是我们自己的凭据或余额问题，对用户统一报上游暂不可用。
// 优云一侧沿用原来的 HTTP 状态，只把错误码与文案换成中性的（原先写着上游名字）。
func h3SubmissionRejection(a *Account, status int) (httpStatus int, code, message string) {
	if !a.IsMetasoH3Account() {
		return status, "h3_request_rejected", h3MsgParams
	}
	switch status {
	case 400:
		return 400, "h3_request_rejected", h3MsgParams
	case 422:
		return 422, "h3_content_rejected", h3MsgContent
	case 429:
		return 429, "h3_upstream_busy", h3MsgBusy
	default:
		return 503, "h3_upstream_unavailable", h3MsgUnavailable
	}
}

// 连接建立之前的失败（拨号、代理握手、域名解析）：请求一个字节都没发出，上游不可能建单。
func isH3PreSendTransportError(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect")
}

// H3FailoverCandidates 返回在分组内仍可接力的 H3 账号数，以及按严格优先级应被暂时排除的低优先级账号。
// 默认调度器是优先级、负载、错误率的加权混合，不是严格优先级；H3 需要「秘塔优先、CompShare 兜底」这种确定行为，
// 所以这里只让最小 priority 数值（最高优先级）的那一档参与选择。优先级仍然是后台账号字段，改动不需要发版。
func (s *OpenAIGatewayService) H3AccountTiers(ctx context.Context, groupID *int64, failed map[int64]struct{}) (lower map[int64]struct{}, available int) {
	if s == nil {
		return nil, 0
	}
	accounts, err := s.listSchedulableAccounts(ctx, groupID, PlatformGrok)
	if err != nil {
		return nil, 0
	}
	best, found := 0, false
	for i := range accounts {
		a := &accounts[i]
		if !a.IsH3VideoAccount() || a.GetMappedModel(CompShareH3Model) != CompShareH3Model {
			continue
		}
		if _, skip := failed[a.ID]; skip {
			continue
		}
		available++
		if !found || a.Priority < best {
			best, found = a.Priority, true
		}
	}
	lower = map[int64]struct{}{}
	for i := range accounts {
		a := &accounts[i]
		if a.IsH3VideoAccount() && found && a.Priority > best {
			lower[a.ID] = struct{}{}
		}
	}
	return lower, available
}
