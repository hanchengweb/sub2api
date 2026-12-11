//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const toAPIsTestTaskID = "tsk_vid_t1"

// ToAPI 兼容路由对已出片任务的固定回答（2026-12-11 在生产实测，原文）。
const toAPIsNotImplementedBody = `{"code":"not_implemented","message":"生成失败: 任务处理失败","data":null}`

// generations 路由的已完成形态。status、result.data[0].url、expires_at、billing 是实测字段，
// 其余字段与取值是按文档形态构造的，不是生产原文。
const toAPIsCompletedBody = `{"id":"tsk_vid_t1","object":"video","model":"grok-video-1.5","status":"completed","progress":100,` +
	`"created_at":1797000000,"completed_at":1797000090,"expires_at":1799592000,` +
	`"result":{"type":"video","data":[{"url":"https://cdn.example/videos/t1.mp4"}]},` +
	`"billing":{"cost":0.4,"currency":"USD","status":"settled"}}`

// generations 路由的真失败形态。status=failed 与 error{code,message,raw_message,reason} 的结构取自两笔历史真实任务
// （2026-10-13、2026-10-27，2026-12-11 复核），任务编号与文字内容是构造的。
const toAPIsFailedBody = `{"id":"tsk_vid_t1","object":"video","model":"grok-video-1.5","status":"failed",` +
	`"error":{"code":"generation_failed","message":"video generation failed","raw_message":"upstream raw text","reason":"moderation"},` +
	`"billing":{"cost":0,"status":"refunded"}}`

const toAPIsNotFoundBody = `{"error":{"code":"task_not_found","message":"task not found"}}`

// toAPIsStub 按路径回放：兼容状态路由回 501，generations 路由和 /content 由用例提供。
type toAPIsStub struct {
	generations func(req *http.Request) (*http.Response, error)
	content     func(req *http.Request) (*http.Response, error)
	requests    []*http.Request
}

func (s *toAPIsStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	s.requests = append(s.requests, req)
	path := req.URL.Path
	switch {
	case strings.Contains(path, "/videos/generations/"):
		if s.generations == nil {
			return nil, errors.New("unexpected generations request")
		}
		return s.generations(req)
	case strings.HasSuffix(path, "/content"):
		if s.content == nil {
			return nil, errors.New("unexpected content request")
		}
		return s.content(req)
	default:
		return toAPIsJSON(http.StatusNotImplemented, toAPIsNotImplementedBody), nil
	}
}

func (s *toAPIsStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, accountConcurrency)
}

func toAPIsJSON(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func toAPIsOK(body string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) { return toAPIsJSON(http.StatusOK, body), nil }
}

func toAPIsTestAccount(baseURL string) *Account {
	return &Account{
		ID:       6,
		Platform: PlatformGrok,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "upstream-key",
			"base_url": baseURL,
		},
	}
}

type toAPIsRun struct {
	result  *OpenAIForwardResult
	err     error
	rec     *httptest.ResponseRecorder
	up      *toAPIsStub
	svc     *OpenAIGatewayService
	account *Account
}

func runToAPIsVideoStatus(t *testing.T, baseURL string, generations func(*http.Request) (*http.Response, error)) toAPIsRun {
	t.Helper()
	up := &toAPIsStub{generations: generations}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
	account := toAPIsTestAccount(baseURL)
	c, rec := grokMediaContentTestContext(http.MethodGet, "https://api.example/v1/videos/"+toAPIsTestTaskID, nil)
	result, err := svc.ForwardGrokMedia(context.Background(), c, account, GrokMediaEndpointVideoStatus, toAPIsTestTaskID, nil, "")
	return toAPIsRun{result: result, err: err, rec: rec, up: up, svc: svc, account: account}
}

func requireToAPIsRunning(t *testing.T, run toAPIsRun) {
	t.Helper()
	require.NoError(t, run.err)
	require.NotNil(t, run.result)
	require.False(t, run.result.TaskFailed, "查不到结论不能当失败退款")
	require.Equal(t, http.StatusOK, run.rec.Code)
	require.JSONEq(t, `{"id":"tsk_vid_t1","request_id":"tsk_vid_t1","object":"video","status":"running"}`, run.rec.Body.String())
}

