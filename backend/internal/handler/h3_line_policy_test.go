//go:build unit

package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 线路由运营在 CRM 配置：网关 settings 里的 h3_line_policy 决定三个名字（MiniMax-H3、-CompShare、-Metaso）
// 实际走哪家。这里的用例都用替身上游，先断言请求落在预期主机上，再看回执、用量与响应。

// h3SettingsRepo 是内存版 settings 表：按整条值比较后写入，和真实库的行为一致。
type h3SettingsRepo struct {
	mu     sync.Mutex
	values map[string]string
	// failReads 为真时读取返回错误，模拟库抖动。
	failReads bool
}

func newH3SettingsRepo() *h3SettingsRepo { return &h3SettingsRepo{values: map[string]string{}} }

func (r *h3SettingsRepo) Get(_ context.Context, key string) (*service.Setting, error) {
	value, err := r.GetValue(context.Background(), key)
	if err != nil {
		return nil, err
	}
	return &service.Setting{Key: key, Value: value}, nil
}

func (r *h3SettingsRepo) GetValue(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failReads {
		return "", fmt.Errorf("fixture: settings read failed")
	}
	value, ok := r.values[key]
	if !ok {
		return "", service.ErrSettingNotFound
	}
	return value, nil
}

func (r *h3SettingsRepo) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = value
	return nil
}

func (r *h3SettingsRepo) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]string{}
	for _, key := range keys {
		if value, ok := r.values[key]; ok {
			out[key] = value
		}
	}
	return out, nil
}

func (r *h3SettingsRepo) SetMultiple(_ context.Context, values map[string]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, value := range values {
		r.values[key] = value
	}
	return nil
}

func (r *h3SettingsRepo) GetAll(context.Context) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.values))
	for key, value := range r.values {
		out[key] = value
	}
	return out, nil
}

func (r *h3SettingsRepo) Delete(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.values, key)
	return nil
}

// CompareAndSwapValue：仅当当前值等于 expected 时写入；expected 为 nil 表示这一行必须还不存在。
func (r *h3SettingsRepo) CompareAndSwapValue(_ context.Context, key string, expected *string, next string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, exists := r.values[key]
	if expected == nil && exists || expected != nil && (!exists || current != *expected) {
		return false, nil
	}
	r.values[key] = next
	return true, nil
}

func h3PolicyJSON(line string, version int) string {
	return fmt.Sprintf(`{"line":%q,"version":%d,"updated_at":"2026-12-11T10:00:00Z","updated_by":"ops","previous_line":"auto"}`, line, version)
}

// newH3PolicyFixture 按上线后的样子配置两个账号，并把策略写进 settings。line 为空表示没有策略行。
func newH3PolicyFixture(t *testing.T, metasoPriority, compSharePriority int, line string) (*h3Fixture, *h3SettingsRepo) {
	t.Helper()
	repo := newH3SettingsRepo()
	if line != "" {
		repo.values[service.SettingKeyH3LinePolicy] = h3PolicyJSON(line, 7)
	}
	f := newH3FixtureWithSettings(t, metasoPriority, compSharePriority, service.NewSettingService(repo, &config.Config{}))
	f.setMapping(h3MetasoAccountID, service.CompShareH3Model, service.H3LineMetasoModel)
	f.setMapping(h3CompShareAccountID, service.CompShareH3Model, service.H3LineCompShareModel)
	return f, repo
}

// 切线：写入新的策略值并让缓存立刻失效（等价于过了 3 秒缓存时间）。
func (f *h3Fixture) setPolicy(t *testing.T, repo *h3SettingsRepo, line string, version int) {
	t.Helper()
	repo.mu.Lock()
	repo.values[service.SettingKeyH3LinePolicy] = h3PolicyJSON(line, version)
	repo.mu.Unlock()
	f.settings.InvalidateH3LinePolicyCache()
}

// httptestPost 与 f.post 相同，另可带额外请求头。
func httptestPost(f *h3Fixture, key, body string, headers map[string]string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/videos/generations", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	f.router.ServeHTTP(recorder, req)
	return recorder
}

