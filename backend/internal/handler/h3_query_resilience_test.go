//go:build unit

package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 已绑任务号的 H3 状态查询与下载：上游挂起、断线、5xx、2xx 里的业务错误码，都不是任务失败。
// 网关约 8 秒内结束上游调用，回 200 + 处理中（编号与请求一致）；不写结算、不改预留；
// 超过 30 分钟仍查不到才回明确的待核结论，仍然不退款；上游恢复后照常出片并只结算一次。
// 没有任务号的行不在这里：它们保持原来的拦重提分支。

const (
	h3CompShareTask = "task-cp-compshare-cn"
	h3MetasoTask    = "task-metaso-cn"
	// 出片后的真实回执：4 秒的单里只用了 2 秒，应整笔结算后退回一半。
	h3SucceededCompShare = `{"task":{"id":"task-cp-compshare-cn","status":"succeeded","resolution":"768P","usage":{"output_seconds":2},"content":{"url":"https://cdn-files.compshare.cn/v.mp4"}}}`
	h3RetCode150         = `{"RetCode":150,"Message":"Service temporarily unavailable","request_uuid":"q-150"}`
)

func h3JSONResponse(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// h3Hang 模拟上游查询一直挂着：直到网关取消请求才返回；假想的上游 100 秒后才会应答。
func h3Hang(req *http.Request) (*http.Response, error) {
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(100 * time.Second):
		return h3JSONResponse(200, `{"task":{"id":"`+h3CompShareTask+`","status":"processing"}}`)
	}
}

// h3Submitted 提交一个任务并返回它的回执；CompShare 优先，任务号 task-cp-compshare-cn。
func h3Submitted(t *testing.T, f *h3Fixture, key string) (taskID string, requestID string) {
	t.Helper()
	require.Equal(t, http.StatusOK, f.post(key, h3TextBody).Code)
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Equal(t, h3CompShareTask, f.receipts.tasks[receipts[0].RequestID])
	return h3CompShareTask, receipts[0].RequestID
}

// 夹具里的任务号带主机名（task-cp-compshare-cn），线上的任务号不会；查泄露前先把任务号遮掉。
func requireNoVendorLeakExceptTask(t *testing.T, body string) {
	t.Helper()
	requireNoVendorLeak(t, strings.NewReplacer(h3CompShareTask, "TASK", h3MetasoTask, "TASK").Replace(body))
}

func requireH3Running(t *testing.T, body, wantID string) {
	t.Helper()
	require.Equal(t, "running", gjson.Get(body, "status").String(), body)
	require.Equal(t, wantID, gjson.Get(body, "id").String(), body)
	require.Equal(t, wantID, gjson.Get(body, "request_id").String(), body)
	require.Equal(t, h3CompShareTask, gjson.Get(body, "task_id").String(), body)
	require.False(t, gjson.Get(body, "error").Exists(), "a transient query must not carry an error: "+body)
	requireNoVendorLeakExceptTask(t, body)
}

func (f *h3Fixture) requireUntouched(t *testing.T, requestID string) {
	t.Helper()
	require.Empty(t, f.receipts.status[requestID], "a transient query must not settle the task")
	require.Empty(t, f.receipts.refunds[requestID], "a transient query must never refund")
	require.Len(t, f.receipts.receipts(), 1, "no new reservation is ever made by a query")
}

// 挂起 100 秒：网关在约 8 秒内主动结束上游查询，回 200 + 处理中；不结算；上游恢复后的下一次查询照常出片。
func TestH3QueryHangIsCutAtEightSecondsAndAnsweredAsRunning(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	taskID, requestID := h3Submitted(t, f, "job-hang")
	f.upstream.doStatus = h3Hang

	started := time.Now()
	recorder := f.get(taskID)
	elapsed := time.Since(started)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.GreaterOrEqual(t, elapsed, 7*time.Second, "the query must have actually waited for the upstream")
	require.Less(t, elapsed, 12*time.Second, "the gateway must give up well before the client's 15s timeout")
	requireH3Running(t, recorder.Body.String(), taskID)
	f.requireUntouched(t, requestID)
	ev := f.opsEventWithReason(t, "query_timeout")
	require.Equal(t, h3CompShareAccountID, ev.AccountID)

	// 用原请求号（csh3-…）查同一个任务：编号同样原样回到 id 与 request_id，任务号单独给出。
	started = time.Now()
	byRequest := f.get(requestID)
	require.Less(t, time.Since(started), 12*time.Second)
	require.Equal(t, http.StatusOK, byRequest.Code, byRequest.Body.String())
	require.Equal(t, requestID, gjson.Get(byRequest.Body.String(), "id").String())
	require.Equal(t, requestID, gjson.Get(byRequest.Body.String(), "request_id").String())
	require.Equal(t, taskID, gjson.Get(byRequest.Body.String(), "task_id").String())
	f.requireUntouched(t, requestID)

	// 上游恢复：下一次查询照常给片，只结算一次。
	f.upstream.doStatus = nil
	f.upstream.status = func(string, string) (int, string) { return 200, h3SucceededCompShare }
	done := f.get(taskID)
	require.Equal(t, http.StatusOK, done.Code, done.Body.String())
	require.Equal(t, "succeeded", gjson.Get(done.Body.String(), "status").String())
	require.Equal(t, "succeeded", f.receipts.status[requestID])
	refund := f.receipts.refunds[requestID]
	require.Greater(t, refund, 0.0, "the unused half of the reservation is returned exactly once")
	again := f.get(taskID)
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	require.Equal(t, refund, f.receipts.refunds[requestID], "polling a finished task again must not settle twice")
}