// 兼容路由回 501、generations 回已完成：给出成片，不退款，且不泄露上游的 billing。
func TestToAPIsVideoStatus501ThenCompleted(t *testing.T) {
	run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", toAPIsOK(toAPIsCompletedBody))

	require.NoError(t, run.err)
	require.NotNil(t, run.result)
	require.False(t, run.result.TaskFailed)
	require.Equal(t, http.StatusOK, run.rec.Code)
	body := run.rec.Body.String()
	require.Equal(t, "completed", gjson.Get(body, "status").String())
	require.Equal(t, "https://cdn.example/videos/t1.mp4", gjson.Get(body, "result.data.0.url").String())
	require.Equal(t, int64(1799592000), gjson.Get(body, "expires_at").Int())
	require.False(t, gjson.Get(body, "billing").Exists(), "上游的采购价不能给客户")

	require.Len(t, run.up.requests, 2)
	require.Equal(t, "https://toapis.cn/v1/videos/"+toAPIsTestTaskID, run.up.requests[0].URL.String())
	require.Equal(t, "https://toapis.cn/v1/videos/generations/"+toAPIsTestTaskID, run.up.requests[1].URL.String())
	for _, req := range run.up.requests {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "Bearer upstream-key", req.Header.Get("Authorization"))
		require.Nil(t, req.Body)
	}
}

// 兼容路由回 501、generations 明确回失败：交给原有的失败退款路径，错误里的上游原文不外泄。
func TestToAPIsVideoStatus501ThenFailed(t *testing.T) {
	run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", toAPIsOK(toAPIsFailedBody))

	require.NoError(t, run.err)
	require.NotNil(t, run.result)
	require.True(t, run.result.TaskFailed)
	require.Equal(t, http.StatusOK, run.rec.Code)
	body := run.rec.Body.String()
	require.Equal(t, "failed", gjson.Get(body, "status").String())
	require.Equal(t, "generation_failed", gjson.Get(body, "error.code").String())
	require.Equal(t, "video generation failed", gjson.Get(body, "error.message").String())
	require.False(t, gjson.Get(body, "error.raw_message").Exists())
	require.False(t, gjson.Get(body, "billing").Exists())
}