// h3SeedRequestID 是上线前的回执请求号算法（第 0 次预留），测试里单独写一份，当作旧格式的规格。
func h3SeedRequestID(userID, keyID int64, id string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", userID, keyID, id)))
	return "csh3-" + hex.EncodeToString(digest[:])[:56]
}

// seed 往回执库里放一张已有的回执，并绑定任务号（模拟「已提交成功」的旧任务）。
func (r *h3ReceiptRepo) seed(snap *service.CompShareH3Snapshot, taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snaps[snap.RequestID] = snap
	r.order = append(r.order, snap.RequestID)
	r.tasks[snap.RequestID] = taskID
}

const (
	bodyLegacy    = h3TextBody
	bodyCompShare = lineCompShareBody
	bodyMetaso    = lineMetasoBody
)

var forbiddenWords = []string{"优云", "秘塔", "CompShare", "Metaso", "compshare", "metaso"}

func requireNoVendorWords(t *testing.T, text, where string) {
	t.Helper()
	for _, word := range forbiddenWords {
		require.NotContains(t, text, word, where)
	}
}

// 三个名字都按运营当前线路走，即使另一家的账号优先级更高；发给上游的永远是规范名，用户可见的模型名恒为 MiniMax-H3。
func TestH3PolicyDecidesTheLineForAllThreeNames(t *testing.T) {
	for _, policy := range []struct {
		line        string
		wantCreate  string
		wantAccount int64
		wantVendor  string
		wantLine    string
		metasoPrio  int
		compPrio    int
	}{
		{"compshare", compShareCreatePath, h3CompShareAccountID, "", service.H3LineCompShareModel, 1, 2},
		{"metaso", metasoCreatePath, h3MetasoAccountID, "metaso", service.H3LineMetasoModel, 2, 1},
	} {
		for _, body := range []string{bodyLegacy, bodyCompShare, bodyMetaso} {
			name := policy.line + " policy / " + gjson.Get(body, "model").String()
			t.Run(name, func(t *testing.T) {
				usage := captureH3Usage(t)
				f, _ := newH3PolicyFixture(t, policy.metasoPrio, policy.compPrio, policy.line)
				defer f.cleanup()

				recorder := f.post("pol-1", body)

				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, []string{policy.wantCreate}, f.upstream.hostPaths(), "the operator's line decides, not the name and not the priority")
				hit := f.upstream.snapshot()[0]
				require.Equal(t, "MiniMax-H3", gjson.GetBytes(hit.Body, "model").String())
				receipts := f.receipts.receipts()
				require.Len(t, receipts, 1)
				require.Equal(t, policy.wantAccount, receipts[0].AccountID)
				require.Equal(t, policy.wantVendor, receipts[0].Vendor)
				require.Equal(t, policy.wantLine, receipts[0].Line, "the receipt records the line that actually served it")
				logs := usage()
				require.Len(t, logs, 1)
				require.Equal(t, "MiniMax-H3", logs[0].Model, "users only ever see MiniMax-H3")
				require.Equal(t, "MiniMax-H3", logs[0].RequestedModel)
				require.Nil(t, logs[0].UpstreamModel, "upstream model is MiniMax-H3 too, so it is not recorded separately")
				require.NotNil(t, logs[0].ModelMappingChain)
				require.Equal(t, "MiniMax-H3→"+policy.wantLine, *logs[0].ModelMappingChain, "admins can still see which line served it")
				require.Equal(t, policy.wantAccount, logs[0].AccountID)
				require.InDelta(t, 11.79*4, receipts[0].Credits, 1e-9, "price is still the MiniMax-H3 row")
			})
		}
	}
}

