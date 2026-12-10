//go:build unit

package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// CompShare「HTTP 200 + 非零 RetCode + 没有任务号」的整套验收：
// 替身上游按主机与调用序号返回脚本化的响应，每个用例先断言请求确实落在替身上、落在哪一家。
const (
	// 2026-12-10 生产实测的真实响应形态。
	h3SpaceFullBody     = `{"RetCode":226639,"Message":"空间已满，请删除部分素材或成片后重试","request_uuid":"a2ad9ba8-3366-4b6a-943a-9130b74eadb2"}`
	h3VendorRequestUUID = "a2ad9ba8-3366-4b6a-943a-9130b74eadb2"

	h3UserUnavailable = "视频生成上游暂不可用，已全额退回，请稍后再试"
	h3UserNoAccount   = "视频生成暂时不可用，未扣积分，请稍后再试。"

	h3CompSharePost = "POST cp.compshare.cn/minimax/v2/video_generation"
	h3MetasoPost    = "POST metaso.cn/api/minimax/v2/video_generation"

	h3MetasoBalanceEnvelope = `{"type":"error","error":{"type":"insufficient_balance_error","message":"fixture balance low","http_code":"402"}}`
)

// 回给用户的内容里不得出现供应商名称、对方错误码、对方原文与对方请求编号。
func requireNoVendorLeak(t *testing.T, body string) {
	t.Helper()
	lower := strings.ToLower(body)
	for _, banned := range []string{"226639", "retcode", "空间已满", "request_uuid", h3VendorRequestUUID, "compshare", "metaso", "insufficient_balance"} {
		require.NotContains(t, lower, strings.ToLower(banned), "user-facing body must not carry vendor details")
	}
}

func (f *h3Fixture) requireRefundedInFull(t *testing.T, snap *service.CompShareH3Snapshot, wantStatus string) {
	t.Helper()
	require.Equal(t, wantStatus, f.receipts.status[snap.RequestID])
	require.Greater(t, snap.Credits, 0.0)
	require.InDelta(t, snap.Credits, f.receipts.refunds[snap.RequestID], 1e-9, "the reservation must be released in full")
}

func (f *h3Fixture) opsEventWithReason(t *testing.T, reason string) service.OpsUpstreamErrorEvent {
	t.Helper()
	for _, ev := range f.evidence.opsEvents() {
		if ev.Reason == reason {
			return ev
		}
	}
	t.Fatalf("no ops upstream error event with reason %q; got %+v", reason, f.evidence.opsEvents())
	return service.OpsUpstreamErrorEvent{}
}

func countPosts(hits []string, post string) int {
	n := 0
	for _, hit := range hits {
		if hit == post {
			n++
		}
	}
	return n
}

