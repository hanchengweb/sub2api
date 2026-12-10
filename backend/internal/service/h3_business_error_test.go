//go:build unit

package service

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 识别矩阵：只有「2xx、数值型非零错误码、整份正文里没有任何任务号」才是明确没建单。
// 其余一律返回 nil，由调用方保持原行为（不退款、不换家）。
func TestH3ParseBusinessErrorRecognisesOnlyDefiniteNonCreation(t *testing.T) {
	compShare, metaso := compShareH3TestAccount(), metasoH3TestAccount()
	spaceFull := `{"RetCode":226639,"Message":"空间已满，请删除部分素材或成片后重试","request_uuid":"a2ad9ba8-3366-4b6a-943a-9130b74eadb2"}`

	for _, tc := range []struct {
		name         string
		account      *Account
		status       int
		body         string
		wantNil      bool
		wantCategory h3BizCategory
		wantOutcome  h3SubmissionOutcome
		wantPark     time.Duration
		wantReason   string
	}{
		// CompShare：有依据的码
		{"production 226639 space full", compShare, 200, spaceFull, false, h3BizSpaceFull, h3SubmissionFailover, 10 * time.Minute, h3ParkReasonSpaceFull},
		{"201 counts as 2xx", compShare, 201, spaceFull, false, h3BizSpaceFull, h3SubmissionFailover, 10 * time.Minute, h3ParkReasonSpaceFull},
		{"226601 arrears", compShare, 200, `{"RetCode":226601,"Message":"x"}`, false, h3BizAccount, h3SubmissionFailover, 30 * time.Minute, h3ParkReasonAccount},
		{"226602 expired", compShare, 200, `{"RetCode":226602,"Message":"x"}`, false, h3BizAccount, h3SubmissionFailover, 30 * time.Minute, h3ParkReasonAccount},
		{"226606 not verified", compShare, 200, `{"RetCode":226606,"Message":"x"}`, false, h3BizAccount, h3SubmissionFailover, 30 * time.Minute, h3ParkReasonAccount},
		{"226604 capacity", compShare, 200, `{"RetCode":226604,"Message":"x"}`, false, h3BizRateLimit, h3SubmissionFailover, 0, ""},
		// CompShare：表里没有的码按保守规则
		{"unknown code", compShare, 200, `{"RetCode":299999,"Message":"x"}`, false, h3BizUnclassified, h3SubmissionReject, 0, ""},
		{"negative code", compShare, 200, `{"RetCode":-1,"Message":"x"}`, false, h3BizUnclassified, h3SubmissionReject, 0, ""},
		{"empty task_id does not count as a task", compShare, 200, `{"RetCode":226639,"task_id":""}`, false, h3BizSpaceFull, h3SubmissionFailover, 10 * time.Minute, h3ParkReasonSpaceFull},
		{"empty task_ids does not count as a task", compShare, 200, `{"RetCode":226639,"task_ids":[]}`, false, h3BizSpaceFull, h3SubmissionFailover, 10 * time.Minute, h3ParkReasonSpaceFull},
		{"null task does not count as a task", compShare, 200, `{"RetCode":226639,"task":null}`, false, h3BizSpaceFull, h3SubmissionFailover, 10 * time.Minute, h3ParkReasonSpaceFull},
		// CompShare：不满足条件，保持不明
		{"zero code", compShare, 200, `{"RetCode":0,"Message":"ok"}`, true, "", 0, 0, ""},
		{"no code", compShare, 200, `{"Message":"ok"}`, true, "", 0, 0, ""},
		{"string code", compShare, 200, `{"RetCode":"226639"}`, true, "", 0, 0, ""},
		{"fractional code", compShare, 200, `{"RetCode":226639.5}`, true, "", 0, 0, ""},
		{"huge code", compShare, 200, `{"RetCode":1e300}`, true, "", 0, 0, ""},
		{"null code", compShare, 200, `{"RetCode":null}`, true, "", 0, 0, ""},
		{"broken json", compShare, 200, `{"RetCode":226639,`, true, "", 0, 0, ""},
		{"array body", compShare, 200, `[{"RetCode":226639}]`, true, "", 0, 0, ""},
		{"scalar body", compShare, 200, `226639`, true, "", 0, 0, ""},
		{"empty body", compShare, 200, ``, true, "", 0, 0, ""},
		{"non-2xx is classified by its HTTP status instead", compShare, 429, spaceFull, true, "", 0, 0, ""},
		{"3xx", compShare, 302, spaceFull, true, "", 0, 0, ""},
		{"task_id present", compShare, 200, `{"RetCode":226639,"task_id":"task-x"}`, true, "", 0, 0, ""},
		{"task.id present", compShare, 200, `{"RetCode":226639,"task":{"id":"task-x"}}`, true, "", 0, 0, ""},
		{"id present", compShare, 200, `{"RetCode":226639,"id":"task-x"}`, true, "", 0, 0, ""},
		{"TaskID present", compShare, 200, `{"RetCode":226639,"TaskID":"task-x"}`, true, "", 0, 0, ""},
		{"task_ids present", compShare, 200, `{"RetCode":226639,"task_ids":["task-x"]}`, true, "", 0, 0, ""},
		{"nested task", compShare, 200, `{"RetCode":226639,"data":{"task":{"id":"task-x"}}}`, true, "", 0, 0, ""},
		{"numeric task id", compShare, 200, `{"RetCode":226639,"task_id":12345}`, true, "", 0, 0, ""},
		{"nil account", nil, 200, spaceFull, true, "", 0, 0, ""},
		// 秘塔：2xx 的错误封装折算成与 HTTP 状态相同的分类
		{"metaso 402 envelope", metaso, 200, `{"type":"error","error":{"type":"insufficient_balance_error","http_code":"402"}}`, false, h3BizBalance, h3SubmissionFailover, 0, ""},
		{"metaso 429 envelope", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"429"}}`, false, h3BizRateLimit, h3SubmissionFailover, 0, ""},
		{"metaso 422 envelope", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"422"}}`, false, h3BizContent, h3SubmissionReject, 0, ""},
		{"metaso 401 envelope", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"401"}}`, false, h3BizAccount, h3SubmissionFailover, 0, ""},
		{"metaso 403 envelope", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"403"}}`, false, h3BizAccount, h3SubmissionFailover, 0, ""},
		{"metaso 400 follows the same rule as HTTP 400", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"400"}}`, false, h3BizParams, h3SubmissionFailover, 0, ""},
		{"metaso 500 envelope stays unknown", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"500"}}`, true, "", 0, 0, ""},
		{"metaso 404 envelope stays unknown", metaso, 200, `{"type":"error","error":{"type":"x","http_code":"404"}}`, true, "", 0, 0, ""},
		{"metaso envelope without http_code stays unknown", metaso, 200, `{"type":"error","error":{"type":"x"}}`, true, "", 0, 0, ""},
		{"metaso envelope with a task id stays unknown", metaso, 200, `{"type":"error","error":{"http_code":"402"},"task_id":"task-x"}`, true, "", 0, 0, ""},
		{"metaso base_resp 1008", metaso, 200, `{"base_resp":{"status_code":1008,"status_msg":"x"}}`, false, h3BizBalance, h3SubmissionFailover, 0, ""},
		{"metaso base_resp 1002", metaso, 200, `{"base_resp":{"status_code":1002,"status_msg":"x"}}`, false, h3BizRateLimit, h3SubmissionFailover, 0, ""},
		{"metaso base_resp 1004", metaso, 200, `{"base_resp":{"status_code":1004,"status_msg":"x"}}`, false, h3BizAccount, h3SubmissionFailover, 0, ""},
		{"metaso base_resp 1026", metaso, 200, `{"base_resp":{"status_code":1026,"status_msg":"x"}}`, false, h3BizContent, h3SubmissionReject, 0, ""},
		{"metaso base_resp 2013", metaso, 200, `{"base_resp":{"status_code":2013,"status_msg":"x"}}`, false, h3BizParams, h3SubmissionFailover, 0, ""},
		{"metaso base_resp unknown code stays unknown", metaso, 200, `{"base_resp":{"status_code":9999,"status_msg":"x"}}`, true, "", 0, 0, ""},
		{"metaso base_resp zero is success", metaso, 200, `{"base_resp":{"status_code":0,"status_msg":"success"}}`, true, "", 0, 0, ""},
		{"metaso base_resp with a task id", metaso, 200, `{"base_resp":{"status_code":1008},"task_id":"task-x"}`, true, "", 0, 0, ""},
		{"metaso plain success", metaso, 200, `{"task_id":"task-x"}`, true, "", 0, 0, ""},
		{"metaso RetCode is not its protocol", metaso, 200, spaceFull, true, "", 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			biz := h3ParseBusinessError(tc.account, tc.status, []byte(tc.body))
			if tc.wantNil {
				require.Nil(t, biz)
				return
			}
			require.NotNil(t, biz)
			require.Equal(t, tc.wantCategory, biz.Category)
			require.Equal(t, tc.wantOutcome, biz.Outcome)
			require.Equal(t, tc.wantPark, biz.ParkFor)
			require.Equal(t, tc.wantReason, biz.ParkReason)
			require.NotEmpty(t, biz.UserCode)
			require.NotEmpty(t, biz.UserMessage)
		})
	}
}