// 没有策略行、策略是 auto：三个名字都回到旧行为（按账号优先级，明确没建单才换另一家），线路名不再指定厂商。
func TestH3AutoPolicyKeepsLegacyPriorityBehaviourForAllNames(t *testing.T) {
	for _, line := range []string{"", "auto"} {
		for _, body := range []string{bodyLegacy, bodyCompShare, bodyMetaso} {
			t.Run("policy "+line+" / "+gjson.Get(body, "model").String(), func(t *testing.T) {
				usage := captureH3Usage(t)
				f, _ := newH3PolicyFixture(t, 1, 2, line)
				defer f.cleanup()

				recorder := f.post("auto-1", body)

				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, []string{metasoCreatePath}, f.upstream.hostPaths(), "the higher priority vendor serves, whatever the body names")
				receipts := f.receipts.receipts()
				require.Len(t, receipts, 1)
				require.Empty(t, receipts[0].Line, "auto leaves no line on the receipt")
				require.Equal(t, "metaso", receipts[0].Vendor)
				logs := usage()
				require.Len(t, logs, 1)
				require.Equal(t, "MiniMax-H3", logs[0].Model)
				require.NotNil(t, logs[0].ModelMappingChain)
				require.Equal(t, "MiniMax-H3→"+service.H3LineMetasoModel, *logs[0].ModelMappingChain, "the serving vendor is still recorded for admins")
			})
		}
	}

	// 凭据类拒绝时，自动线路可继续尝试另一账号。
	f, _ := newH3PolicyFixture(t, 1, 2, "auto")
	defer f.cleanup()
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "metaso.cn" {
			return 401, `{"type":"error","error":{"type":"x","message":"fixture"}}`, nil
		}
		return 200, `{"task_id":"task-compshare"}`, nil
	}
	require.Equal(t, http.StatusOK, f.post("auto-2", bodyCompShare).Code)
	require.Equal(t, []string{metasoCreatePath, compShareCreatePath}, f.upstream.hostPaths())
}

// 切线前后同一个幂等键只算一次：第二次是重放，不再预留、不再请求上游、不再扣费。
func TestH3SameIdempotencyKeyAcrossALineSwitchIsOneTaskAndOneCharge(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string
		firstPolicy   string
		secondPolicy  string
		wantCreate    string
	}{
		{"same name", bodyLegacy, bodyLegacy, "compshare", "metaso", compShareCreatePath},
		{"old client switches name too", bodyCompShare, bodyMetaso, "compshare", "metaso", compShareCreatePath},
		{"back to the first line", bodyMetaso, bodyMetaso, "metaso", "compshare", metasoCreatePath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := captureH3Usage(t)
			f, repo := newH3PolicyFixture(t, 1, 2, tc.firstPolicy)
			defer f.cleanup()

			require.Equal(t, http.StatusOK, f.post("switch-1", tc.first).Code)
			f.setPolicy(t, repo, tc.secondPolicy, 8)
			replay := f.post("switch-1", tc.second)

			require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
			require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
			require.Equal(t, []string{tc.wantCreate}, f.upstream.hostPaths(), "the task is submitted once, on its original line")
			require.Len(t, f.receipts.receipts(), 1, "and reserved once")
			require.Len(t, usage(), 1, "and charged once")
		})
	}

	// 参数真的不同的同键请求仍然是冲突。
	f, repo := newH3PolicyFixture(t, 1, 2, "compshare")
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("switch-2", bodyLegacy).Code)
	f.setPolicy(t, repo, "metaso", 8)
	different := f.post("switch-2", `{"model":"MiniMax-H3","prompt":"another prompt","resolution":"768p","duration":4,"ratio":"16:9"}`)
	require.Equal(t, http.StatusBadRequest, different.Code, different.Body.String())
	require.Len(t, f.receipts.receipts(), 1)
}