// CompShare 空间已满：第一家的预留整笔释放，转给第二家，第二家只扣一次；
// 空间满的账号按既有的账号异常机制下线，运维错误里能看到对方错误码与请求编号。
func TestH3CompShareSpaceFullFailsOverAndChargesSecondVendorOnce(t *testing.T) {
	f := newH3Fixture(t, 2, 1) // CompShare 优先级更高，先被选中
	defer f.cleanup()
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "cp.compshare.cn" {
			return 200, h3SpaceFullBody, nil
		}
		return 200, `{"task_id":"task-metaso"}`, nil
	}

	recorder := f.post("job-space-full", h3TextBody)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{h3CompSharePost, h3MetasoPost}, f.upstream.hostPaths(), "both requests must reach the stand-ins, CompShare first")
	hits := f.upstream.snapshot()
	require.Equal(t, "Bearer fixture-compshare", hits[0].Authorization)
	require.Equal(t, "Bearer fixture-metaso", hits[1].Authorization)
	require.NotEqual(t, hits[0].IdempotencyKey, hits[1].IdempotencyKey, "a new reservation gets a new request id")

	receipts := f.receipts.receipts()
	require.Len(t, receipts, 2)
	require.Equal(t, h3CompShareAccountID, receipts[0].AccountID)
	require.Equal(t, h3MetasoAccountID, receipts[1].AccountID)
	f.requireRefundedInFull(t, receipts[0], "submission_failover")
	require.Empty(t, f.receipts.status[receipts[1].RequestID], "the second vendor's reservation stays open until the task finishes")
	require.Equal(t, "task-metaso", f.receipts.tasks[receipts[1].RequestID])
	require.Empty(t, f.receipts.tasks[receipts[0].RequestID], "no task id is ever bound to the rejected reservation")
	require.InDelta(t, receipts[0].Credits, receipts[1].Credits, 1e-9, "price does not depend on the vendor")
	require.Equal(t, 1, countPosts(f.upstream.hostPaths(), h3MetasoPost), "the second vendor is charged once")

	require.Equal(t, []int64{h3CompShareAccountID}, f.accounts.setTempIDs, "the existing account-exception mechanism parks the full account")
	require.Equal(t, []string{"grok h3 storage full"}, f.accounts.setTempReasons)

	// 证据：对方错误码、对方请求编号、HTTP 状态进运维错误记录和日志。
	ev := f.opsEventWithReason(t, "business_error_space_full")
	require.Equal(t, http.StatusOK, ev.UpstreamStatusCode)
	require.Equal(t, h3VendorRequestUUID, ev.UpstreamRequestID)
	require.Equal(t, h3CompShareAccountID, ev.AccountID)
	require.Contains(t, ev.UpstreamResponseBody, "226639")
	require.LessOrEqual(t, len(ev.UpstreamResponseBody), 1024+len("…"))
	logs := f.evidence.allText()
	require.Contains(t, logs, "RetCode=226639")
	require.Contains(t, logs, h3VendorRequestUUID)
	require.Contains(t, logs, "grok_media.h3_submission_failover")

	// 同一幂等键重放：落在换手后的有效回执上，不再向任何上游发请求。
	before := len(f.upstream.snapshot())
	replay := f.post("job-space-full", h3TextBody)
	require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
	require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
	require.Len(t, f.upstream.snapshot(), before)
	require.Len(t, f.receipts.receipts(), 2, "the replay must not reserve again")
}

// 没有第二家：整笔退回，用户看到明确的中文提示，不含供应商名称与对方原文；
// 账号下线后再来的新请求不产生预留，也给出明确提示。
func TestH3SoleCompShareSpaceFullRefundsInFullAndHidesVendorDetails(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	f.accounts.accounts = f.accounts.accounts[1:] // 只剩 CompShare
	require.Equal(t, h3CompShareAccountID, f.accounts.accounts[0].ID)
	f.upstream.create = func(string, int) (int, string, error) { return 200, h3SpaceFullBody, nil }

	recorder := f.post("job-sole", h3TextBody)

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{h3CompSharePost}, f.upstream.hostPaths())
	require.Equal(t, "h3_upstream_unavailable", gjson.Get(recorder.Body.String(), "error.code").String())
	require.Equal(t, h3UserUnavailable, gjson.Get(recorder.Body.String(), "error.message").String())
	requireNoVendorLeak(t, recorder.Body.String())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	f.requireRefundedInFull(t, receipts[0], "submission_rejected")
	require.Equal(t, []int64{h3CompShareAccountID}, f.accounts.setTempIDs)

	// 下线期间的新请求：没有可用账号，不预留、不扣积分，错误码不变，提示是中文。
	again := f.post("job-sole-2", h3TextBody)
	require.Equal(t, http.StatusServiceUnavailable, again.Code, again.Body.String())
	require.Equal(t, "grok_media_no_eligible_account", gjson.Get(again.Body.String(), "error.type").String(), "the error code is unchanged")
	require.Equal(t, h3UserNoAccount, gjson.Get(again.Body.String(), "error.message").String())
	require.Len(t, f.receipts.receipts(), 1, "no reservation is made when nobody can take the order")
	require.Equal(t, []string{h3CompSharePost}, f.upstream.hostPaths(), "nothing reaches the parked vendor")

	// 同一幂等键重放：落在已退回的回执上，不再请求上游，不二次扣费。
	before := len(f.upstream.snapshot())
	replay := f.post("job-sole", h3TextBody)
	require.Len(t, f.upstream.snapshot(), before)
	require.Len(t, f.receipts.receipts(), 1)
	require.NotEqual(t, http.StatusOK, replay.Code)
	requireNoVendorLeak(t, replay.Body.String())
}

