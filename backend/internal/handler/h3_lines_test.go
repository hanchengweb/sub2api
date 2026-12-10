//go:build unit

package handler

import (
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// H3 线路：MiniMax-H3-CompShare 只走优云账号，MiniMax-H3-Metaso 只走秘塔账号。
// 每个用例都先断言请求落在预期的替身主机上，再看结果；旧名 MiniMax-H3 的行为由原有测试守着。

const (
	lineMetasoBody    = `{"model":"MiniMax-H3-Metaso","prompt":"waves at dawn","resolution":"768p","duration":4,"ratio":"16:9"}`
	lineCompShareBody = `{"model":"MiniMax-H3-CompShare","prompt":"waves at dawn","resolution":"768p","duration":4,"ratio":"16:9"}`

	metasoCreatePath    = "POST metaso.cn/api/minimax/v2/video_generation"
	compShareCreatePath = "POST cp.compshare.cn/minimax/v2/video_generation"

	// 现行停接办法：账号映射换成占位名，线路名和旧名都选不上这个账号。
	h3PausedMapping = "MiniMax-H3-paused"
)

func (f *h3Fixture) setMapping(id int64, models ...string) {
	f.accounts.mu.Lock()
	defer f.accounts.mu.Unlock()
	for i := range f.accounts.accounts {
		if f.accounts.accounts[i].ID != id {
			continue
		}
		mapping := map[string]any{}
		for _, model := range models {
			mapping[model] = service.CompShareH3Model
		}
		f.accounts.accounts[i].Credentials["model_mapping"] = mapping
	}
}

// 两个账号都按上线后的样子配置：旧名加自己线路的名字。
func newH3LineFixture(t *testing.T, metasoPriority, compSharePriority int) *h3Fixture {
	t.Helper()
	f := newH3Fixture(t, metasoPriority, compSharePriority)
	f.setMapping(h3MetasoAccountID, service.CompShareH3Model, service.H3LineMetasoModel)
	f.setMapping(h3CompShareAccountID, service.CompShareH3Model, service.H3LineCompShareModel)
	return f
}

func captureH3Usage(t *testing.T) func() []service.UsageLog {
	t.Helper()
	var mu sync.Mutex
	var logs []service.UsageLog
	h3UsageLogSink = func(l *service.UsageLog) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, *l)
	}
	t.Cleanup(func() { h3UsageLogSink = nil })
	return func() []service.UsageLog {
		mu.Lock()
		defer mu.Unlock()
		return append([]service.UsageLog(nil), logs...)
	}
}

// 提交之后的拒绝由网关自己写 JSON，错误码在 error.code；没有可用账号时走统一的 errorResponse，错误码在 error.type。
func errCode(recorder interface{ String() string }) string {
	return gjson.Get(recorder.String(), "error.code").String()
}

func errType(recorder interface{ String() string }) string {
	return gjson.Get(recorder.String(), "error.type").String()
}

// 别名绝不落到另一家：即使另一家优先级更高，也只用自己线路的账号；发给上游的仍是规范名。
func TestH3LineNeverLandsOnTheOtherVendor(t *testing.T) {
	for _, tc := range []struct {
		name              string
		body              string
		line              string
		wantCreate        string
		wantAccount       int64
		wantVendor        string
		metasoPriority    int
		compSharePriority int
	}{
		{"CompShare line while Metaso has priority", lineCompShareBody, service.H3LineCompShareModel, compShareCreatePath, h3CompShareAccountID, "", 1, 2},
		{"Metaso line while CompShare has priority", lineMetasoBody, service.H3LineMetasoModel, metasoCreatePath, h3MetasoAccountID, "metaso", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := captureH3Usage(t)
			f := newH3LineFixture(t, tc.metasoPriority, tc.compSharePriority)
			defer f.cleanup()

			recorder := f.post("line-1", tc.body)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, []string{tc.wantCreate}, f.upstream.hostPaths(), "the line must reach its own vendor only")
			hit := f.upstream.snapshot()[0]
			require.Equal(t, "MiniMax-H3", gjson.GetBytes(hit.Body, "model").String(), "upstream always receives the canonical model name")
			require.NotContains(t, string(hit.Body), "MiniMax-H3-")
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)
			require.Equal(t, tc.wantAccount, receipts[0].AccountID)
			require.Equal(t, tc.wantVendor, receipts[0].Vendor)
			require.Equal(t, tc.line, receipts[0].Line)
			require.InDelta(t, 11.79*4, receipts[0].Credits, 1e-9, "the price is the existing MiniMax-H3 row, identical for both lines")
			logs := usage()
			require.Len(t, logs, 1)
			require.Equal(t, tc.line, logs[0].Model, "usage records the line name")
			require.Equal(t, tc.line, logs[0].RequestedModel)
			require.NotNil(t, logs[0].UpstreamModel)
			require.Equal(t, "MiniMax-H3", *logs[0].UpstreamModel)
			require.Equal(t, tc.wantAccount, logs[0].AccountID)
		})
	}
}