// 策略表的不变量：用户提示不含供应商名；会下线账号的类别都允许旧任务继续读取；
// 内容与参数类不换家；不在表里的码只退款，不换家、不下线。
func TestH3BizPoliciesAreCompleteAndConservative(t *testing.T) {
	categories := []h3BizCategory{h3BizSpaceFull, h3BizBalance, h3BizRateLimit, h3BizAccount, h3BizContent, h3BizParams, h3BizUnclassified}
	for _, category := range categories {
		p, ok := h3BizPolicies[category]
		require.True(t, ok, "category %s has no policy", category)
		require.NotEmpty(t, p.Code)
		require.NotEmpty(t, p.Message)
		require.GreaterOrEqual(t, p.Status, 400)
		lower := strings.ToLower(p.Message + p.Code)
		require.NotContains(t, lower, "compshare")
		require.NotContains(t, lower, "metaso")
		require.NotContains(t, lower, "retcode")
		if p.ParkFor > 0 {
			require.NotEmpty(t, p.ParkReason)
			require.True(t, h3ParkReasonAllowsReads(p.ParkReason), "%s: a parked H3 account must keep serving existing tasks", category)
			require.True(t, p.Failover, "%s: an account that cannot take orders must hand the order to another vendor", category)
		}
	}
	require.Len(t, h3BizPolicies, len(categories))
	for _, category := range []h3BizCategory{h3BizContent, h3BizParams} {
		require.False(t, h3BizPolicies[category].Failover, "%s must not be retried on another vendor", category)
		require.Zero(t, h3BizPolicies[category].ParkFor)
	}
	require.True(t, h3BizPolicies[h3BizRateLimit].Failover)
	require.Zero(t, h3BizPolicies[h3BizRateLimit].ParkFor, "rate limits do not park the account")
	unclassified := h3BizPolicies[h3BizUnclassified]
	require.False(t, unclassified.Failover)
	require.Zero(t, unclassified.ParkFor)
	for code, category := range compShareH3RetCodes {
		_, ok := h3BizPolicies[category]
		require.True(t, ok, "RetCode %d maps to an unknown category", code)
		require.NotEqual(t, h3BizUnclassified, category)
	}
	// 与现有 Metaso 402 暂停共用同一个原因，因此读取豁免对两家一致。
	require.Equal(t, "grok payment required", h3ParkReasonPayment)
	require.False(t, h3ParkReasonAllowsReads("grok credentials unauthorized"))
	require.False(t, h3ParkReasonAllowsReads("grok access or entitlement denied"))
	require.False(t, h3ParkReasonAllowsReads(""))
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func evidenceContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/videos/generations", nil)
	return c, recorder
}