// 两家都拒绝：第一家整笔退回换手，第二家的拒绝同样整笔退回，用户拿到同一条明确的错误。
func TestH3BothUpstreamsRejectRefundsEveryReservationWithTheSameClearError(t *testing.T) {
	for _, tc := range []struct {
		name                string
		metasoPriority      int
		compSharePriority   int
		create              func(host string, n int) (int, string, error)
		wantPosts           []string
		wantParked          []int64
		wantParkedReasons   []string
		wantFirstSettled    string
		wantFirstAccountID  int64
		wantSecondAccountID int64
	}{
		{
			name: "compshare space full then metaso 2xx balance envelope", metasoPriority: 2, compSharePriority: 1,
			create: func(host string, _ int) (int, string, error) {
				if host == "cp.compshare.cn" {
					return 200, h3SpaceFullBody, nil
				}
				return 200, h3MetasoBalanceEnvelope, nil
			},
			wantPosts:  []string{h3CompSharePost, h3MetasoPost},
			wantParked: []int64{h3CompShareAccountID, h3MetasoAccountID}, wantParkedReasons: []string{"grok h3 storage full", "grok payment required"},
			wantFirstAccountID: h3CompShareAccountID, wantSecondAccountID: h3MetasoAccountID,
		},
		{
			name: "metaso http 402 then compshare space full", metasoPriority: 1, compSharePriority: 2,
			create: func(host string, _ int) (int, string, error) {
				if host == "metaso.cn" {
					return 402, `{"type":"error","error":{"type":"insufficient_balance_error","message":"fixture"}}`, nil
				}
				return 200, h3SpaceFullBody, nil
			},
			wantPosts:  []string{h3MetasoPost, h3CompSharePost},
			wantParked: []int64{h3MetasoAccountID, h3CompShareAccountID}, wantParkedReasons: []string{"grok payment required", "grok h3 storage full"},
			wantFirstAccountID: h3MetasoAccountID, wantSecondAccountID: h3CompShareAccountID,
		},
		{
			name: "compshare space full then metaso http 402", metasoPriority: 2, compSharePriority: 1,
			create: func(host string, _ int) (int, string, error) {
				if host == "cp.compshare.cn" {
					return 200, h3SpaceFullBody, nil
				}
				return 402, `{"type":"error","error":{"type":"insufficient_balance_error","message":"fixture"}}`, nil
			},
			wantPosts:  []string{h3CompSharePost, h3MetasoPost},
			wantParked: []int64{h3CompShareAccountID, h3MetasoAccountID}, wantParkedReasons: []string{"grok h3 storage full", "grok payment required"},
			wantFirstAccountID: h3CompShareAccountID, wantSecondAccountID: h3MetasoAccountID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, tc.metasoPriority, tc.compSharePriority)
			defer f.cleanup()
			f.upstream.create = tc.create

			recorder := f.post("job-both", h3TextBody)

			require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
			require.Equal(t, tc.wantPosts, f.upstream.hostPaths(), "each vendor is tried exactly once, in priority order")
			require.Equal(t, "h3_upstream_unavailable", gjson.Get(recorder.Body.String(), "error.code").String())
			require.Equal(t, h3UserUnavailable, gjson.Get(recorder.Body.String(), "error.message").String())
			requireNoVendorLeak(t, recorder.Body.String())
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 2)
			require.Equal(t, tc.wantFirstAccountID, receipts[0].AccountID)
			require.Equal(t, tc.wantSecondAccountID, receipts[1].AccountID)
			f.requireRefundedInFull(t, receipts[0], "submission_failover")
			f.requireRefundedInFull(t, receipts[1], "submission_rejected")
			require.ElementsMatch(t, tc.wantParked, f.accounts.setTempIDs)
			require.ElementsMatch(t, tc.wantParkedReasons, f.accounts.setTempReasons)

			// 两家都下线后，新请求给出明确的中文提示，不预留。
			again := f.post("job-both-2", h3TextBody)
			require.Equal(t, http.StatusServiceUnavailable, again.Code, again.Body.String())
			require.Equal(t, "grok_media_no_eligible_account", gjson.Get(again.Body.String(), "error.type").String(), "the error code is unchanged")
			require.Equal(t, h3UserNoAccount, gjson.Get(again.Body.String(), "error.message").String())
			require.Len(t, f.receipts.receipts(), 2)
			require.Equal(t, tc.wantPosts, f.upstream.hostPaths())
		})
	}
}