// 兼容路由回 501、generations 没有结论：一律 200 + running，不退款、不落终态。
func TestToAPIsVideoStatus501ThenInconclusiveIsRunning(t *testing.T) {
	cases := []struct {
		name        string
		generations func(*http.Request) (*http.Response, error)
	}{
		{"仍查不到", func(*http.Request) (*http.Response, error) {
			return toAPIsJSON(http.StatusNotFound, toAPIsNotFoundBody), nil
		}},
		{"上游 500", func(*http.Request) (*http.Response, error) {
			return toAPIsJSON(http.StatusInternalServerError, `{"error":"boom"}`), nil
		}},
		{"上游 502", func(*http.Request) (*http.Response, error) { return toAPIsJSON(http.StatusBadGateway, ``), nil }},
		{"上游又回 501", func(*http.Request) (*http.Response, error) {
			return toAPIsJSON(http.StatusNotImplemented, toAPIsNotImplementedBody), nil
		}},
		{"网络错误", func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") }},
		{"超时", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }},
		{"正文不是 JSON", toAPIsOK(`<html>gateway</html>`)},
		{"正文不是对象", toAPIsOK(`["completed"]`)},
		{"编号对不上", toAPIsOK(strings.Replace(toAPIsCompletedBody, `"id":"tsk_vid_t1"`, `"id":"tsk_vid_other"`, 1))},
		{"没有 status", toAPIsOK(`{"id":"tsk_vid_t1"}`)},
		{"已完成但没有成片地址", toAPIsOK(`{"id":"tsk_vid_t1","status":"completed","result":{"data":[]}}`)},
		{"成片地址不是 https", toAPIsOK(`{"id":"tsk_vid_t1","status":"completed","result":{"data":[{"url":"http://cdn.example/t1.mp4"}]}}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", tc.generations)
			requireToAPIsRunning(t, run)
			require.Len(t, run.up.requests, 2)
		})
	}
}

// 兼容路由回 501、generations 回的是非终态：原样交给客户，继续轮询。
func TestToAPIsVideoStatus501ThenRunningPassesThrough(t *testing.T) {
	run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", toAPIsOK(`{"id":"tsk_vid_t1","status":"processing","progress":40}`))

	require.NoError(t, run.err)
	require.False(t, run.result.TaskFailed)
	require.Equal(t, http.StatusOK, run.rec.Code)
	require.Equal(t, "processing", gjson.Get(run.rec.Body.String(), "status").String())
	require.EqualValues(t, 40, gjson.Get(run.rec.Body.String(), "progress").Int())
}

// 改查 generations 的那一次请求必须有上限，晚于客户端自己的超时就等于没答。
func TestToAPIsVideoStatusGenerationsQueryHasDeadline(t *testing.T) {
	var deadline time.Time
	var ok bool
	run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", func(req *http.Request) (*http.Response, error) {
		deadline, ok = req.Context().Deadline()
		return toAPIsJSON(http.StatusOK, toAPIsCompletedBody), nil
	})

	require.NoError(t, run.err)
	require.True(t, ok)
	require.LessOrEqual(t, time.Until(deadline), toAPIsVideoGenerationTimeout)
}

// 不是 ToAPI 的上游：501 仍按原来的上游错误处理，不去查 generations。
func TestToAPIsVideoStatus501OnOtherUpstreamIsNotIntercepted(t *testing.T) {
	run := runToAPIsVideoStatus(t, "https://relay.example/v1", toAPIsOK(toAPIsCompletedBody))

	require.Error(t, run.err)
	require.Len(t, run.up.requests, 1)
	require.Equal(t, "https://relay.example/v1/videos/"+toAPIsTestTaskID, run.up.requests[0].URL.String())
	_, blocked := run.svc.openaiAccountRuntimeBlockUntil.Load(run.account.ID)
	require.True(t, blocked, "对照：原来的处理会把账号临时下线")
}

// ToAPI 账号上的 501 不能再拖累账号：不得走上游错误处理而临时下线整个账号。
func TestToAPIsVideoStatus501DoesNotBlockAccount(t *testing.T) {
	run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", toAPIsOK(toAPIsNotFoundBody))

	requireToAPIsRunning(t, run)
	_, blocked := run.svc.openaiAccountRuntimeBlockUntil.Load(run.account.ID)
	require.False(t, blocked)
}

// 兼容路由本来就回 200 时不多发请求，也不改写正文。
func TestToAPIsVideoStatusCompat200IsUntouched(t *testing.T) {
	up := &toAPIsStub{}
	up.generations = func(*http.Request) (*http.Response, error) { return nil, errors.New("must not be called") }
	statusOK := &toAPIsStatusOKStub{inner: up, body: `{"id":"tsk_vid_t1","status":"completed","billing":{"cost":1}}`}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: statusOK}
	c, rec := grokMediaContentTestContext(http.MethodGet, "https://api.example/v1/videos/"+toAPIsTestTaskID, nil)

	result, err := svc.ForwardGrokMedia(context.Background(), c, toAPIsTestAccount("https://toapis.cn/v1"), GrokMediaEndpointVideoStatus, toAPIsTestTaskID, nil, "")

	require.NoError(t, err)
	require.False(t, result.TaskFailed)
	require.Equal(t, 1, statusOK.calls)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "completed", gjson.Get(rec.Body.String(), "status").String())
}

// toAPIsStatusOKStub 让兼容状态路由回 200，用来证明 200 不触发回退。
type toAPIsStatusOKStub struct {
	inner *toAPIsStub
	body  string
	calls int
}

func (s *toAPIsStatusOKStub) Do(req *http.Request, proxyURL string, accountID int64, concurrency int) (*http.Response, error) {
	s.calls++
	if strings.Contains(req.URL.Path, "/videos/generations/") {
		return s.inner.Do(req, proxyURL, accountID, concurrency)
	}
	return toAPIsJSON(http.StatusOK, s.body), nil
}

func (s *toAPIsStatusOKStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, concurrency)
}

// 下载接口：状态核对回 501，但 generations 说已完成，就照常取成片（兼容路由的 /content 对这类任务是好的）。
func TestToAPIsVideoContent501ThenCompletedStreamsVideo(t *testing.T) {
	up := &toAPIsStub{
		generations: toAPIsOK(toAPIsCompletedBody),
		content: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusPartialContent,
				Header: http.Header{
					"Content-Type":   []string{"video/mp4"},
					"Content-Length": []string{"13"},
					"Content-Range":  []string{"bytes 0-12/100"},
				},
				Body: io.NopCloser(strings.NewReader("video-payload")),
			}, nil
		},
	}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
	c, rec := grokMediaContentTestContext(http.MethodGet, "https://api.example/v1/videos/"+toAPIsTestTaskID+"/content", map[string]string{"Range": "bytes=0-12"})

	result, err := svc.ForwardGrokMedia(context.Background(), c, toAPIsTestAccount("https://toapis.cn/v1"), GrokMediaEndpointVideoContent, toAPIsTestTaskID, nil, "")

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusPartialContent, rec.Code)
	require.Equal(t, "video-payload", rec.Body.String())
	require.Equal(t, "video/mp4", rec.Header().Get("Content-Type"))
	require.Len(t, up.requests, 3)
	require.Equal(t, "https://toapis.cn/v1/videos/"+toAPIsTestTaskID, up.requests[0].URL.String())
	require.Equal(t, "https://toapis.cn/v1/videos/generations/"+toAPIsTestTaskID, up.requests[1].URL.String())
	require.Equal(t, "https://toapis.cn/v1/videos/"+toAPIsTestTaskID+"/content", up.requests[2].URL.String())
	require.Equal(t, "Bearer upstream-key", up.requests[2].Header.Get("Authorization"))
	require.Equal(t, "bytes=0-12", up.requests[2].Header.Get("Range"))
}

// 下载接口：generations 没说已完成（失败、查不到、超时）就不取成片，仍按原来的上游错误处理。
func TestToAPIsVideoContent501WithoutCompletionDoesNotFetchVideo(t *testing.T) {
	cases := []struct {
		name        string
		generations func(*http.Request) (*http.Response, error)
	}{
		{"失败", toAPIsOK(toAPIsFailedBody)},
		{"查不到", func(*http.Request) (*http.Response, error) {
			return toAPIsJSON(http.StatusNotFound, toAPIsNotFoundBody), nil
		}},
		{"超时", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }},
		{"还在跑", toAPIsOK(`{"id":"tsk_vid_t1","status":"processing"}`)},
		{"无成片", toAPIsOK(`{"id":"tsk_vid_t1","status":"completed"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &toAPIsStub{generations: tc.generations}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
			c, _ := grokMediaContentTestContext(http.MethodGet, "https://api.example/v1/videos/"+toAPIsTestTaskID+"/content", nil)

			_, err := svc.ForwardGrokMedia(context.Background(), c, toAPIsTestAccount("https://toapis.cn/v1"), GrokMediaEndpointVideoContent, toAPIsTestTaskID, nil, "")

			require.Error(t, err)
			require.Len(t, up.requests, 2, "不应发出 /content 请求")
		})
	}
}

// 失败终态被反复轮询时只退一次，已完成或处理中的任务一次都不退。
// 退款判定与 handler 一致：result.TaskFailed 为真才调 RefundOpenAIImageTaskCharge，取出即删保证只退一次。
func TestToAPIsVideoStatusRepeatedQueriesSettleAtMostOnce(t *testing.T) {
	const userID, apiKeyID = int64(7), int64(16)
	chargeKey := OpenAIImageTaskChargeHash(toAPIsTestTaskID, userID, apiKeyID)
	require.NotEmpty(t, chargeKey)

	poll := func(t *testing.T, body string, billing *toAPIsTakeOnceRepo, users *toAPIsRefundUserRepo, times int) (failedSeen int) {
		t.Helper()
		for i := 0; i < times; i++ {
			run := runToAPIsVideoStatus(t, "https://toapis.cn/v1", toAPIsOK(body))
			require.NoError(t, run.err)
			if run.result.TaskFailed {
				failedSeen++
				run.svc.usageBillingRepo = billing
				run.svc.userRepo = users
				// 与 handler 里失败退款的调用保持一致。
				run.svc.RefundOpenAIImageTaskCharge(context.Background(), nil, toAPIsTestTaskID, userID, apiKeyID)
			}
		}
		return failedSeen
	}

	t.Run("失败：反复查询只退一次", func(t *testing.T) {
		billing := &toAPIsTakeOnceRepo{remaining: map[string]float64{chargeKey: 370}}
		users := &toAPIsRefundUserRepo{}
		require.Equal(t, 3, poll(t, toAPIsFailedBody, billing, users, 3))
		require.Equal(t, []float64{370}, users.refunds)
		require.Equal(t, 3, billing.takes, "每次都只是尝试取出，只有第一次取得到")
	})
	t.Run("已完成：不退款，也不碰扣费记录", func(t *testing.T) {
		billing := &toAPIsTakeOnceRepo{remaining: map[string]float64{chargeKey: 370}}
		users := &toAPIsRefundUserRepo{}
		require.Equal(t, 0, poll(t, toAPIsCompletedBody, billing, users, 3))
		require.Empty(t, users.refunds)
		require.Equal(t, 0, billing.takes)
		require.Contains(t, billing.remaining, chargeKey)
	})
	t.Run("处理中：不退款", func(t *testing.T) {
		billing := &toAPIsTakeOnceRepo{remaining: map[string]float64{chargeKey: 370}}
		users := &toAPIsRefundUserRepo{}
		require.Equal(t, 0, poll(t, toAPIsNotFoundBody, billing, users, 3))
		require.Empty(t, users.refunds)
		require.Equal(t, 0, billing.takes)
	})
}

type toAPIsTakeOnceRepo struct {
	UsageBillingRepository
	remaining map[string]float64
	takes     int
}

func (r *toAPIsTakeOnceRepo) TakeMediaTaskCharge(_ context.Context, key string) (*MediaTaskChargeTaken, error) {
	r.takes++
	credits, ok := r.remaining[key]
	if !ok {
		return nil, nil
	}
	delete(r.remaining, key)
	return &MediaTaskChargeTaken{Credits: credits}, nil
}

type toAPIsRefundUserRepo struct {
	UserRepository
	refunds []float64
}

func (r *toAPIsRefundUserRepo) RefundBalance(_ context.Context, _ int64, amount float64) error {
	r.refunds = append(r.refunds, amount)
	return nil
}

func TestIsToAPIsVideoAccount(t *testing.T) {
	cases := []struct {
		name    string
		account *Account
		want    bool
	}{
		{"toapis.cn", toAPIsTestAccount("https://toapis.cn/v1"), true},
		{"子域名", toAPIsTestAccount("https://api.toapis.cn/v1"), true},
		{"toapis.com", toAPIsTestAccount("https://toapis.com/v1"), true},
		{"大小写", toAPIsTestAccount("https://ToAPIs.CN/v1"), true},
		{"别的中转", toAPIsTestAccount("https://relay.example/v1"), false},
		{"后缀相似的域名", toAPIsTestAccount("https://nottoapis.cn/v1"), false},
		{"把 toapis.cn 放在前面的域名", toAPIsTestAccount("https://toapis.cn.evil.example/v1"), false},
		{"路径里带 toapis.cn", toAPIsTestAccount("https://relay.example/toapis.cn/v1"), false},
		{"不是 https", toAPIsTestAccount("http://toapis.cn/v1"), false},
		{"空地址（默认官方）", toAPIsTestAccount(""), false},
		{"空账号", nil, false},
		{"OAuth 账号", &Account{Platform: PlatformGrok, Type: AccountTypeOAuth, Credentials: map[string]any{"base_url": "https://toapis.cn/v1"}}, false},
		{"非 Grok 平台", &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://toapis.cn/v1"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isToAPIsVideoAccount(tc.account))
		})
	}
}