func evidenceSnapshot(t *testing.T) *CompShareH3Snapshot {
	t.Helper()
	snap := compShareH3TestSnapshot()
	body, err := NormalizeCompShareH3Request([]byte(`{"model":"MiniMax-H3","prompt":"waves at dawn over the harbour","resolution":"768p","duration":4,"ratio":"16:9","image":"https://files.example.invalid/ref.jpg?signature=refsig"}`))
	require.NoError(t, err)
	snap.Request = body
	return snap
}

// 证据只含：状态码、对方错误码、对方请求编号与脱敏后截断到 1 KB 的原文。
func TestRecordH3UpstreamEvidenceKeepsCodesAndRedactsEverythingSensitive(t *testing.T) {
	logs := captureSlog(t)
	c, _ := evidenceContext()
	account := compShareH3TestAccount()
	account.Credentials["api_key"] = "live-key-0123456789"
	hostile := `{"RetCode":226639,"Message":"空间已满。prompt: waves at dawn over the harbour; key live-key-0123456789; Authorization: Bearer sk-live-abcdef123456; sk-proj-abcdefghij; https://cdn.example.com/v.mp4?signature=abc123&expires=99 ref https://files.example.invalid/ref.jpg?signature=refsig","request_uuid":"req-0001","prompt":"waves at dawn over the harbour","content":[{"type":"text","text":"waves at dawn over the harbour"}],"api_key":"live-key-0123456789","authorization":"Bearer zzz","download_url":"https://cdn.example.com/v.mp4?signature=abc123","data":{"image":"data:image/png;base64,AAAA","blob":"` + strings.Repeat("QUJD", 40) + `"}}`

	body := (&OpenAIGatewayService{}).recordH3UpstreamEvidence(c, account, evidenceSnapshot(t), GrokMediaEndpointVideosGenerations, 200, http.Header{"X-Request-Id": []string{"hdr-1"}}, []byte(hostile), "business_error_space_full")

	all := logs.String() + "\n" + body
	rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok, "an ops upstream error event must be written")
	events := rawEvents.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	ev := events[0]
	all += "\n" + ev.Message + "\n" + ev.Detail + "\n" + ev.UpstreamResponseBody + "\n" + ev.UpstreamURL
	if v, ok := c.Get(OpsUpstreamErrorDetailKey); ok {
		all += "\n" + v.(string)
	}
	for _, secret := range []string{
		"waves at dawn", "live-key-0123456789", "sk-live-abcdef123456", "sk-proj-abcdefghij", "Bearer zzz", "Bearer sk-live",
		"signature=abc123", "signature=refsig", "expires=99", "files.example.invalid/ref.jpg", "cdn.example.com/v.mp4", "AAAA", "QUJDQUJD",
	} {
		require.NotContains(t, all, secret, "evidence must not carry %q", secret)
	}
	require.Contains(t, all, "RetCode=226639")
	require.Contains(t, all, "req-0001", "the vendor's own request id wins over the header")
	require.Equal(t, 200, ev.UpstreamStatusCode)
	require.Equal(t, "req-0001", ev.UpstreamRequestID)
	require.Equal(t, "business_error_space_full", ev.Reason)
	require.Equal(t, PlatformGrok, ev.Platform)
	require.Equal(t, account.ID, ev.AccountID)
	require.Contains(t, ev.UpstreamURL, "/minimax/v2/video_generation")
	require.NotContains(t, ev.UpstreamURL, "?")
	require.NotContains(t, strings.ToLower(all), "authorization: bearer")
}