// 分类：限流类换家但不下线账号；不在表里的码退款但不换家、不下线账号。
func TestH3CompShareBusinessErrorClassesDriveFailoverAndParking(t *testing.T) {
	for _, tc := range []struct {
		name          string
		body          string
		wantFailover  bool
		wantParkedAs  string // 空表示不下线
		wantEventKind string
	}{
		{"rate limit fails over without parking", `{"RetCode":226604,"Message":"当前资源不足，请稍后再试","request_uuid":"rate-1"}`, true, "", "business_error_rate_limit"},
		{"account state fails over and parks", `{"RetCode":226606,"Message":"账号未实名认证","request_uuid":"acct-1"}`, true, "grok h3 account restricted", "business_error_account_state"},
		{"unknown code is refunded but does not fail over or park", `{"RetCode":299999,"Message":"something new","request_uuid":"new-1"}`, false, "", "business_error_unclassified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 2, 1)
			defer f.cleanup()
			f.upstream.create = func(host string, _ int) (int, string, error) {
				if host == "cp.compshare.cn" {
					return 200, tc.body, nil
				}
				return 200, `{"task_id":"task-metaso"}`, nil
			}

			recorder := f.post("job-class", h3TextBody)

			receipts := f.receipts.receipts()
			f.requireRefundedInFull(t, receipts[0], map[bool]string{true: "submission_failover", false: "submission_rejected"}[tc.wantFailover])
			if tc.wantFailover {
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, []string{h3CompSharePost, h3MetasoPost}, f.upstream.hostPaths())
				require.Len(t, receipts, 2)
			} else {
				require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
				require.Equal(t, []string{h3CompSharePost}, f.upstream.hostPaths(), "an unknown code must not send the same request to another vendor")
				require.Len(t, receipts, 1)
				requireNoVendorLeak(t, recorder.Body.String())
			}
			if tc.wantParkedAs == "" {
				require.Empty(t, f.accounts.setTempIDs)
			} else {
				require.Equal(t, []string{tc.wantParkedAs}, f.accounts.setTempReasons)
			}
			require.Empty(t, f.accounts.rateLimitedAccountIDs(), "business errors must not rate-limit lookups for existing tasks")
			ev := f.opsEventWithReason(t, tc.wantEventKind)
			require.Equal(t, http.StatusOK, ev.UpstreamStatusCode)
			require.NotEmpty(t, ev.UpstreamRequestID)
		})
	}
}

// 内容审核与参数类（Metaso 的 2xx 错误封装，折算成与 HTTP 状态完全相同的分类）：
// 内容审核不换家，直接拒绝并整笔退回；限流换家且不下线；余额类换家并下线。
func TestH3MetasoBusinessEnvelopesFollowTheSameClassificationAsHTTPStatuses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		body         string
		wantStatus   int
		wantCode     string
		wantFailover bool
		wantParked   bool
	}{
		{"moderation 422", `{"type":"error","error":{"type":"unprocessable","code":1026,"message":"content rejected","http_code":"422"}}`, 422, "h3_content_rejected", false, false},
		{"moderation base_resp 1026", `{"base_resp":{"status_code":1026,"status_msg":"sensitive"}}`, 422, "h3_content_rejected", false, false},
		{"rate limit base_resp 1002", `{"base_resp":{"status_code":1002,"status_msg":"rate limit"}}`, 0, "", true, false},
		{"balance base_resp 1008", `{"base_resp":{"status_code":1008,"status_msg":"insufficient balance"}}`, 0, "", true, true},
		{"balance envelope 402", h3MetasoBalanceEnvelope, 0, "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 1, 2)
			defer f.cleanup()
			f.upstream.create = func(host string, _ int) (int, string, error) {
				if host == "metaso.cn" {
					return 200, tc.body, nil
				}
				return 200, `{"task_id":"task-compshare"}`, nil
			}

			recorder := f.post("job-envelope", h3TextBody)

			receipts := f.receipts.receipts()
			if tc.wantFailover {
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, []string{h3MetasoPost, h3CompSharePost}, f.upstream.hostPaths())
				f.requireRefundedInFull(t, receipts[0], "submission_failover")
			} else {
				require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
				require.Equal(t, tc.wantCode, gjson.Get(recorder.Body.String(), "error.code").String())
				require.Equal(t, []string{h3MetasoPost}, f.upstream.hostPaths(), "content and parameter rejections must not be sent to another vendor")
				require.Len(t, receipts, 1)
				f.requireRefundedInFull(t, receipts[0], "submission_rejected")
			}
			if tc.wantParked {
				require.Equal(t, []int64{h3MetasoAccountID}, f.accounts.setTempIDs)
				require.Equal(t, []string{"grok payment required"}, f.accounts.setTempReasons)
			} else {
				require.Empty(t, f.accounts.setTempIDs)
			}
		})
	}
}