// 旧名在线路上线后仍按优先级顺序用、明确没建单才换家，用量照旧记旧名。
func TestH3LegacyNameStillOrdersByPriorityAndFailsOver(t *testing.T) {
	usage := captureH3Usage(t)
	f := newH3LineFixture(t, 1, 2)
	defer f.cleanup()
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "metaso.cn" {
			return 402, `{"type":"error","error":{"type":"x","message":"fixture"}}`, nil
		}
		return 200, `{"task_id":"task-compshare"}`, nil
	}

	recorder := f.post("legacy-1", h3TextBody)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{metasoCreatePath, compShareCreatePath}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 2)
	for _, receipt := range receipts {
		require.Empty(t, receipt.Line, "legacy receipts carry no line")
	}
	require.Equal(t, "submission_failover", f.receipts.status[receipts[0].RequestID])
	for _, l := range usage() {
		require.Equal(t, "MiniMax-H3", l.Model)
	}
}

// 后台把线路名误写到另一家的账号映射里：代码仍按账号的上游核对，线路请求不会用它。
func TestH3LineIgnoresAWronglyMappedAccountOfTheOtherVendor(t *testing.T) {
	f := newH3LineFixture(t, 1, 2)
	defer f.cleanup()
	f.setMapping(h3MetasoAccountID, h3PausedMapping)                                                                      // 秘塔已停接
	f.setMapping(h3CompShareAccountID, service.CompShareH3Model, service.H3LineMetasoModel, service.H3LineCompShareModel) // 配错：优云账号带了秘塔线路名

	recorder := f.post("line-2", lineMetasoBody)

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	require.Equal(t, service.H3LineUnavailableCode, errType(recorder.Body))
	require.Empty(t, f.upstream.hostPaths(), "no upstream may be contacted")
	require.Empty(t, f.receipts.receipts(), "no reservation may be made")
}

