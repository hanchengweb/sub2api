package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// H3 上游「HTTP 2xx 但正文是业务错误」的识别与处理。
//
// CompShare 官方文档（通用视频生成 API「错误处理」）原文：
// “业务错误会保留后端响应，HTTP 200 且 RetCode 非零也表示请求失败，可结合 Message 排查。”
// 其 H3 文档「错误响应」一节给出同形的 {"RetCode":8039,"Message":"job not found","request_uuid":"..."}，
// 并写明「查询请求本身返回 HTTP 或业务错误时，应按错误响应处理，不能据此直接把任务判为 failed」。
//
// 判成「明确没建单」（从而整笔退款）必须同时满足两条：
//  1. 2xx 且正文里有数值型、非零的错误码；
//  2. 正文里找不到任何任务号（task / task_id / task_ids / id 等）。
// 缺任何一条都保持原行为：不退款、不换家，等对方任务按原请求号查询。

type h3BizCategory string

const (
	h3BizSpaceFull    h3BizCategory = "space_full"          // 对方素材空间已满，需要清理后才能再建
	h3BizBalance      h3BizCategory = "insufficient_points" // 积分不足
	h3BizRateLimit    h3BizCategory = "rate_limit"          // 限流 / 容量
	h3BizAccount      h3BizCategory = "account_state"       // 账号欠费、过期、未实名等
	h3BizContent      h3BizCategory = "content_rejected"    // 内容审核
	h3BizParams       h3BizCategory = "invalid_params"      // 参数错误
	h3BizUnclassified h3BizCategory = "unclassified"        // 表里没有的码
)

// compShareH3RetCodes 是 CompShare RetCode 的分类表。
//
// 官方 H3 文档没有错误码表。这里只收两类有依据的码，依据写在每一行：
//   - 生产实测：2026-12-10 CompShare 直连 480p 请求返回的真实响应；
//   - 同站「常见错误码」页（GPU 产品页，同一平台的 2266xx 业务码段）：账号级的状态类，
//     适用于 H3 属于推断，没有 H3 实测。
//
// 表里没有的码一律按 unclassified 处理（见 h3BizPolicies），新码出现时先在 ops 错误里看到，再往这里加一行即可。
var compShareH3RetCodes = map[int64]h3BizCategory{
	226639: h3BizSpaceFull, // 生产实测：「空间已满，请删除部分素材或成片后重试」
	226601: h3BizAccount,   // GPU 常见错误码页：实例已欠费
	226602: h3BizAccount,   // GPU 常见错误码页：实例已过期
	226606: h3BizAccount,   // GPU 常见错误码页：账号未实名认证
	226604: h3BizRateLimit, // GPU 常见错误码页：当前资源不足，请稍后再试（容量类，不下线账号）
}

type h3BizPolicy struct {
	Failover   bool          // 还有别的 H3 账号时是否换家
	ParkFor    time.Duration // 临时下线时长；0 表示不下线
	ParkReason string
	Status     int // 回给用户的 HTTP 状态
	Code       string
	Message    string
}

// 回给用户的提示：不出现供应商名称，不转述对方原文（原文只进日志和运维错误记录）。
const (
	h3MsgUnavailable = "视频生成上游暂不可用，已全额退回，请稍后再试"
	h3MsgBusy        = "视频生成上游繁忙，已全额退回，请稍后再试"
	h3MsgContent     = "请求未通过内容审核或超出上游限制，已全额退回"
	h3MsgParams      = "上游未接受该请求，已全额退回"
)

// unclassified（表里没有的码）：退款，但不换家、不下线账号。
// 理由：没建单所以不会重复扣费，但无法判断它是内容/参数类（换家只会把同样的请求再送给另一家，
// 重复触发审核）还是账号类；贸然下线账号会在只有一个账号时把整条 H3 通道停掉。
// 退款加运维错误让人在第一次出现时就能看到并补表。
var h3BizPolicies = map[h3BizCategory]h3BizPolicy{
	// 空间满靠运维清理素材，十分钟后放一个请求探测；探测失败同样整笔退回，所以探得勤一点比停得久划算。
	h3BizSpaceFull:    {Failover: true, ParkFor: 10 * time.Minute, ParkReason: h3ParkReasonSpaceFull, Status: http.StatusServiceUnavailable, Code: "h3_upstream_unavailable", Message: h3MsgUnavailable},
	h3BizBalance:      {ParkFor: 30 * time.Minute, ParkReason: h3ParkReasonPayment, Status: http.StatusServiceUnavailable, Code: "h3_upstream_unavailable", Message: h3MsgUnavailable},
	h3BizAccount:      {Failover: true, ParkFor: 30 * time.Minute, ParkReason: h3ParkReasonAccount, Status: http.StatusServiceUnavailable, Code: "h3_upstream_unavailable", Message: h3MsgUnavailable},
	h3BizRateLimit:    {Status: http.StatusTooManyRequests, Code: "h3_upstream_busy", Message: h3MsgBusy},
	h3BizContent:      {Status: http.StatusUnprocessableEntity, Code: "h3_content_rejected", Message: h3MsgContent},
	h3BizParams:       {Status: http.StatusBadRequest, Code: "h3_request_rejected", Message: h3MsgParams},
	h3BizUnclassified: {Status: http.StatusServiceUnavailable, Code: "h3_upstream_unavailable", Message: h3MsgUnavailable},
}