// 上线前已经产生的回执（载荷哈希里带线路名，或旧名的无线路哈希）在切线之后重试，仍然识别为重放。
func TestH3ReceiptsWrittenBeforeTheChangeStillReplay(t *testing.T) {
	canonical, err := service.NormalizeCompShareH3Request([]byte(bodyCompShare))
	require.NoError(t, err)
	legacyHash := func(line string) string {
		if line == "" {
			return service.HashUsageRequestPayload(canonical)
		}
		withLine, err := sjson.SetBytes(canonical, "h3_line", line)
		require.NoError(t, err)
		return service.HashUsageRequestPayload(withLine)
	}
	for _, tc := range []struct {
		name string
		line string
		body string
	}{
		{"old name, no line in hash", "", bodyLegacy},
		{"CompShare line in hash", service.H3LineCompShareModel, bodyCompShare},
		{"Metaso line in hash", service.H3LineMetasoModel, bodyMetaso},
		// 切线后同一个键可能换着名字重试：哈希与线路无关，旧格式的三种哈希都要认。
		{"Metaso line in hash, retried under the old name", service.H3LineMetasoModel, bodyLegacy},
		{"CompShare line in hash, retried under the Metaso name", service.H3LineCompShareModel, bodyMetaso},
		{"no line in hash, retried under the CompShare name", "", bodyCompShare},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newH3PolicyFixture(t, 1, 2, "metaso")
			defer f.cleanup()
			// 先按旧代码的样子造一张已提交的回执：任务号已绑定，请求体哈希是旧格式。
			f.receipts.seed(&service.CompShareH3Snapshot{
				RequestID: h3SeedRequestID(903, 905, "old-key"), UserID: 903, APIKeyID: 905, GroupID: 904, AccountID: h3CompShareAccountID,
				PayloadHash: legacyHash(tc.line), Request: canonical, Resolution: "768p", Duration: 4, Credits: 47.16, Line: tc.line, Dispatched: true,
			}, "task-compshare-cp")

			replay := f.post("old-key", tc.body)

			require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
			require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
			require.Empty(t, f.upstream.hostPaths(), "nothing is sent upstream for a replay")
			require.Len(t, f.receipts.receipts(), 1)
		})
	}
}

// 在途任务不换线：任务提交后运营切线，取结果和下载仍回原账号；新任务走新线路。
func TestH3InFlightTasksStayOnTheirOriginalAccountWhenTheLineSwitches(t *testing.T) {
	f, repo := newH3PolicyFixture(t, 1, 2, "compshare")
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("flight-1", bodyLegacy).Code)
	require.Equal(t, []string{compShareCreatePath}, f.upstream.hostPaths())

	f.setPolicy(t, repo, "metaso", 8)
	f.upstream.status = func(host, taskID string) (int, string) {
		return 200, `{"task":{"id":"` + taskID + `","status":"running"}}`
	}
	poll := f.get("task-cp-compshare-cn")
	require.Equal(t, http.StatusOK, poll.Code, poll.Body.String())
	require.Equal(t, "GET cp.compshare.cn/minimax/v2/query/video_generation/task-cp-compshare-cn", f.upstream.hostPaths()[1], "the original task is still polled on its own account")

	require.Equal(t, http.StatusOK, f.post("flight-2", bodyLegacy).Code)
	require.Equal(t, metasoCreatePath, f.upstream.hostPaths()[2], "a new task follows the new line")
	require.Len(t, f.receipts.receipts(), 2)
}

// 目标线路没有可用账号：不悄悄换到另一家，没有预留、没有上游请求，文案是中性的。
func TestH3PolicyLineWithoutAServingAccountNeverFallsBackToTheOtherVendor(t *testing.T) {
	f, _ := newH3PolicyFixture(t, 1, 2, "metaso")
	defer f.cleanup()
	f.setMapping(h3MetasoAccountID, h3PausedMapping)

	for _, body := range []string{bodyLegacy, bodyCompShare, bodyMetaso} {
		recorder := f.post("down-"+gjson.Get(body, "model").String(), body)
		require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
		require.Equal(t, service.H3LineUnavailableCode, errType(recorder.Body))
		require.Equal(t, "视频生成暂时不可用，未扣积分，请稍后再试。", gjson.Get(recorder.Body.String(), "error.message").String())
		requireNoVendorWords(t, recorder.Body.String(), "unavailable response")
	}
	require.Empty(t, f.upstream.hostPaths())
	require.Empty(t, f.receipts.receipts())
}

