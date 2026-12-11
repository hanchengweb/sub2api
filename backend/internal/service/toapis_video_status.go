package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ToAPI 的兼容路由 GET /v1/videos/{id} 对一类任务固定回 HTTP 501：
//
//	{"code":"not_implemented","message":"生成失败: 任务处理失败","data":null}
//
// 2026-12-11 在生产实测：grok-video-1.5 的三笔已完成任务（验签的 generation.completed 回调都已收到）
// 在这条路由上都是 501，而 GET /v1/videos/generations/{id} 回 200 + status=completed + result.data[0].url，
// 兼容路由的 /content 也能正常下载。501 是这条路由对这类任务的固定行为，不是任务终态：
// 原来的处理把它当 5xx 转成 503「继续查」，用户永远拿不到成片，还会让 ToAPI 账号被临时下线 2 分钟。
//
// 现在遇到 501 时改查 /v1/videos/generations/{id}，按它的结论回答：
//   - 已完成（带成片地址）：回 200 + completed；
//   - 明确失败：回 200 + failed，由原有的失败退款路径（result.TaskFailed）退一次；
//   - 还在跑：原样回它的非终态；
//   - 查不到、超时、5xx、读不懂：一律回 200 + running，不退款、不结算。
//
// 为什么不凭 webhook_events 里的完成回调：那张表只存事件号、类型和任务号，不存成片地址，
// 要存就得加迁移；而 generations 路由本身就返回权威状态和地址。
const (
	// toAPIsVideoGenerationTimeout 是改查 generations 路由的单次上游调用上限。客户端每次查询自己有约 15 秒的超时，
	// 网关必须先于它结束，客户端才会拿到「处理中」而不是超时。
	toAPIsVideoGenerationTimeout = 8 * time.Second
	// toAPIsVideoGenerationMaxBody 限制读入的正文大小：状态正文只有几百字节。
	toAPIsVideoGenerationMaxBody = 1 << 20
)

// isToAPIsVideoAccount 判断账号是否是指向 ToAPI 的 Grok API Key 账号。
// 只认主机名：只有这个上游的兼容路由有上面的 501 行为，别的上游（xAI 官方、其他中转）保持原处理。
func isToAPIsVideoAccount(account *Account) bool {
	if account == nil || !account.IsGrok() || account.Type != AccountTypeAPIKey ||
		account.IsH3VideoAccount() || account.IsArkVideoAccount() {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(account.GetGrokMediaBaseURL()))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, domain := range []string{"toapis.cn", "toapis.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// toAPIsGenerationState 是 generations 路由对一个任务的结论。
type toAPIsGenerationState int

const (
	// toAPIsGenerationInconclusive：查不到、超时、5xx、读不懂、编号对不上。按处理中回答。
	toAPIsGenerationInconclusive toAPIsGenerationState = iota
	// toAPIsGenerationRunning：上游明确回了非终态。
	toAPIsGenerationRunning
	// toAPIsGenerationCompleted：已完成且带成片地址。
	toAPIsGenerationCompleted
	// toAPIsGenerationFailed：明确的终态失败。
	toAPIsGenerationFailed
)

type toAPIsGenerationResult struct {
	state   toAPIsGenerationState
	body    []byte // 已去掉不该给客户的字段；只在 running / completed / failed 时有值
	headers http.Header
	reason  string // 只用于日志
}

// toAPIsVideoGenerationsURL 返回 generations 路由的地址。
func toAPIsVideoGenerationsURL(account *Account, s *OpenAIGatewayService, requestID string) (string, error) {
	validator, err := grokBaseURLValidator(account, s.cfg)
	if err != nil {
		return "", err
	}
	base, err := xai.BuildVideosGenerationsURLWithValidator(account.GetGrokMediaBaseURL(), validator)
	if err != nil {
		return "", err
	}
	return base + "/" + url.PathEscape(strings.TrimSpace(requestID)), nil
}

// queryToAPIsVideoGeneration 向 generations 路由问一次任务的真实状态。只发 GET，不带请求体，不改任何状态。
func (s *OpenAIGatewayService) queryToAPIsVideoGeneration(ctx context.Context, account *Account, token, requestID string) toAPIsGenerationResult {
	target, err := toAPIsVideoGenerationsURL(account, s, requestID)
	if err != nil {
		return toAPIsGenerationResult{reason: "invalid_base_url"}
	}
	upstreamCtx, release := detachUpstreamContext(ctx)
	defer release()
	queryCtx, cancel := context.WithTimeout(upstreamCtx, toAPIsVideoGenerationTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(queryCtx), http.MethodGet, target, nil)
	if err != nil {
		return toAPIsGenerationResult{reason: "build_request_failed"}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	account.ApplyHeaderOverrides(req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		reason := "transport_error"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
			reason = "query_timeout"
		}
		return toAPIsGenerationResult{reason: reason}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return toAPIsGenerationResult{reason: "http_" + http.StatusText(resp.StatusCode), headers: resp.Header}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, toAPIsVideoGenerationMaxBody+1))
	if err != nil || len(raw) > toAPIsVideoGenerationMaxBody {
		return toAPIsGenerationResult{reason: "unreadable_body"}
	}
	return classifyToAPIsVideoGeneration(raw, requestID, resp.Header)
}

// classifyToAPIsVideoGeneration 把 generations 路由的 200 正文归成四种结论。
func classifyToAPIsVideoGeneration(raw []byte, requestID string, headers http.Header) toAPIsGenerationResult {
	if !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return toAPIsGenerationResult{reason: "not_json"}
	}
	if id := strings.TrimSpace(gjson.GetBytes(raw, "id").String()); id != "" && id != strings.TrimSpace(requestID) {
		return toAPIsGenerationResult{reason: "task_id_mismatch"}
	}
	status := strings.ToLower(strings.TrimSpace(gjson.GetBytes(raw, "status").String()))
	if status == "" {
		return toAPIsGenerationResult{reason: "no_status"}
	}
	body := sanitizeToAPIsVideoGeneration(raw)
	result := toAPIsGenerationResult{body: body, headers: headers}
	switch {
	case MediaTaskFailedFromBody(raw):
		result.state = toAPIsGenerationFailed
	case status == "completed" || status == "succeeded" || status == "success":
		// 已完成但没有成片地址：不下结论，按处理中回答，等上游把地址补上。
		if toAPIsVideoGenerationURL(raw) == "" {
			return toAPIsGenerationResult{reason: "completed_without_url"}
		}
		result.state = toAPIsGenerationCompleted
	default:
		result.state = toAPIsGenerationRunning
	}
	return result
}