// h3BusinessError 是一次「2xx 但明确没建单」的提交。
type h3BusinessError struct {
	Category   h3BizCategory
	Outcome    h3SubmissionOutcome // h3SubmissionFailover 或 h3SubmissionReject
	ParkFor    time.Duration
	ParkReason string
	// 秘塔：把正文里的错误折算成等价的 HTTP 状态，沿用 h3ClassifySubmission 与现有账号异常处理；CompShare 为 0。
	EquivalentStatus int
	UserStatus       int
	UserCode         string
	UserMessage      string
}

// h3ParseBusinessError 只做识别，不产生任何副作用。返回 nil 表示「不是明确没建单」，调用方保持原行为。
func h3ParseBusinessError(a *Account, httpStatus int, raw []byte) *h3BusinessError {
	if a == nil || httpStatus < 200 || httpStatus >= 300 || !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return nil
	}
	if h3BodyHasTaskReference(raw) {
		return nil
	}
	if a.IsMetasoH3Account() {
		return parseMetasoBusinessError(a, raw)
	}
	return parseCompShareBusinessError(raw)
}

func h3IntegralNonZero(v gjson.Result) (int64, bool) {
	if v.Type != gjson.Number || v.Num == 0 || v.Num != math.Trunc(v.Num) || math.Abs(v.Num) > 1e15 {
		return 0, false
	}
	return int64(v.Num), true
}

func parseCompShareBusinessError(raw []byte) *h3BusinessError {
	code, ok := h3IntegralNonZero(gjson.GetBytes(raw, "RetCode"))
	if !ok {
		return nil
	}
	category, known := compShareH3RetCodes[code]
	if !known {
		category = h3BizUnclassified
	}
	p := h3BizPolicies[category]
	outcome := h3SubmissionReject
	if p.Failover {
		outcome = h3SubmissionFailover
	}
	return &h3BusinessError{Category: category, Outcome: outcome, ParkFor: p.ParkFor, ParkReason: p.ParkReason, UserStatus: p.Status, UserCode: p.Code, UserMessage: p.Message}
}

// 秘塔官方文档只把错误写成非 2xx（type=error 的封装，error.http_code 与 HTTP 状态一致），
// 数字码 1002/1008/1026/2013 出现在它的错误消息里；成功响应里出现过 MiniMax 风格的 base_resp。
// 这里只在「2xx 且没有任务号」时把这两种封装折算成等价的 HTTP 状态，再走与真实 HTTP 状态完全相同的分类：
// 折算后分类为「不明」（5xx、404、409 等）的一律返回 nil，保持原行为。
func parseMetasoBusinessError(a *Account, raw []byte) *h3BusinessError {
	status := 0
	if gjson.GetBytes(raw, "type").String() == "error" && gjson.GetBytes(raw, "error").IsObject() {
		switch {
		case gjson.GetBytes(raw, "error.type").String() == "insufficient_balance_error":
			status = http.StatusPaymentRequired
		case gjson.GetBytes(raw, "error.type").String() == "rate_limit_error":
			status = http.StatusTooManyRequests
		default:
			n, err := strconv.Atoi(strings.TrimSpace(gjson.GetBytes(raw, "error.http_code").String()))
			if err != nil {
				return nil
			}
			status = n
		}
	} else if code, ok := h3IntegralNonZero(gjson.GetBytes(raw, "base_resp.status_code")); ok {
		switch code {
		case 1002:
			status = http.StatusTooManyRequests
		case 1008:
			status = http.StatusPaymentRequired
		case 1004, 2049:
			status = http.StatusUnauthorized
		case 1026, 1027:
			status = http.StatusUnprocessableEntity
		case 2013:
			status = http.StatusBadRequest
		default:
			return nil
		}
	} else {
		return nil
	}
	outcome := h3ClassifySubmission(a, status)
	if outcome == h3SubmissionUnknown {
		return nil
	}
	category := h3BizUnclassified
	switch status {
	case http.StatusTooManyRequests:
		category = h3BizRateLimit
	case http.StatusPaymentRequired:
		category = h3BizBalance
	case http.StatusUnauthorized, http.StatusForbidden:
		category = h3BizAccount
	case http.StatusUnprocessableEntity:
		category = h3BizContent
	case http.StatusBadRequest:
		category = h3BizParams
	}
	userStatus, userCode, userMessage := h3SubmissionRejection(a, status)
	return &h3BusinessError{Category: category, Outcome: outcome, EquivalentStatus: status, UserStatus: userStatus, UserCode: userCode, UserMessage: userMessage}
}