func TestRecordH3UpstreamEvidenceCapsBodyAtOneKilobyteOnRuneBoundaries(t *testing.T) {
	_ = captureSlog(t)
	for name, raw := range map[string]string{
		"json":      `{"RetCode":226639,"Message":"` + strings.Repeat("空间已满", 800) + `","request_uuid":"r-1"}`,
		"many keys": `{"a":"` + strings.Repeat("x", 600) + `","b":"` + strings.Repeat("y", 600) + `","c":"` + strings.Repeat("z", 600) + `"}`,
		"plain":     strings.Repeat("错误-", 2000),
		"html":      "<html><body>" + strings.Repeat("<p>bad gateway</p>", 500) + "</body></html>",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := evidenceContext()
			body := (&OpenAIGatewayService{}).recordH3UpstreamEvidence(c, compShareH3TestAccount(), compShareH3TestSnapshot(), GrokMediaEndpointVideoStatus, 502, nil, []byte(raw), "http_error_unknown_outcome")
			require.LessOrEqual(t, len(body), 1024+len("…"))
			require.True(t, utf8.ValidString(body), "truncation must not split a character")
			rawEvents, _ := c.Get(OpsUpstreamErrorsKey)
			ev := rawEvents.([]*OpsUpstreamErrorEvent)[0]
			require.LessOrEqual(t, len(ev.UpstreamResponseBody), 1024+len("…"))
			require.LessOrEqual(t, len(ev.Detail), 1024+len("…"))
			require.Equal(t, 502, ev.UpstreamStatusCode)
			require.Contains(t, ev.UpstreamURL, "/minimax/v2/query/video_generation", "queries are labelled with the query endpoint")
		})
	}
}