// toAPIsVideoGenerationURL 取 generations 正文里的成片地址（result.data[*].url）。
func toAPIsVideoGenerationURL(raw []byte) string {
	for _, item := range gjson.GetBytes(raw, "result.data").Array() {
		if value := strings.TrimSpace(item.Get("url").String()); strings.HasPrefix(value, "https://") {
			return value
		}
	}
	return ""
}

// sanitizeToAPIsVideoGeneration 去掉不该给客户的字段：billing 是上游的采购价与结算状态，
// error.raw_message 是上游的原始报错文本。其余字段（status、progress、result、error.code/message/reason）原样保留，
// 客户端（租户后端、桌面端、控制台试用台）读的就是这些。
func sanitizeToAPIsVideoGeneration(raw []byte) []byte {
	out := raw
	for _, path := range []string{"billing", "error.raw_message"} {
		if next, err := sjson.DeleteBytes(out, path); err == nil {
			out = next
		}
	}
	return out
}

// answerToAPIsVideoRunning 写出「处理中」：HTTP 200 + running，编号原样回到 id 与 request_id。
// 不是 503：租户后端、桌面端和控制台试用台对 5xx 都走错误分支或提前停止轮询，对 200 + 非终态才继续轮询。
func answerToAPIsVideoRunning(c *gin.Context, requestID string) {
	if c.Writer.Written() {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":         requestID,
		"request_id": requestID,
		"object":     "video",
		"status":     "running",
	})
}

// forwardToAPIsVideoStatusFromGenerations 在兼容路由回 501 时回答状态查询：改查 generations 路由，
// 按它的结论写响应，并按原来的约定交回 TaskFailed（失败退款仍由 handler 里原有的那一处触发，
// 取出即删，反复查询只会退一次）。
func (s *OpenAIGatewayService) forwardToAPIsVideoStatusFromGenerations(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	token, requestID string,
	upstream501 *http.Response,
	startTime time.Time,
) *OpenAIForwardResult {
	generation := s.queryToAPIsVideoGeneration(ctx, account, token, requestID)
	headers := generation.headers
	if headers == nil {
		headers = upstream501.Header
	}
	result := &OpenAIForwardResult{
		RequestID:       firstNonEmpty(headers.Get("x-request-id"), upstream501.Header.Get("x-request-id")),
		ResponseHeaders: headers.Clone(),
		Duration:        time.Since(startTime),
	}
	slog.Info("toapis.video_status_501_fallback",
		"account_id", account.ID, "task_id", requestID,
		"outcome", toAPIsGenerationStateName(generation.state), "reason", generation.reason)
	switch generation.state {
	case toAPIsGenerationRunning, toAPIsGenerationCompleted, toAPIsGenerationFailed:
		if !c.Writer.Written() {
			// 与兼容路由 200 时的写法一致：指向本网关 /content 的地址改写成网关自己的下载地址。
			body := rewriteGrokMediaVideoContentURLs(generation.body, requestID, grokMediaContentProxyURL(c, requestID))
			c.Data(http.StatusOK, "application/json", body)
		}
		result.TaskFailed = generation.state == toAPIsGenerationFailed
	default:
		answerToAPIsVideoRunning(c, requestID)
	}
	return result
}

// toAPIsVideoGenerationCompleted 给下载接口用：兼容路由的状态核对回 501 时，只问任务是否已完成。
// 已完成就继续取成片（兼容路由的 /content 对这类任务是好的）；其他情况按原来的处理。
func (s *OpenAIGatewayService) toAPIsVideoGenerationCompleted(ctx context.Context, account *Account, token, requestID string) bool {
	generation := s.queryToAPIsVideoGeneration(ctx, account, token, requestID)
	slog.Info("toapis.video_content_501_fallback",
		"account_id", account.ID, "task_id", requestID,
		"outcome", toAPIsGenerationStateName(generation.state), "reason", generation.reason)
	return generation.state == toAPIsGenerationCompleted
}

func toAPIsGenerationStateName(state toAPIsGenerationState) string {
	switch state {
	case toAPIsGenerationRunning:
		return "running"
	case toAPIsGenerationCompleted:
		return "completed"
	case toAPIsGenerationFailed:
		return "failed"
	default:
		return "inconclusive"
	}
}