// h3BodyHasTaskReference 在整份正文里找任务号。宁可多认：任何非空的 task / task_id / task_ids / id，
// 或者无法解析，都按「可能已建单」处理。
func h3BodyHasTaskReference(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return true
	}
	return h3ValueHasTaskReference(v, 0)
}

func h3ValueHasTaskReference(v any, depth int) bool {
	if depth > 6 {
		return true
	}
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(k, "_", ""), "-", "")) {
			case "task", "taskid", "taskids", "id":
				if h3NonEmpty(child) {
					return true
				}
			}
			if h3ValueHasTaskReference(child, depth+1) {
				return true
			}
		}
	case []any:
		for _, child := range t {
			if h3ValueHasTaskReference(child, depth+1) {
				return true
			}
		}
	}
	return false
}

func h3NonEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(t) != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// ---- 证据：状态码、对方错误码、对方请求编号、截断到 1 KB 的脱敏原文 ----

const (
	h3EvidenceBodyMax  = 1024
	h3EvidenceValueMax = 300
)

// 这些键下的值可能带用户内容或可下载链接，整体不记。
var h3EvidenceDroppedKeys = map[string]bool{
	"content": true, "prompt": true, "text": true, "input": true, "request": true, "messages": true,
	"image": true, "images": true, "image_url": true, "audio_url": true, "video_url": true, "reference_images": true,
	"url": true, "urls": true, "download_url": true, "callback_url": true, "callback_token": true,
	"params": true, "parameters": true, "body": true,
}

var (
	h3DataURIRe  = regexp.MustCompile(`data:[A-Za-z0-9.+/-]+;base64,[A-Za-z0-9+/=_-]*`)
	h3URLRe      = regexp.MustCompile(`https?://[^\s"'<>)\]]+`)
	h3BearerRe   = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]+`)
	h3SKKeyRe    = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{6,}`)
	h3AuthRe     = regexp.MustCompile(`(?i)authorization\s*[:=]\s*\S+`)
	h3SigParamRe = regexp.MustCompile(`(?i)\b(signature|sign|token|expires|x-amz-[a-z-]+|accesskey|access_key|secret)=[^&\s"']+`)
	h3BlobRe     = regexp.MustCompile(`[A-Za-z0-9+/=_-]{80,}`)
	h3TokenRe    = regexp.MustCompile(`[^A-Za-z0-9_.:=\-]`)
)

// h3Redactor 记着这一次请求里不能进日志的东西：账号密钥、用户的提示词、参考图与音频地址。
type h3Redactor struct {
	secrets []string // 整串出现就替换
	texts   []string // 用户提示词：整串或任意连续 10 个字符重合就整句丢弃
}

func newH3Redactor(a *Account, request []byte) *h3Redactor {
	r := &h3Redactor{}
	if a != nil {
		if key := strings.TrimSpace(a.GetCredential("api_key")); key != "" {
			r.secrets = append(r.secrets, key)
		}
	}
	for _, item := range gjson.GetBytes(request, "content").Array() {
		switch item.Get("type").String() {
		case "text":
			if t := item.Get("text").String(); utf8.RuneCountInString(t) >= 4 {
				r.texts = append(r.texts, t)
			}
		case "image_url":
			r.secrets = append(r.secrets, h3NonBlank(item.Get("image_url.url").String())...)
		case "audio_url":
			r.secrets = append(r.secrets, h3NonBlank(item.Get("audio_url.url").String())...)
		}
	}
	if t := gjson.GetBytes(request, "prompt").String(); utf8.RuneCountInString(t) >= 4 {
		r.texts = append(r.texts, t)
	}
	return r
}

func h3NonBlank(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{s}
}

func capRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