// 停一家不影响另一家，也不影响已提交任务的查询；两边轮流停都成立。
func TestH3PausingOneLineLeavesTheOtherLineAndLegacyWorking(t *testing.T) {
	f := newH3LineFixture(t, 1, 2)
	defer f.cleanup()

	// 先在秘塔线路提交一单，任务绑定在秘塔账号上。
	require.Equal(t, http.StatusOK, f.post("pause-0", lineMetasoBody).Code)
	require.Equal(t, []string{metasoCreatePath}, f.upstream.hostPaths())

	// 停秘塔：现行办法，映射换成占位名。
	f.setMapping(h3MetasoAccountID, h3PausedMapping)

	paused := f.post("pause-1", lineMetasoBody)
	require.Equal(t, http.StatusServiceUnavailable, paused.Code, paused.Body.String())
	require.Equal(t, service.H3LineUnavailableCode, errType(paused.Body))
	require.Equal(t, service.H3LineUnavailableMessage, gjson.Get(paused.Body.String(), "error.message").String())
	require.Equal(t, []string{metasoCreatePath}, f.upstream.hostPaths(), "a paused line contacts nobody")
	require.Len(t, f.receipts.receipts(), 1, "and reserves nothing")

	// 优云线路和旧名照常；旧名此时只剩优云。
	require.Equal(t, http.StatusOK, f.post("pause-2", lineCompShareBody).Code)
	require.Equal(t, http.StatusOK, f.post("pause-3", h3TextBody).Code)
	require.Equal(t, []string{metasoCreatePath, compShareCreatePath, compShareCreatePath}, f.upstream.hostPaths())

	// 已提交任务的查询不受影响：仍走秘塔账号。
	f.upstream.status = func(host, taskID string) (int, string) {
		return 200, `{"task":{"id":"` + taskID + `","status":"running"}}`
	}
	poll := f.get("task-metaso-cn")
	require.Equal(t, http.StatusOK, poll.Code, poll.Body.String())
	require.Equal(t, "GET metaso.cn/api/minimax/v2/query/video_generation/task-metaso-cn", f.upstream.hostPaths()[3])

	// 换过来：恢复秘塔、停优云。
	f.setMapping(h3MetasoAccountID, service.CompShareH3Model, service.H3LineMetasoModel)
	f.setMapping(h3CompShareAccountID, h3PausedMapping)
	other := f.post("pause-4", lineCompShareBody)
	require.Equal(t, http.StatusServiceUnavailable, other.Code, other.Body.String())
	require.Equal(t, service.H3LineUnavailableCode, errType(other.Body))
	require.Len(t, f.upstream.snapshot(), 4, "nothing new was sent upstream")
	require.Equal(t, http.StatusOK, f.post("pause-5", lineMetasoBody).Code)
	require.Equal(t, metasoCreatePath, f.upstream.hostPaths()[4])
}

// 别名失败整笔退款且只扣一次：上游明确拒绝不换家，预留整笔退回，用户看到统一的线路文案。
func TestH3LineRejectionRefundsInFullAndNeverTriesTheOtherVendor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		failHost   string
		failStatus int
		wantStatus int
		wantCode   string
		wantMsg    string
		wantCreate string
	}{
		{"Metaso balance exhausted", lineMetasoBody, "metaso.cn", 402, http.StatusServiceUnavailable, service.H3LineUnavailableCode, service.H3LineUnavailableMessage, metasoCreatePath},
		{"Metaso busy", lineMetasoBody, "metaso.cn", 429, http.StatusTooManyRequests, service.H3LineUnavailableCode, service.H3LineUnavailableMessage, metasoCreatePath},
		{"CompShare credentials rejected", lineCompShareBody, "cp.compshare.cn", 401, http.StatusServiceUnavailable, service.H3LineUnavailableCode, service.H3LineUnavailableMessage, compShareCreatePath},
		{"CompShare busy", lineCompShareBody, "cp.compshare.cn", 429, http.StatusTooManyRequests, service.H3LineUnavailableCode, service.H3LineUnavailableMessage, compShareCreatePath},
		{"Metaso content moderation", lineMetasoBody, "metaso.cn", 422, http.StatusUnprocessableEntity, "h3_content_rejected", "", metasoCreatePath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3LineFixture(t, 1, 2)
			defer f.cleanup()
			f.upstream.create = func(host string, _ int) (int, string, error) {
				if host == tc.failHost {
					return tc.failStatus, `{"type":"error","error":{"type":"x","message":"fixture"}}`, nil
				}
				return 200, `{"task_id":"task-other"}`, nil
			}

			recorder := f.post("reject-1", tc.body)

			require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
			require.Equal(t, tc.wantCode, errCode(recorder.Body))
			if tc.wantMsg != "" {
				require.Equal(t, tc.wantMsg, gjson.Get(recorder.Body.String(), "error.message").String())
			}
			require.NotContains(t, recorder.Body.String(), "CompShare")
			require.NotContains(t, recorder.Body.String(), "Metaso")
			require.Equal(t, []string{tc.wantCreate}, f.upstream.hostPaths(), "a rejected line must not be retried on the other vendor")
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1, "exactly one reservation is made")
			require.Equal(t, "submission_rejected", f.receipts.status[receipts[0].RequestID])
			require.InDelta(t, receipts[0].Credits, f.receipts.refunds[receipts[0].RequestID], 1e-9, "the whole reservation is refunded")
			require.InDelta(t, 11.79*4, receipts[0].Credits, 1e-9)
		})
	}
}