func TestClassifyToAPIsVideoGeneration(t *testing.T) {
	cases := []struct {
		name string
		body string
		want toAPIsGenerationState
	}{
		{"已完成", toAPIsCompletedBody, toAPIsGenerationCompleted},
		{"succeeded 也算已完成", `{"id":"tsk_vid_t1","status":"succeeded","result":{"data":[{"url":"https://cdn.example/a.mp4"}]}}`, toAPIsGenerationCompleted},
		{"失败", toAPIsFailedBody, toAPIsGenerationFailed},
		{"取消", `{"id":"tsk_vid_t1","status":"cancelled"}`, toAPIsGenerationFailed},
		{"排队", `{"id":"tsk_vid_t1","status":"queued"}`, toAPIsGenerationRunning},
		{"处理中", `{"id":"tsk_vid_t1","status":"processing"}`, toAPIsGenerationRunning},
		{"没有 id 也接受", `{"status":"processing"}`, toAPIsGenerationRunning},
		{"已完成无地址", `{"id":"tsk_vid_t1","status":"completed"}`, toAPIsGenerationInconclusive},
		{"空正文", ``, toAPIsGenerationInconclusive},
		{"没有 status", `{"id":"tsk_vid_t1"}`, toAPIsGenerationInconclusive},
		{"编号不符", `{"id":"someone-else","status":"completed","result":{"data":[{"url":"https://cdn.example/a.mp4"}]}}`, toAPIsGenerationInconclusive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyToAPIsVideoGeneration([]byte(tc.body), toAPIsTestTaskID, nil)
			require.Equal(t, tc.want, got.state)
			if tc.want == toAPIsGenerationInconclusive {
				require.Empty(t, got.body)
				require.NotEmpty(t, got.reason)
			}
		})
	}
}

func TestSanitizeToAPIsVideoGenerationKeepsClientFields(t *testing.T) {
	out := sanitizeToAPIsVideoGeneration([]byte(toAPIsFailedBody))

	require.False(t, gjson.GetBytes(out, "billing").Exists())
	require.False(t, gjson.GetBytes(out, "error.raw_message").Exists())
	require.Equal(t, "failed", gjson.GetBytes(out, "status").String())
	require.Equal(t, "generation_failed", gjson.GetBytes(out, "error.code").String())
	require.Equal(t, "moderation", gjson.GetBytes(out, "error.reason").String())
	require.Equal(t, "tsk_vid_t1", gjson.GetBytes(out, "id").String())
}