// 单线路测试头：只对管理员密钥生效；非管理员带头被忽略（不报错、不泄露），按策略走。
func TestH3TestHeaderOnlyWorksForAdminKeyOwners(t *testing.T) {
	post := func(f *h3Fixture, key, line string) int {
		t.Helper()
		recorder := httptestPost(f, key, bodyLegacy, map[string]string{"X-H3-Line-Test": line})
		return recorder.Code
	}

	t.Run("non admin is ignored", func(t *testing.T) {
		f, _ := newH3PolicyFixture(t, 1, 2, "compshare")
		defer f.cleanup()
		require.Equal(t, http.StatusOK, post(f, "hdr-1", "metaso"))
		require.Equal(t, []string{compShareCreatePath}, f.upstream.hostPaths(), "the policy line serves; the header changed nothing")
	})
	t.Run("admin reaches either line regardless of the policy", func(t *testing.T) {
		f, _ := newH3PolicyFixture(t, 1, 2, "compshare")
		defer f.cleanup()
		f.apiKey.User.Role = service.RoleAdmin
		require.Equal(t, http.StatusOK, post(f, "hdr-2", "metaso"))
		require.Equal(t, http.StatusOK, post(f, "hdr-3", "compshare"))
		require.Equal(t, []string{metasoCreatePath, compShareCreatePath}, f.upstream.hostPaths())
		receipts := f.receipts.receipts()
		require.Equal(t, service.H3LineMetasoModel, receipts[0].Line)
		require.Equal(t, service.H3LineCompShareModel, receipts[1].Line)
	})
	t.Run("admin with an unknown value is treated as no header", func(t *testing.T) {
		f, _ := newH3PolicyFixture(t, 1, 2, "compshare")
		defer f.cleanup()
		f.apiKey.User.Role = service.RoleAdmin
		require.Equal(t, http.StatusOK, post(f, "hdr-4", "somewhere"))
		require.Equal(t, []string{compShareCreatePath}, f.upstream.hostPaths())
	})
}

// 规格超出当前线路：提交前拒绝，400，错误码 h3_spec_unsupported，没有预留、没有上游请求；文案中性且带「未扣积分」。
func TestH3SpecBeyondTheCurrentLineIsRejectedBeforeReservation(t *testing.T) {
	refs := make([]string, 6)
	for i := range refs {
		refs[i] = fmt.Sprintf(`"https://files.example.invalid/ref%d.jpg"`, i)
	}
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"4K", `{"model":"MiniMax-H3","prompt":"waves","resolution":"4k","duration":4,"ratio":"16:9"}`, "当前视频清晰度最高支持 2K，请改选 480P、768P、1080P 或 2K 后重试。未扣积分。"},
		{"30 seconds", `{"model":"MiniMax-H3","prompt":"waves","resolution":"768p","duration":30,"ratio":"16:9"}`, "当前视频时长为 4 到 15 秒，请调整时长后重试。未扣积分。"},
		{"reference audio", `{"model":"MiniMax-H3","content":[{"type":"text","text":"waves"},{"type":"audio_url","audio_url":{"url":"https://a.example.invalid/a.mp3"},"role":"reference_audio"}],"resolution":"768p","duration":4,"ratio":"16:9"}`, "当前视频暂不支持参考音频，请去掉音频后重试。未扣积分。"},
		{"six reference images", `{"model":"MiniMax-H3","prompt":"waves","resolution":"768p","duration":4,"ratio":"16:9","reference_images":[` + strings.Join(refs, ",") + `]}`, "当前最多支持 5 张参考图，其中首帧、尾帧各最多 1 张。未扣积分。"},
		{"text only adaptive ratio", `{"model":"MiniMax-H3","prompt":"waves","resolution":"768p","duration":4,"ratio":"adaptive"}`, "只有文字、没有参考图时，请指定画幅，或提供参考图。未扣积分。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newH3PolicyFixture(t, 1, 2, "metaso")
			defer f.cleanup()

			recorder := f.post("spec-"+tc.name, tc.body)

			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Equal(t, "invalid_request_error", errType(recorder.Body))
			require.Equal(t, "h3_spec_unsupported", errCode(recorder.Body))
			require.Equal(t, tc.want, gjson.Get(recorder.Body.String(), "error.message").String())
			requireNoVendorWords(t, recorder.Body.String(), "spec rejection")
			require.Empty(t, f.upstream.hostPaths())
			require.Empty(t, f.receipts.receipts())
		})
	}

	// 优云线路下同样的大参数成功；文案里的上限随线路变化，不是硬编码。
	f, _ := newH3PolicyFixture(t, 1, 2, "compshare")
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("spec-ok", `{"model":"MiniMax-H3","prompt":"waves","resolution":"4k","duration":30,"ratio":"9:16"}`).Code)
	over := f.post("spec-over", `{"model":"MiniMax-H3","prompt":"waves","resolution":"4k","duration":31,"ratio":"16:9"}`)
	require.Equal(t, http.StatusBadRequest, over.Code, over.Body.String())
	require.Equal(t, "当前视频时长为 4 到 30 秒，请调整时长后重试。未扣积分。", gjson.Get(over.Body.String(), "error.message").String())
	require.Equal(t, "h3_spec_unsupported", errCode(over.Body))
}