// 不满足「错误码非零且没有任何任务号」的 2xx，仍是结果不明：不退款、不换家、不另行预留。
func TestH3UnrecognisedSuccessBodiesStayUnknownAndAreNeverRefunded(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		// 响应里带着可用的任务号时，哪怕同时带错误码，也按「可能已建单」处理：绑定任务号、不退款。
		wantBound string
	}{
		{"no code and no task id", `{"Message":"ok"}`, ""},
		{"empty object", `{}`, ""},
		{"zero RetCode and no task id", `{"RetCode":0,"Message":"ok"}`, ""},
		{"string RetCode", `{"RetCode":"226639","Message":"空间已满"}`, ""},
		{"fractional RetCode", `{"RetCode":226639.5,"Message":"x"}`, ""},
		{"broken json", `{"RetCode":226639,`, ""},
		{"array body", `[{"RetCode":226639}]`, ""},
		{"malformed task id", `{"task_id":"bad id with spaces"}`, ""},
		{"error code but also a nested task", `{"RetCode":226639,"data":{"task":{"id":"task-maybe-created"}}}`, ""},
		{"error code with a task id list", `{"RetCode":226639,"task_ids":["task-maybe-created"]}`, ""},
		{"error code but also a task id", `{"RetCode":226639,"Message":"x","task_id":"task-maybe-created"}`, "task-maybe-created"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 2, 1)
			defer f.cleanup()
			f.upstream.create = func(host string, _ int) (int, string, error) { return 200, tc.body, nil }

			recorder := f.post("job-unknown", h3TextBody)

			require.Equal(t, []string{h3CompSharePost}, f.upstream.hostPaths(), "an unknown outcome must not be sent to another vendor")
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1, "no second reservation")
			require.Empty(t, f.receipts.status[receipts[0].RequestID], "no refund and no settlement")
			require.Empty(t, f.receipts.refunds[receipts[0].RequestID])
			require.Empty(t, f.accounts.setTempIDs, "an unknown outcome does not park the account")
			if tc.wantBound != "" {
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, tc.wantBound, f.receipts.tasks[receipts[0].RequestID])
				return
			}
			require.Empty(t, f.receipts.tasks[receipts[0].RequestID])
			require.NotEqual(t, http.StatusOK, recorder.Code)
			require.NotEqual(t, http.StatusAccepted, recorder.Code)
			// 无论哪种，证据都要留下，方便运维看到真实的响应。
			require.NotEmpty(t, f.evidence.opsEvents(), "unrecognised responses must leave an ops error record")
		})
	}
}