func (r *h3Redactor) overlapsRequestText(s string) bool {
	rs := []rune(s)
	for _, t := range r.texts {
		w := 10
		if n := utf8.RuneCountInString(t); n < w {
			w = n
		}
		if w < 4 {
			continue
		}
		for i := 0; i+w <= len(rs); i++ {
			if strings.Contains(t, string(rs[i:i+w])) {
				return true
			}
		}
	}
	return false
}

func (r *h3Redactor) scrub(s string) string {
	s = capRunes(s, h3EvidenceValueMax)
	if r.overlapsRequestText(s) {
		return "[redacted: overlaps request content]"
	}
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	s = h3DataURIRe.ReplaceAllString(s, "[data-uri]")
	s = h3URLRe.ReplaceAllStringFunc(s, func(raw string) string {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			return u.Scheme + "://" + u.Host + "/[redacted]"
		}
		return "[url]"
	})
	s = h3BearerRe.ReplaceAllString(s, "Bearer [redacted]")
	s = h3SKKeyRe.ReplaceAllString(s, "[redacted-key]")
	s = h3AuthRe.ReplaceAllString(s, "authorization=[redacted]")
	s = h3SigParamRe.ReplaceAllString(s, "$1=[redacted]")
	s = h3BlobRe.ReplaceAllString(s, "[blob]")
	return s
}

func (r *h3Redactor) walk(v any, depth int) any {
	switch t := v.(type) {
	case map[string]any:
		if depth > 4 {
			return "[truncated]"
		}
		out := make(map[string]any, len(t))
		for k, child := range t {
			if isSensitiveKey(k) || h3EvidenceDroppedKeys[strings.ToLower(k)] {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = r.walk(child, depth+1)
		}
		return out
	case []any:
		if len(t) > 10 {
			t = t[:10]
		}
		out := make([]any, len(t))
		for i, child := range t {
			out[i] = r.walk(child, depth+1)
		}
		return out
	case string:
		return r.scrub(t)
	}
	return v
}

// body 返回脱敏后、不超过 1 KB 的原文。JSON 逐层脱敏后重新编码，其余按文本处理。
func (r *h3Redactor) body(raw []byte) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	var out string
	var parsed any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&parsed) == nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if enc.Encode(r.walk(parsed, 0)) == nil {
			out = strings.TrimSpace(buf.String())
		}
	}
	if out == "" {
		out = r.scrub(string(raw))
	}
	if len(out) > h3EvidenceBodyMax {
		cut := h3EvidenceBodyMax
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut] + "…"
	}
	return out
}

// h3Token 把对方的编号压成只含安全字符的短串，保证它不会夹带内容。
func h3Token(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 64 {
		s = s[:64]
	}
	return h3TokenRe.ReplaceAllString(s, "?")
}

func h3VendorCode(raw []byte) string {
	if v := gjson.GetBytes(raw, "RetCode"); v.Exists() {
		return "RetCode=" + h3Token(v.Raw)
	}
	if v := gjson.GetBytes(raw, "base_resp.status_code"); v.Exists() && v.Raw != "0" {
		return "base_resp.status_code=" + h3Token(v.Raw)
	}
	if gjson.GetBytes(raw, "error").IsObject() {
		var parts []string
		for _, k := range []string{"type", "code", "http_code"} {
			if v := gjson.GetBytes(raw, "error."+k); v.Exists() {
				parts = append(parts, "error."+k+"="+h3Token(v.String()))
			}
		}
		return strings.Join(parts, ",")
	}
	if v := gjson.GetBytes(raw, "task.error.code"); v.Exists() {
		return "task.error.code=" + h3Token(v.String())
	}
	return ""
}

func h3VendorRequestID(header http.Header, raw []byte) string {
	for _, k := range []string{"request_uuid", "request_id"} {
		if v := gjson.GetBytes(raw, k).String(); strings.TrimSpace(v) != "" {
			return h3Token(v)
		}
	}
	for _, k := range []string{"X-Request-Uuid", "X-Request-Id", "X-Kong-Request-Id"} {
		if v := header.Get(k); strings.TrimSpace(v) != "" {
			return h3Token(v)
		}
	}
	return ""
}

func h3VendorMessage(raw []byte) string {
	for _, k := range []string{"Message", "error.message", "task.error.message", "message"} {
		if v := gjson.GetBytes(raw, k); v.Type == gjson.String && strings.TrimSpace(v.String()) != "" {
			return v.String()
		}
	}
	return ""
}