// 连续的 502 / 5xx / 断线 / 读不懂的正文 / 2xx 业务错误码 / 编号对不上：全部回处理中，不结算、不退款。
func TestH3QueryTransientFailuresAreAnsweredAsRunningAndNeverSettle(t *testing.T) {
	for _, tc := range []struct {
		name string
		hook func(req *http.Request) (*http.Response, error)
	}{
		{"http 502", func(*http.Request) (*http.Response, error) { return h3JSONResponse(502, `{}`) }},
		{"http 500 with vendor text", func(*http.Request) (*http.Response, error) {
			return h3JSONResponse(500, `{"message":"Internal Server Error compshare"}`)
		}},
		{"http 503 retry later", func(*http.Request) (*http.Response, error) { return h3JSONResponse(503, `busy`) }},
		{"http 429", func(*http.Request) (*http.Response, error) { return h3JSONResponse(429, `{}`) }},
		{"http 404 task not visible yet", func(*http.Request) (*http.Response, error) { return h3JSONResponse(404, `{}`) }},
		{"connection reset", func(*http.Request) (*http.Response, error) { return nil, errors.New("read: connection reset by peer") }},
		{"2xx retcode 150", func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, h3RetCode150) }},
		{"2xx space full on a query", func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, h3SpaceFullBody) }},
		{"2xx not json", func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, `<html>gateway</html>`) }},
		{"2xx other task id", func(*http.Request) (*http.Response, error) {
			return h3JSONResponse(200, `{"task":{"id":"task-someone-else","status":"succeeded","usage":{"output_seconds":2}}}`)
		}},
		{"2xx succeeded without usage", func(*http.Request) (*http.Response, error) {
			return h3JSONResponse(200, `{"task":{"id":"`+h3CompShareTask+`","status":"succeeded","resolution":"768P","content":{"url":"https://cdn-files.compshare.cn/v.mp4"}}}`)
		}},
		{"2xx succeeded with unsupported content host", func(*http.Request) (*http.Response, error) {
			return h3JSONResponse(200, `{"task":{"id":"`+h3CompShareTask+`","status":"succeeded","resolution":"768P","usage":{"output_seconds":2},"content":{"url":"https://evil.example.invalid/v.mp4"}}}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 2, 1)
			defer f.cleanup()
			taskID, requestID := h3Submitted(t, f, "job-transient")
			f.upstream.doStatus = tc.hook
			f.receipts.createdAt[requestID] = time.Now().Add(-3 * time.Minute)

			// 连续多次（三分钟里每 5 秒一次约 36 次），每一次都是处理中。
			for i := 0; i < 36; i++ {
				recorder := f.get(taskID)
				require.Equal(t, http.StatusOK, recorder.Code, "query %d: %s", i, recorder.Body.String())
				requireH3Running(t, recorder.Body.String(), taskID)
				f.requireUntouched(t, requestID)
			}
			require.NotEmpty(t, f.evidence.opsEvents(), "the failed queries leave evidence")
			require.Equal(t, []string{h3CompSharePost}, f.upstream.hostPaths()[:1], "the only POST was the original submission")
			require.Equal(t, 1, countPosts(f.upstream.hostPaths(), h3CompSharePost), "queries never create orders")

			// 恢复：照常出片。
			f.upstream.doStatus = nil
			f.upstream.status = func(string, string) (int, string) { return 200, h3SucceededCompShare }
			done := f.get(taskID)
			require.Equal(t, http.StatusOK, done.Code, done.Body.String())
			require.Equal(t, "succeeded", gjson.Get(done.Body.String(), "status").String())
			require.Equal(t, "succeeded", f.receipts.status[requestID])
		})
	}
}

// RetCode=150 持续约 3 分钟后恢复（线上 22:08 到 22:11 的形态：先挂起再 RetCode=150）。
func TestH3QueryRetCode150ForThreeMinutesThenRecovers(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	taskID, requestID := h3Submitted(t, f, "job-150")
	f.receipts.createdAt[requestID] = time.Now().Add(-3 * time.Minute)
	var mu sync.Mutex
	polls := 0
	f.upstream.doStatus = func(*http.Request) (*http.Response, error) {
		mu.Lock()
		polls++
		mu.Unlock()
		return h3JSONResponse(200, h3RetCode150)
	}
	for i := 0; i < 36; i++ {
		recorder := f.get(taskID)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		requireH3Running(t, recorder.Body.String(), taskID)
	}
	require.Equal(t, 36, polls)
	f.requireUntouched(t, requestID)
	f.opsEventWithReason(t, "business_error_outcome_unknown")

	f.upstream.doStatus = nil
	f.upstream.status = func(string, string) (int, string) { return 200, h3SucceededCompShare }
	done := f.get(taskID)
	require.Equal(t, http.StatusOK, done.Code, done.Body.String())
	require.Equal(t, "succeeded", f.receipts.status[requestID])
}

// 超过 30 分钟仍查不到：回明确的待核结论，告诉用户任务编号已保留、不要重复提交；
// 积分不自动退；运维日志里有可检索的 h3.pending_review；上游恢复后照常出片并结算。
func TestH3QueryPendingReviewAfterThirtyMinutesNeverRefunds(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	taskID, requestID := h3Submitted(t, f, "job-30")
	f.upstream.doStatus = func(*http.Request) (*http.Response, error) { return h3JSONResponse(502, `{}`) }

	// 29 分钟：还是处理中。
	f.receipts.createdAt[requestID] = time.Now().Add(-29 * time.Minute)
	early := f.get(taskID)
	require.Equal(t, http.StatusOK, early.Code, early.Body.String())
	requireH3Running(t, early.Body.String(), taskID)
	require.NotContains(t, f.evidence.allText(), "h3.pending_review")

	// 31 分钟：明确的待核结论，状态不是 failed，也不是完成。
	f.receipts.createdAt[requestID] = time.Now().Add(-31 * time.Minute)
	for i := 0; i < 3; i++ {
		late := f.get(taskID)
		body := late.Body.String()
		require.Equal(t, http.StatusOK, late.Code, body)
		require.Equal(t, "unknown", gjson.Get(body, "status").String(), body)
		require.True(t, gjson.Get(body, "pending_review").Bool(), body)
		require.Equal(t, "h3_pending_review", gjson.Get(body, "error.code").String(), body)
		message := gjson.Get(body, "error.message").String()
		require.Contains(t, message, "任务编号已保留")
		require.Contains(t, message, "请勿重复提交")
		require.Contains(t, message, "不会因超时自动退回")
		require.Equal(t, taskID, gjson.Get(body, "id").String())
		require.Equal(t, taskID, gjson.Get(body, "request_id").String())
		require.NotContains(t, body, `"failed"`)
		requireNoVendorLeakExceptTask(t, body)
		f.requireUntouched(t, requestID)
	}
	logs := f.evidence.allText()
	require.Contains(t, logs, "h3.pending_review")
	require.Contains(t, logs, taskID, "the pending-review record names the task so it can be checked upstream")
	require.Contains(t, logs, requestID)

	// 上游恢复：照常出片，只结算一次。
	f.upstream.doStatus = nil
	f.upstream.status = func(string, string) (int, string) { return 200, h3SucceededCompShare }
	done := f.get(taskID)
	require.Equal(t, http.StatusOK, done.Code, done.Body.String())
	require.Equal(t, "succeeded", gjson.Get(done.Body.String(), "status").String())
	require.Equal(t, "succeeded", f.receipts.status[requestID])
}

// 上游恢复后并发查询：只结算一次，所有请求都拿到完成结果，退款额不被重复计算。
func TestH3QueryConcurrentPollsSettleOnce(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	taskID, requestID := h3Submitted(t, f, "job-concurrent")
	f.upstream.doStatus = func(*http.Request) (*http.Response, error) { return h3JSONResponse(502, `{}`) }
	require.Equal(t, "running", gjson.Get(f.get(taskID).Body.String(), "status").String())

	f.upstream.doStatus = func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, h3SucceededCompShare) }
	const workers = 16
	codes := make([]int, workers)
	statuses := make([]string, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			recorder := f.get(taskID)
			codes[i] = recorder.Code
			statuses[i] = gjson.Get(recorder.Body.String(), "status").String()
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		require.Equal(t, http.StatusOK, codes[i])
		require.Equal(t, "succeeded", statuses[i])
	}
	require.Equal(t, "succeeded", f.receipts.status[requestID])
	require.InDelta(t, 23.58, f.receipts.refunds[requestID], 1e-9, "refund = reserved 47.16 - used 2s*11.79, applied once")
	require.Len(t, f.receipts.receipts(), 1)
}

// 没有任务号、提交结果不明：保持现在的拦重提，响应一个字节都不变，也不去问上游。
func TestH3QueryWithoutTaskIDIsUnchanged(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	f.upstream.create = func(string, int) (int, string, error) { return 0, "", errors.New("read: connection reset by peer") }
	post := f.post("job-no-task", h3TextBody)
	require.Equal(t, http.StatusBadGateway, post.Code, post.Body.String())
	require.Equal(t, "h3_submission_unknown", gjson.Get(post.Body.String(), "error.code").String())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Empty(t, f.receipts.tasks[receipts[0].RequestID])
	// 即使之后查询路径被改成「全部处理中」，这条分支也不能受影响：上游查询钩子一旦被调用就失败。
	f.upstream.doStatus = func(*http.Request) (*http.Response, error) {
		t.Error("a query without a bound task id must not reach the upstream")
		return nil, errors.New("must not be called")
	}

	recorder := f.get(receipts[0].RequestID)

	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())
	require.Equal(t,
		`{"id":"`+receipts[0].RequestID+`","message":"Submission receipt is unknown; query this original request only","request_id":"`+receipts[0].RequestID+`","status":"unknown"}`,
		recorder.Body.String())
	require.Equal(t, []string{h3CompSharePost}, f.upstream.hostPaths(), "no upstream query was made")
	require.Empty(t, f.receipts.status[receipts[0].RequestID])
}

// 下载：状态核对遇到同样的短暂故障（挂起、5xx、断线、RetCode）回可重试的 503，不落终态、不结算；
// 恢复后同一个下载请求照常出片并结算一次。
func TestH3DownloadTransientStatusCheckIsRetryableNotPermanent(t *testing.T) {
	const signed = "https://files.metaso.cn/api/minimax/v2/video_generation/task-metaso-cn/content?expires=1&signature=x"
	succeeded := `{"task":{"id":"task-metaso-cn","status":"succeeded","resolution":"768P","usage":{"output_seconds":4},"content":{"url":"` + signed + `"}}}`
	for _, tc := range []struct {
		name string
		hook func(req *http.Request) (*http.Response, error)
		slow bool
	}{
		{"hang", h3Hang, true},
		{"http 502", func(*http.Request) (*http.Response, error) { return h3JSONResponse(502, `{}`) }, false},
		{"connection reset", func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset by peer") }, false},
		{"2xx retcode 150", func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, h3RetCode150) }, false},
		{"2xx empty object", func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, `{}`) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 1, 2) // Metaso 优先
			defer f.cleanup()
			require.Equal(t, http.StatusOK, f.post("job-dl", h3TextBody).Code)
			receipts := f.receipts.receipts()
			require.Equal(t, h3MetasoTask, f.receipts.tasks[receipts[0].RequestID])
			f.upstream.doStatus = tc.hook

			started := time.Now()
			recorder := f.download(h3MetasoTask)
			if tc.slow {
				require.Less(t, time.Since(started), 12*time.Second, "the status check is cut at about 8 seconds")
			}

			require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
			require.NotEmpty(t, recorder.Header().Get("Retry-After"), "a transient download failure tells the client to retry")
			require.Equal(t, "video_status_temporarily_unavailable", gjson.Get(recorder.Body.String(), "error.type").String(), recorder.Body.String())
			require.Empty(t, f.receipts.status[receipts[0].RequestID], "a transient failure must not settle the task")
			require.Empty(t, f.receipts.refunds[receipts[0].RequestID])
			requireNoVendorLeakExceptTask(t, recorder.Body.String())

			f.upstream.doStatus = func(req *http.Request) (*http.Response, error) {
				switch req.URL.Host {
				case "files.metaso.cn":
					return h3JSONResponse(200, "video-bytes")
				case "metaso.cn":
					return h3JSONResponse(200, succeeded)
				}
				return h3JSONResponse(404, `{}`)
			}
			ok := f.download(h3MetasoTask)
			require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
			require.Equal(t, "video-bytes", ok.Body.String())
			require.Equal(t, "succeeded", f.receipts.status[receipts[0].RequestID], "the finished task is settled once on the first successful download")
		})
	}
}

// 线路名的任务（回执里有 line）查询挂起：同样回「处理中」，编号、模型名和计费都不变；
// 恢复后照常出片，只结算一次，用量记录的模型恒为 MiniMax-H3，实际线路只在映射链里。
func TestH3LineTaskQueryHangKeepsIDModelAndBilling(t *testing.T) {
	for _, tc := range []struct {
		name, body, line string
	}{
		{"CompShare line", lineCompShareBody, service.H3LineCompShareModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := captureH3Usage(t)
			f, _ := newH3PolicyFixture(t, 2, 1, "compshare")
			defer f.cleanup()
			require.Equal(t, http.StatusOK, f.post("line-hang", tc.body).Code)
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)
			snap := receipts[0]
			requestID := snap.RequestID
			require.Equal(t, tc.line, snap.Line)
			require.Equal(t, h3CompShareTask, f.receipts.tasks[requestID])
			reserved := snap.Credits
			require.Len(t, usage(), 1)
			f.upstream.doStatus = h3Hang

			started := time.Now()
			recorder := f.get(h3CompShareTask)

			require.Less(t, time.Since(started), 12*time.Second)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			requireH3Running(t, recorder.Body.String(), h3CompShareTask)
			require.Equal(t, snap.BillingMode(), gjson.Get(recorder.Body.String(), "billing_mode").String(), "billing mode is unchanged")
			f.requireUntouched(t, requestID)
			require.Equal(t, reserved, f.receipts.receipts()[0].Credits, "the reservation is untouched")
			require.Equal(t, tc.line, f.receipts.receipts()[0].Line)
			logs := usage()
			require.Len(t, logs, 1, "a transient query writes no usage")
			require.Equal(t, "MiniMax-H3", logs[0].Model, "users only ever see MiniMax-H3")
			require.NotNil(t, logs[0].ModelMappingChain)
			require.Equal(t, "MiniMax-H3→"+tc.line, *logs[0].ModelMappingChain)

			f.upstream.doStatus = nil
			f.upstream.status = func(string, string) (int, string) { return 200, h3SucceededCompShare }
			done := f.get(h3CompShareTask)
			require.Equal(t, http.StatusOK, done.Code, done.Body.String())
			require.Equal(t, "succeeded", gjson.Get(done.Body.String(), "status").String())
			refund := f.receipts.refunds[requestID]
			require.InDelta(t, reserved/2, refund, 1e-9, "2 of 4 seconds used")
			require.Equal(t, http.StatusOK, f.get(h3CompShareTask).Code)
			require.Equal(t, refund, f.receipts.refunds[requestID], "settled once")
			logs = usage()
			require.Len(t, logs, 1)
			require.Equal(t, "MiniMax-H3", logs[0].Model, "users only ever see MiniMax-H3")
		})
	}
}

// 上游正文超过读取上限：这一次回的是一整段 JSON（处理中 / 可重试的 503），不会在已写出的响应后面再拼第二段。
func TestH3QueryAndDownloadOversizedBodyWritesOneResponse(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	taskID, requestID := h3Submitted(t, f, "job-big")
	f.cfg.Gateway.UpstreamResponseReadMaxBytes = 32
	f.upstream.doStatus = func(*http.Request) (*http.Response, error) { return h3JSONResponse(200, h3SucceededCompShare) }

	status := f.get(taskID)
	require.Equal(t, http.StatusOK, status.Code, status.Body.String())
	var one map[string]any
	require.NoError(t, json.Unmarshal(status.Body.Bytes(), &one), "exactly one JSON document: "+status.Body.String())
	requireH3Running(t, status.Body.String(), taskID)
	f.requireUntouched(t, requestID)

	download := f.download(taskID)
	require.Equal(t, http.StatusServiceUnavailable, download.Code, download.Body.String())
	require.NoError(t, json.Unmarshal(download.Body.Bytes(), &one), "exactly one JSON document: "+download.Body.String())
	require.NotEmpty(t, download.Header().Get("Retry-After"))
	f.requireUntouched(t, requestID)
}