// 查询返回非零 RetCode：永远不能当作任务失败，不结算、不退款，任务仍可继续查询。
func TestH3QueryBusinessErrorNeverSettlesOrRefunds(t *testing.T) {
	for _, tc := range []struct {
		name         string
		priorityHigh string
		bad          string
		taskID       string
	}{
		{"compshare 8039 job not found", "compshare", `{"RetCode":8039,"Message":"job not found","request_uuid":"q-1"}`, "task-cp-compshare-cn"},
		{"compshare space full on a query", "compshare", h3SpaceFullBody, "task-cp-compshare-cn"},
		{"metaso 2xx error envelope", "metaso", `{"type":"error","error":{"type":"not_found","http_code":"404"}}`, "task-metaso-cn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metaso, compshare := 2, 1
			if tc.priorityHigh == "metaso" {
				metaso, compshare = 1, 2
			}
			f := newH3Fixture(t, metaso, compshare)
			defer f.cleanup()
			f.upstream.create = func(host string, _ int) (int, string, error) {
				return 200, `{"task_id":"` + tc.taskID + `"}`, nil
			}
			require.Equal(t, http.StatusOK, f.post("job-query", h3TextBody).Code)
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)
			require.Equal(t, tc.taskID, f.receipts.tasks[receipts[0].RequestID])

			f.upstream.status = func(string, string) (int, string) { return 200, tc.bad }
			for i := 0; i < 3; i++ {
				recorder := f.get(tc.taskID)
				// 已绑任务号的查询遇到对方的业务错误：回 200 处理中，编号与请求一致，客户端继续查原任务。
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, "running", gjson.Get(recorder.Body.String(), "status").String(), recorder.Body.String())
				require.Equal(t, tc.taskID, gjson.Get(recorder.Body.String(), "id").String())
				require.NotContains(t, strings.ToLower(recorder.Body.String()), `"failed"`)
				requireNoVendorLeakExceptTask(t, recorder.Body.String())
				require.Empty(t, f.receipts.status[receipts[0].RequestID], "a query business error must not settle the task")
				require.Empty(t, f.receipts.refunds[receipts[0].RequestID], "a query business error must never refund")
			}
			require.Len(t, f.receipts.receipts(), 1)
			require.NotEmpty(t, f.evidence.opsEvents(), "the failed query leaves an ops error record")

			// 对方恢复后，同一任务照常查询并按真实结果结算。
			f.upstream.status = func(host, id string) (int, string) {
				return 200, `{"task":{"id":"` + tc.taskID + `","status":"failed","error":{"code":"1026","message":"fixture"}}}`
			}
			ok := f.get(tc.taskID)
			require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
			f.requireRefundedInFull(t, receipts[0], "failed")
		})
	}
}

// 下载时状态查询返回业务错误：不结算、不退款，也留下证据。
func TestH3DownloadStatusBusinessErrorNeverSettlesOrRefunds(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	f.upstream.create = func(string, int) (int, string, error) { return 200, `{"task_id":"task-cp-compshare-cn"}`, nil }
	require.Equal(t, http.StatusOK, f.post("job-dl", h3TextBody).Code)
	receipts := f.receipts.receipts()
	f.upstream.status = func(string, string) (int, string) {
		return 200, `{"RetCode":8039,"Message":"job not found","request_uuid":"dl-1"}`
	}

	recorder := f.download("task-cp-compshare-cn")

	require.GreaterOrEqual(t, recorder.Code, 500, recorder.Body.String())
	require.Empty(t, f.receipts.status[receipts[0].RequestID])
	require.Empty(t, f.receipts.refunds[receipts[0].RequestID])
	ev := f.opsEventWithReason(t, "task_receipt_mismatch")
	require.Equal(t, "dl-1", ev.UpstreamRequestID)
	require.Contains(t, ev.UpstreamResponseBody, "8039")
}