// 任务建成后失败：整笔退一次；成功：按实际秒数结算一次；反复查询不重复结算。
func TestH3LineTaskFailureRefundsOnceAndSuccessSettlesOnce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		task       string
		wantStatus string
		wantRefund func(credits float64) float64
	}{
		{"failed", `{"task":{"id":"task-metaso-cn","status":"failed"}}`, "failed", func(c float64) float64 { return c }},
		{"succeeded", `{"task":{"id":"task-metaso-cn","status":"succeeded","resolution":"768P","usage":{"output_seconds":4},"content":{"url":"https://files.metaso.cn/api/minimax/v2/video_generation/task-metaso-cn/content?expires=1&signature=x"}}}`, "succeeded", func(float64) float64 { return 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3LineFixture(t, 1, 2)
			defer f.cleanup()
			require.Equal(t, http.StatusOK, f.post("task-1", lineMetasoBody).Code)
			f.upstream.status = func(string, string) (int, string) { return 200, tc.task }
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)

			for i := 0; i < 3; i++ {
				require.Equal(t, http.StatusOK, f.get("task-metaso-cn").Code)
			}

			require.Equal(t, tc.wantStatus, f.receipts.status[receipts[0].RequestID])
			require.InDelta(t, tc.wantRefund(receipts[0].Credits), f.receipts.refunds[receipts[0].RequestID], 1e-9)
			require.Len(t, f.receipts.receipts(), 1, "polling never reserves again")
			for _, path := range f.upstream.hostPaths()[1:] {
				require.True(t, strings.HasPrefix(path, "GET metaso.cn/"), "lookups stay on the task's own vendor: %s", path)
			}
		})
	}
}

// 规格不被线路支持：提交前就拒绝并说明，没有预留、没有上游请求。
func TestH3LineSpecRejectionHappensBeforeAnyReservation(t *testing.T) {
	refs := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = `"https://files.example.invalid/ref` + string(rune('a'+i)) + `.jpg"`
		}
		return strings.Join(items, ",")
	}
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"Metaso rejects 4K", `{"model":"MiniMax-H3-Metaso","prompt":"waves","resolution":"4k","duration":4,"ratio":"16:9"}`, "不支持这个清晰度"},
		{"Metaso rejects over 15 seconds", `{"model":"MiniMax-H3-Metaso","prompt":"waves","resolution":"768p","duration":16,"ratio":"16:9"}`, "4 到 15 秒"},
		{"Metaso rejects more than five images", `{"model":"MiniMax-H3-Metaso","prompt":"waves","resolution":"768p","duration":4,"ratio":"16:9","reference_images":[` + refs(6) + `]}`, "最多 5 张"},
		{"Metaso rejects reference audio", `{"model":"MiniMax-H3-Metaso","content":[{"type":"text","text":"waves"},{"type":"audio_url","audio_url":{"url":"https://a.example.invalid/a.mp3"},"role":"reference_audio"}],"resolution":"768p","duration":4,"ratio":"16:9"}`, "不支持参考音频"},
		{"Metaso rejects text-only adaptive ratio", `{"model":"MiniMax-H3-Metaso","prompt":"waves","resolution":"768p","duration":4,"ratio":"adaptive"}`, "自适应画幅"},
		{"CompShare rejects over 30 seconds", `{"model":"MiniMax-H3-CompShare","prompt":"waves","resolution":"768p","duration":31,"ratio":"16:9"}`, "优云线路不接受"},
		{"CompShare rejects a resolution it does not have", `{"model":"MiniMax-H3-CompShare","prompt":"waves","resolution":"720p","duration":4,"ratio":"16:9"}`, "优云线路不接受"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3LineFixture(t, 1, 2)
			defer f.cleanup()

			recorder := f.post("spec-1", tc.body)

			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Contains(t, gjson.Get(recorder.Body.String(), "error.message").String(), tc.want)
			require.Contains(t, gjson.Get(recorder.Body.String(), "error.message").String(), "未扣积分")
			require.Empty(t, f.upstream.hostPaths())
			require.Empty(t, f.receipts.receipts())
		})
	}

	// 各自支持的上限仍然放行：优云 4K、30 秒，秘塔 2K、15 秒。
	f := newH3LineFixture(t, 1, 2)
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("spec-ok-1", `{"model":"MiniMax-H3-CompShare","prompt":"waves","resolution":"4k","duration":30,"ratio":"9:16"}`).Code)
	require.Equal(t, http.StatusOK, f.post("spec-ok-2", `{"model":"MiniMax-H3-Metaso","prompt":"waves","resolution":"2k","duration":15,"ratio":"16:9"}`).Code)
	require.Equal(t, []string{compShareCreatePath, metasoCreatePath}, f.upstream.hostPaths())
	hits := f.upstream.snapshot()
	require.Equal(t, "4K", gjson.GetBytes(hits[0].Body, "resolution").String())
	require.Equal(t, int64(30), gjson.GetBytes(hits[0].Body, "duration").Int())
	require.Equal(t, "2K", gjson.GetBytes(hits[1].Body, "resolution").String())
}