// 已经成功提交的任务，在切线后重试同一个幂等键：先按回执重放，再谈参数，不会被新线路的规格误拒。
func TestH3ReplayIsAnsweredBeforeTheSpecIsChecked(t *testing.T) {
	f, repo := newH3PolicyFixture(t, 1, 2, "compshare")
	defer f.cleanup()
	big := `{"model":"MiniMax-H3","prompt":"waves","resolution":"4k","duration":30,"ratio":"9:16"}`
	require.Equal(t, http.StatusOK, f.post("big-1", big).Code)

	f.setPolicy(t, repo, "metaso", 8)
	replay := f.post("big-1", big)

	require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
	require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
	require.Len(t, f.upstream.hostPaths(), 1)

	fresh := f.post("big-2", big)
	require.Equal(t, http.StatusBadRequest, fresh.Code, "a new submission is still checked against the new line")
}

// 所有用户可能看到的拒绝文案都不含厂商名与线路名。
func TestH3UserVisibleRejectionsNeverNameAVendor(t *testing.T) {
	type scenario struct {
		name   string
		policy string
		body   string
		create func(host string, n int) (int, string, error)
	}
	reject := func(status int) func(string, int) (int, string, error) {
		return func(string, int) (int, string, error) {
			return status, `{"type":"error","error":{"type":"x","message":"fixture CompShare Metaso 优云 秘塔"}}`, nil
		}
	}
	for _, tc := range []scenario{
		{"metaso 402", "metaso", bodyLegacy, reject(402)},
		{"metaso 429", "metaso", bodyLegacy, reject(429)},
		{"metaso 400", "metaso", bodyLegacy, reject(400)},
		{"metaso 422", "metaso", bodyLegacy, reject(422)},
		{"metaso 503", "metaso", bodyLegacy, reject(503)},
		{"compshare 401", "compshare", bodyLegacy, reject(401)},
		{"compshare 403", "compshare", bodyLegacy, reject(403)},
		{"compshare 429", "compshare", bodyLegacy, reject(429)},
		{"compshare 400", "compshare", bodyLegacy, reject(400)},
		{"compshare 422", "compshare", bodyLegacy, reject(422)},
		{"compshare 502", "compshare", bodyLegacy, reject(502)},
		{"auto compshare 401", "auto", bodyCompShare, reject(401)},
		{"auto compshare 422", "auto", bodyCompShare, reject(422)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newH3PolicyFixture(t, 1, 2, tc.policy)
			defer f.cleanup()
			if tc.policy == "auto" {
				f.setMapping(h3MetasoAccountID, h3PausedMapping)
			}
			f.upstream.create = tc.create

			recorder := f.post("words-1", tc.body)

			requireNoVendorWords(t, recorder.Body.String(), tc.name+" body")
			for key := range recorder.Header() {
				requireNoVendorWords(t, strings.Join(recorder.Header().Values(key), ","), tc.name+" header "+key)
			}
		})
	}
}