// 没有上下文也不能崩：传输错误时没有响应头、可能没有回执。
func TestRecordH3UpstreamEvidenceToleratesMissingContext(t *testing.T) {
	_ = captureSlog(t)
	s := &OpenAIGatewayService{}
	require.NotPanics(t, func() {
		s.recordH3UpstreamEvidence(nil, nil, nil, GrokMediaEndpointVideosGenerations, 0, nil, nil, "transport_error")
		c, _ := evidenceContext()
		s.recordH3UpstreamEvidence(c, metasoH3TestAccount(), nil, GrokMediaEndpointVideosGenerations, 0, nil, []byte("dial tcp: lookup metaso.cn: no such host"), "connection_failed_before_send")
	})
}

func TestH3VendorCodeAndRequestIDExtraction(t *testing.T) {
	require.Equal(t, "RetCode=226639", h3VendorCode([]byte(`{"RetCode":226639}`)))
	require.Equal(t, "base_resp.status_code=1008", h3VendorCode([]byte(`{"base_resp":{"status_code":1008}}`)))
	require.Empty(t, h3VendorCode([]byte(`{"base_resp":{"status_code":0}}`)))
	require.Equal(t, "error.type=insufficient_balance_error,error.http_code=402", h3VendorCode([]byte(`{"type":"error","error":{"type":"insufficient_balance_error","http_code":"402"}}`)))
	require.Equal(t, "task.error.code=1026", h3VendorCode([]byte(`{"task":{"error":{"code":"1026"}}}`)))
	require.Empty(t, h3VendorCode([]byte(`not json`)))
	// 对方编号里夹带的内容被压成安全字符并截断。
	require.Equal(t, "a?b?c", h3Token("a b\nc"))
	require.Len(t, h3Token(strings.Repeat("a", 500)), 64)
	require.Equal(t, "from-body", h3VendorRequestID(http.Header{"X-Request-Id": []string{"from-header"}}, []byte(`{"request_uuid":"from-body"}`)))
	require.Equal(t, "from-header", h3VendorRequestID(http.Header{"X-Request-Id": []string{"from-header"}}, []byte(`{}`)))
	require.Empty(t, h3VendorRequestID(nil, []byte(`{}`)))
}