// 日志与运维错误记录里不得出现账号密钥、Authorization、带签名的链接、用户提示词与图片地址，
// 即使对方把它们原样回显在错误信息里。
func TestH3EvidenceNeverCarriesSecretsPromptsOrSignedLinks(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()
	hostile := `{"RetCode":226639,"Message":"prompt waves at dawn rejected; key fixture-compshare; Authorization: Bearer sk-live-abcdef123456; see https://cdn.example.com/v.mp4?signature=abc123&expires=99 and https://files.example.invalid/ref.jpg","request_uuid":"` + h3VendorRequestUUID + `","prompt":"waves at dawn","content":[{"type":"text","text":"waves at dawn"},{"type":"image_url","image_url":{"url":"https://files.example.invalid/ref.jpg"}}],"api_key":"fixture-compshare","download_url":"https://cdn.example.com/v.mp4?signature=abc123"}`
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "cp.compshare.cn" {
			return 200, hostile, nil
		}
		return 200, `{"task_id":"task-metaso"}`, nil
	}

	recorder := f.post("job-evidence", `{"model":"MiniMax-H3","prompt":"waves at dawn","resolution":"768p","duration":4,"ratio":"16:9","image":"https://files.example.invalid/ref.jpg"}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{h3CompSharePost, h3MetasoPost}, f.upstream.hostPaths())
	logs := f.evidence.allText()
	require.Contains(t, logs, "226639", "the vendor error code is kept")
	require.Contains(t, logs, h3VendorRequestUUID, "the vendor request id is kept")
	for _, secret := range []string{
		"waves at dawn", "fixture-compshare", "fixture-metaso", "sk-live-abcdef123456", "Bearer sk-live",
		"signature=abc123", "expires=99", "files.example.invalid/ref.jpg", "cdn.example.com/v.mp4",
	} {
		require.NotContains(t, logs, secret, "evidence must not carry %q", secret)
	}
	for _, ev := range f.evidence.opsEvents() {
		require.LessOrEqual(t, len(ev.UpstreamResponseBody), 1024+len("…"))
	}
}

// 402 暂停：只挡新单；已建任务的状态查询、结算与下载照常走原账号；人工停用的账号仍按旧规则不可读。
func TestH3PaymentRequiredPauseBlocksNewOrdersButServesExistingTasks(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("job-a", h3TextBody).Code)
	require.Equal(t, []string{h3MetasoPost}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Equal(t, "task-metaso-cn", f.receipts.tasks[receipts[0].RequestID])

	// 之后秘塔对新单返回 402，走真实的账号暂停路径；CompShare 接力。
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "metaso.cn" {
			return 402, `{"type":"error","error":{"type":"insufficient_balance_error","message":"fixture"}}`, nil
		}
		return 200, `{"task_id":"task-cp-compshare-cn"}`, nil
	}
	require.Equal(t, http.StatusOK, f.post("job-b", h3TextBody).Code)
	require.Equal(t, []int64{h3MetasoAccountID}, f.accounts.setTempIDs)
	require.Equal(t, []string{"grok payment required"}, f.accounts.setTempReasons)
	metasoPosts := countPosts(f.upstream.hostPaths(), h3MetasoPost)
	require.Equal(t, 2, metasoPosts)

	// 新单被挡：不再打到秘塔。
	require.Equal(t, http.StatusOK, f.post("job-c", h3TextBody).Code)
	require.Equal(t, metasoPosts, countPosts(f.upstream.hostPaths(), h3MetasoPost), "a paused account takes no new orders")

	// 旧任务：反复查询（线上事故里同一任务连续 66 次 503）都要走通。
	f.upstream.status = func(host, taskID string) (int, string) {
		if host == "metaso.cn" {
			return 200, `{"task":{"id":"task-metaso-cn","status":"processing"}}`
		}
		return 200, `{"task":{"id":"` + taskID + `","status":"processing"}}`
	}
	for i := 0; i < 5; i++ {
		recorder := f.get("task-metaso-cn")
		require.Equal(t, http.StatusOK, recorder.Code, "query %d: %s", i, recorder.Body.String())
		require.Equal(t, "running", gjson.Get(recorder.Body.String(), "status").String())
	}
	require.Equal(t, metasoPosts, countPosts(f.upstream.hostPaths(), h3MetasoPost), "queries are GETs and never create orders")

	// 任务完成：结算与下载同样走原账号。
	const signed = "https://files.metaso.cn/api/minimax/v2/video_generation/task-metaso-cn/content?expires=1&signature=x"
	f.upstream.status = func(host, taskID string) (int, string) {
		switch host {
		case "files.metaso.cn":
			return 200, "video-bytes"
		case "metaso.cn":
			return 200, `{"task":{"id":"task-metaso-cn","status":"succeeded","resolution":"768P","usage":{"output_seconds":4},"content":{"url":"` + signed + `"}}}`
		}
		return 404, `{}`
	}
	download := f.download("task-metaso-cn")
	require.Equal(t, http.StatusOK, download.Code, download.Body.String())
	require.Equal(t, "video-bytes", download.Body.String())
	require.Equal(t, "succeeded", f.receipts.status[receipts[0].RequestID], "download settles the finished task on its original account")
	require.Equal(t, metasoPosts, countPosts(f.upstream.hostPaths(), h3MetasoPost))

	// 人工停用的账号仍然按旧规则：不可查询。
	f.accounts.accounts[0].Schedulable = false
	manual := f.get("task-metaso-cn")
	require.Equal(t, http.StatusServiceUnavailable, manual.Code, manual.Body.String())
	require.Equal(t, "video_status_temporarily_unavailable", gjson.Get(manual.Body.String(), "error.type").String())
}