// 个人密钥模式的旧桌面端会一直提交本机存着的两个旧线路名（/v1/models 里早已没有它们）：
// 一直被接受，按运营当前的线路走，按 MiniMax-H3 计费，同一个幂等键只扣一次，返回里不出现线路名。这两个名字不设下线日期。
func TestH3OldLineNamesStayAcceptedAndNeverShowUp(t *testing.T) {
	wantPath := map[string]string{"compshare": compShareCreatePath, "metaso": metasoCreatePath, "auto": metasoCreatePath /* 自动：账号优先级高的那家，这里秘塔优先 */}
	for _, policy := range []string{"compshare", "metaso", "auto"} {
		for _, body := range []string{bodyCompShare, bodyMetaso} {
			name := policy + " policy / " + gjson.Get(body, "model").String()
			t.Run(name, func(t *testing.T) {
				usage := captureH3Usage(t)
				f, _ := newH3PolicyFixture(t, 1, 2, policy)
				defer f.cleanup()
				f.upstream.create = func(string, int) (int, string, error) { return 200, `{"task_id":"task-fixture-1"}`, nil }

				first := f.post("old-name-1", body)

				require.Equal(t, http.StatusOK, first.Code, first.Body.String())
				require.Equal(t, []string{wantPath[policy]}, f.upstream.hostPaths())
				requireNoVendorWords(t, first.Body.String(), "submit body")
				requireNoVendorWords(t, fmt.Sprint(first.Header()), "submit headers")
				receipts := f.receipts.receipts()
				require.Len(t, receipts, 1)
				require.InDelta(t, 11.79*4, receipts[0].Credits, 1e-9, "billed at the MiniMax-H3 price row")
				logs := usage()
				require.Len(t, logs, 1)
				require.Equal(t, "MiniMax-H3", logs[0].Model)
				require.Equal(t, "MiniMax-H3", logs[0].RequestedModel)

				// 同一个键，不管再用哪个旧名重放：回原来那一单，不再预留、不再请求上游、不再记用量。
				for _, again := range []string{bodyCompShare, bodyMetaso, bodyLegacy} {
					replay := f.post("old-name-1", again)
					require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
					require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
					requireNoVendorWords(t, replay.Body.String(), "replay body")
				}
				require.Len(t, f.receipts.receipts(), 1, "charged once")
				require.Len(t, f.upstream.hostPaths(), 1, "no second upstream call")
				require.Len(t, usage(), 1)
			})
		}
	}
}

// 线路停接（映射换成占位名）之后，已提交任务的同键重放仍回原来那一单：不 503、不重新预留、不循环。
func TestH3ReplayAfterTheLineWasPausedStillAnswersFromTheReceipt(t *testing.T) {
	f, _ := newH3PolicyFixture(t, 1, 2, "metaso")
	defer f.cleanup()
	require.Equal(t, http.StatusOK, f.post("paused-replay", bodyMetaso).Code)
	f.setMapping(h3MetasoAccountID, h3PausedMapping)

	replay := f.post("paused-replay", bodyLegacy)

	require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
	require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
	require.Len(t, f.receipts.receipts(), 1)
	require.Equal(t, []string{metasoCreatePath}, f.upstream.hostPaths())

	// 同一时刻的新提交（新键）才会因为没有可用账号被拒。
	fresh := f.post("paused-fresh", bodyLegacy)
	require.Equal(t, http.StatusServiceUnavailable, fresh.Code, fresh.Body.String())
}