// 去重：同一个幂等键换线路重放得到冲突，不会静默落到另一条线路；同线路重放返回原回执。
func TestH3LineIdempotencyKeyCannotCrossLines(t *testing.T) {
	f := newH3LineFixture(t, 1, 2)
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("dup-1", lineMetasoBody).Code)
	require.Equal(t, []string{metasoCreatePath}, f.upstream.hostPaths())

	same := f.post("dup-1", lineMetasoBody)
	require.Equal(t, http.StatusAccepted, same.Code, same.Body.String())
	require.True(t, gjson.Get(same.Body.String(), "idempotent_replay").Bool())

	for name, body := range map[string]string{"other line": lineCompShareBody, "legacy name": h3TextBody} {
		crossed := f.post("dup-1", body)
		require.Equal(t, http.StatusBadRequest, crossed.Code, name+": "+crossed.Body.String())
	}
	require.Equal(t, []string{metasoCreatePath}, f.upstream.hostPaths(), "no further upstream call")
	require.Len(t, f.receipts.receipts(), 1)
}

// 分组模型列表列了 MiniMax-H3，就等于列了它的两条线路；线路只有真有账号服务时才出现。
func TestFilterModelsByCustomListExpandsH3Lines(t *testing.T) {
	selected := []string{"kling-v3", "MiniMax-H3"}
	live := []string{"kling-v3", "MiniMax-H3", "MiniMax-H3-Metaso", "MiniMax-H3-CompShare"}
	require.Equal(t, []string{"kling-v3", "MiniMax-H3", "MiniMax-H3-CompShare", "MiniMax-H3-Metaso"}, filterModelsByCustomList(live, nil, selected))

	onlyMetaso := []string{"kling-v3", "MiniMax-H3", "MiniMax-H3-Metaso"}
	require.Equal(t, []string{"kling-v3", "MiniMax-H3", "MiniMax-H3-Metaso"}, filterModelsByCustomList(onlyMetaso, nil, selected), "a paused line disappears from the list")

	dormant := []string{"kling-v3", "MiniMax-H3"}
	require.Equal(t, []string{"kling-v3", "MiniMax-H3"}, filterModelsByCustomList(dormant, nil, selected), "before any account is configured nothing new appears")

	notListed := []string{"kling-v3", "MiniMax-H3", "MiniMax-H3-Metaso"}
	require.Equal(t, []string{"kling-v3"}, filterModelsByCustomList(notListed, nil, []string{"kling-v3"}), "a group that does not list MiniMax-H3 does not expose the lines")
}