// recordH3UpstreamEvidence 在 H3 提交、查询失败或返回认不出时留证据：
// 结构化日志加一条运维上游错误事件（后台可见）。内容只有状态码、对方错误码、对方请求编号和脱敏后的 1 KB 原文；
// 密钥、Authorization、带签名的链接、用户提示词和图片内容都不进。
// 返回脱敏后的原文，调用方可以接着放进自己的错误记录。
func (s *OpenAIGatewayService) recordH3UpstreamEvidence(c *gin.Context, a *Account, snap *CompShareH3Snapshot, endpoint GrokMediaEndpoint, status int, header http.Header, raw []byte, reason string) string {
	var request []byte
	requestID := ""
	if snap != nil {
		request, requestID = snap.Request, snap.RequestID
	}
	redactor := newH3Redactor(a, request)
	body := redactor.body(raw)
	code := h3VendorCode(raw)
	vendorRequestID := h3VendorRequestID(header, raw)
	message := redactor.scrub(h3VendorMessage(raw))
	op := "submit"
	if endpoint != GrokMediaEndpointVideosGenerations {
		op = "query"
	}
	var accountID int64
	var accountName string
	if a != nil {
		accountID, accountName = a.ID, a.Name
	}
	slog.Warn("h3.upstream_evidence",
		"vendor", h3Vendor(a), "operation", op, "reason", reason,
		"account_id", accountID, "gateway_request_id", requestID,
		"http_status", status, "vendor_code", code, "vendor_request_id", vendorRequestID,
		"vendor_message", message, "body", body)
	summary := strings.TrimSpace(fmt.Sprintf("H3 %s %s: %s", op, reason, strings.TrimSpace(code+" "+message)))
	setOpsUpstreamError(c, status, summary, body)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform: PlatformGrok, AccountID: accountID, AccountName: accountName,
		UpstreamStatusCode: status, UpstreamRequestID: vendorRequestID,
		UpstreamURL:          h3EvidenceURL(a, endpoint),
		UpstreamResponseBody: body,
		Kind:                 "h3_" + reason, Reason: reason,
		Message: summary, Detail: body,
	})
	return body
}

func h3EvidenceURL(a *Account, endpoint GrokMediaEndpoint) string {
	if a == nil {
		return ""
	}
	if endpoint == GrokMediaEndpointVideosGenerations {
		return safeUpstreamURL(h3BaseURL(a) + H3UpstreamPath(a))
	}
	return safeUpstreamURL(h3BaseURL(a) + strings.TrimSuffix(H3UpstreamPath(a), "video_generation") + "query/video_generation")
}

// rejectH3BusinessError 处理「2xx 但明确没建单」：留证据、按分类下线账号、整笔退回，
// 有别的 H3 账号时返回换家错误（由 handler 重新预留），否则立即回给用户「上游暂不可用，已退回」。
func (s *OpenAIGatewayService) rejectH3BusinessError(ctx context.Context, c *gin.Context, a *Account, snap *CompShareH3Snapshot, resp *http.Response, raw []byte, biz *h3BusinessError) error {
	s.recordH3UpstreamEvidence(c, a, snap, GrokMediaEndpointVideosGenerations, resp.StatusCode, resp.Header, raw, "business_error_"+string(biz.Category))
	switch {
	case biz.EquivalentStatus == http.StatusUnauthorized || biz.EquivalentStatus == http.StatusPaymentRequired || biz.EquivalentStatus == http.StatusForbidden:
		s.handleGrokAccountUpstreamError(ctx, a, biz.EquivalentStatus, resp.Header, raw)
	case biz.ParkFor > 0:
		s.tempUnscheduleGrok(ctx, a, biz.ParkFor, biz.ParkReason)
	}
	failover := biz.Outcome == h3SubmissionFailover && c.GetBool(H3FailoverAllowedKey)
	settled := "submission_rejected"
	if failover {
		settled = h3SubmissionFailoverStatus
	}
	if err := s.settleCompShareH3(ctx, snap, settled, "", 0); err != nil {
		return err
	}
	rejection := &H3SubmissionFailoverError{
		RequestID: snap.RequestID, AccountID: a.ID, Vendor: h3Vendor(a), Status: biz.UserStatus, Code: biz.UserCode, Message: biz.UserMessage,
		Category: string(biz.Category), UpstreamStatus: resp.StatusCode, UpstreamCode: h3VendorCode(raw), UpstreamRequestID: h3VendorRequestID(resp.Header, raw),
	}
	rejection.adjustForLine(snap.Line)
	if failover {
		return rejection
	}
	rejection.WriteResponse(c)
	return fmt.Errorf("%s H3 business error %s", rejection.Vendor, biz.Category)
}
