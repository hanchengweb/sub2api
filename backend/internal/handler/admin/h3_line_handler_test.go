//go:build unit

package admin

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 内存版 settings 表：整条值比较后写入，行为与真实库一致。
type h3LineSettingsRepo struct {
	mu     sync.Mutex
	values map[string]string
}

func (r *h3LineSettingsRepo) Get(ctx context.Context, key string) (*service.Setting, error) {
	value, err := r.GetValue(ctx, key)
	if err != nil {
		return nil, err
	}
	return &service.Setting{Key: key, Value: value}, nil
}

func (r *h3LineSettingsRepo) GetValue(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	value, ok := r.values[key]
	if !ok {
		return "", service.ErrSettingNotFound
	}
	return value, nil
}

func (r *h3LineSettingsRepo) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = value
	return nil
}

func (r *h3LineSettingsRepo) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *h3LineSettingsRepo) SetMultiple(context.Context, map[string]string) error { return nil }
func (r *h3LineSettingsRepo) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (r *h3LineSettingsRepo) Delete(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.values, key)
	return nil
}

func (r *h3LineSettingsRepo) CompareAndSwapValue(_ context.Context, key string, expected *string, next string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, exists := r.values[key]
	if expected == nil && exists || expected != nil && (!exists || current != *expected) {
		return false, nil
	}
	r.values[key] = next
	return true, nil
}

type h3LineAccounts struct {
	mu       sync.Mutex
	accounts []service.Account
}

func (l *h3LineAccounts) ListByPlatform(context.Context, string) ([]service.Account, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]service.Account(nil), l.accounts...), nil
}

func h3LineAccount(id int64, baseURL string, priority int, models ...string) service.Account {
	mapping := map[string]any{}
	for _, model := range models {
		mapping[model] = service.CompShareH3Model
	}
	return service.Account{ID: id, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: priority,
		Credentials: map[string]any{"base_url": baseURL, "api_key": "fixture-only", "model_mapping": mapping}}
}

type h3LineFixture struct {
	router   *gin.Engine
	repo     *h3LineSettingsRepo
	accounts *h3LineAccounts
	settings *service.SettingService
}

func newH3LineFixture(t *testing.T) *h3LineFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	previous := service.DefaultIdempotencyCoordinator()
	service.SetDefaultIdempotencyCoordinator(service.NewIdempotencyCoordinator(newMemoryIdempotencyRepoStub(), service.DefaultIdempotencyConfig()))
	t.Cleanup(func() { service.SetDefaultIdempotencyCoordinator(previous) })

	repo := &h3LineSettingsRepo{values: map[string]string{}}
	accounts := &h3LineAccounts{accounts: []service.Account{
		h3LineAccount(27, "https://cp.compshare.cn", 2, service.CompShareH3Model, service.H3LineCompShareModel),
		h3LineAccount(28, "https://metaso.cn", 1, service.CompShareH3Model, service.H3LineMetasoModel),
	}}
	settings := service.NewSettingService(repo, &config.Config{})
	handler := NewH3LineHandler(service.NewH3LineAdminService(settings, accounts))
	router := gin.New()
	router.GET("/api/v1/admin/h3-line", handler.Get)
	router.PUT("/api/v1/admin/h3-line", handler.Put)
	return &h3LineFixture{router: router, repo: repo, accounts: accounts, settings: settings}
}

func (f *h3LineFixture) do(method, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/admin/h3-line", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, req)
	return recorder
}

// put 与 CRM 一样同时带 X-Idempotency-Key 和 Idempotency-Key。
func (f *h3LineFixture) put(key, body string) *httptest.ResponseRecorder {
	return f.do(http.MethodPut, body, map[string]string{"X-Idempotency-Key": key, "Idempotency-Key": key})
}

func putBody(line string, expected int) string {
	return fmt.Sprintf(`{"line":%q,"expected_version":%d,"operator":{"id":"11111111-1111-1111-1111-111111111111","name":"李四"},"reason":"晚高峰换线"}`, line, expected)
}

// 没有策略行：auto，版本 0；两条线路的规格与账号数都在。
func TestH3LineGetWithoutAPolicyRowIsAuto(t *testing.T) {
	f := newH3LineFixture(t)

	recorder := f.do(http.MethodGet, "", nil)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	body := recorder.Body.String()
	require.EqualValues(t, 0, gjson.Get(body, "code").Int())
	require.Equal(t, "auto", gjson.Get(body, "data.line").String())
	require.Equal(t, "metaso", gjson.Get(body, "data.effective").String(), "auto follows the account priority: the Metaso account has the lower priority number")
	require.EqualValues(t, 0, gjson.Get(body, "data.version").Int())
	require.True(t, gjson.Get(body, "data.updated_at").Type == gjson.Null)
	require.True(t, gjson.Get(body, "data.updated_by").Type == gjson.Null)
	lines := gjson.Get(body, "data.lines").Array()
	require.Len(t, lines, 2)
	require.Equal(t, "compshare", lines[0].Get("id").String())
	require.True(t, lines[0].Get("serving").Bool())
	require.EqualValues(t, 1, lines[0].Get("accounts.total").Int())
	require.EqualValues(t, 1, lines[0].Get("accounts.schedulable").Int())
	require.EqualValues(t, 0, lines[0].Get("accounts.paused").Int())
	require.Equal(t, `["480P","768P","1080P","2K","4K"]`, lines[0].Get("spec.resolutions").Raw)
	require.EqualValues(t, 4, lines[0].Get("spec.duration.min").Int())
	require.EqualValues(t, 30, lines[0].Get("spec.duration.max").Int())
	require.True(t, lines[0].Get("spec.max_reference_images").Type == gjson.Null)
	require.True(t, lines[0].Get("spec.reference_audio").Bool())
	require.True(t, lines[0].Get("spec.adaptive_ratio_without_image").Bool())
	require.Equal(t, "metaso", lines[1].Get("id").String())
	require.Equal(t, `["480P","768P","1080P","2K"]`, lines[1].Get("spec.resolutions").Raw)
	require.EqualValues(t, 15, lines[1].Get("spec.duration.max").Int())
	require.EqualValues(t, 5, lines[1].Get("spec.max_reference_images").Int())
	require.False(t, lines[1].Get("spec.reference_audio").Bool())
	require.False(t, lines[1].Get("spec.adaptive_ratio_without_image").Bool())
	t.Logf("GET body: %s", body)
}

// 切换成功：回包结构与 GET 相同，line 是请求的线路，version 正好是 expected_version + 1，带 previous_line。
func TestH3LineSwitchReturnsTheNewStateWithTheNextVersion(t *testing.T) {
	f := newH3LineFixture(t)

	recorder := f.put("h3-line-key-0001", putBody("metaso", 0))

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	body := recorder.Body.String()
	require.EqualValues(t, 0, gjson.Get(body, "code").Int())
	require.Equal(t, "metaso", gjson.Get(body, "data.line").String())
	require.EqualValues(t, 1, gjson.Get(body, "data.version").Int(), "exactly expected_version + 1")
	require.Equal(t, "auto", gjson.Get(body, "data.previous_line").String())
	require.Equal(t, "李四", gjson.Get(body, "data.updated_by").String())
	require.NotEmpty(t, gjson.Get(body, "data.updated_at").String())
	require.EqualValues(t, 3, gjson.Get(body, "data.effective_after_seconds").Int())
	require.Len(t, gjson.Get(body, "data.lines").Array(), 2)

	// 第二次：从 metaso 切到 compshare，previous_line 是 metaso。
	second := f.put("h3-line-key-0002", putBody("compshare", 1))
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Equal(t, "compshare", gjson.Get(second.Body.String(), "data.line").String())
	require.EqualValues(t, 2, gjson.Get(second.Body.String(), "data.version").Int())
	require.Equal(t, "metaso", gjson.Get(second.Body.String(), "data.previous_line").String())

	// 网关自己把 updated_by、previous_line 写进了设置值（审计中间件会脱敏 PUT 请求体）。
	stored := f.repo.values[service.SettingKeyH3LinePolicy]
	require.Equal(t, "compshare", gjson.Get(stored, "line").String())
	require.EqualValues(t, 2, gjson.Get(stored, "version").Int())
	require.Equal(t, "李四", gjson.Get(stored, "updated_by").String())
	require.Equal(t, "metaso", gjson.Get(stored, "previous_line").String())
	require.Equal(t, "晚高峰换线", gjson.Get(stored, "reason").String())

	// auto 也可以选，写一条 line=auto 的记录，版本照常加 1，不删行。
	back := f.put("h3-line-key-0003", putBody("auto", 2))
	require.Equal(t, http.StatusOK, back.Code, back.Body.String())
	require.Equal(t, "auto", gjson.Get(back.Body.String(), "data.line").String())
	require.EqualValues(t, 3, gjson.Get(back.Body.String(), "data.version").Int())
	require.Equal(t, "auto", gjson.Get(f.do(http.MethodGet, "", nil).Body.String(), "data.line").String())
	t.Logf("PUT 200 body: %s", body)
}

// 同一个幂等键重放，回的是原来那份结果，哪怕之后线路又被别人改过；同键不同请求是 409 idempotency_payload_mismatch。
func TestH3LineSameKeyReplaysTheOriginalResultEvenAfterTheLineChanged(t *testing.T) {
	f := newH3LineFixture(t)
	first := f.put("h3-line-replay-1", putBody("metaso", 0))
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	other := f.put("h3-line-replay-2", putBody("compshare", 1))
	require.Equal(t, http.StatusOK, other.Code, other.Body.String())
	require.EqualValues(t, 2, gjson.Get(f.do(http.MethodGet, "", nil).Body.String(), "data.version").Int())

	replay := f.put("h3-line-replay-1", putBody("metaso", 0))

	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, "true", replay.Header().Get("X-Idempotency-Replayed"))
	require.Equal(t, "metaso", gjson.Get(replay.Body.String(), "data.line").String(), "the original receipt, not today's line")
	require.EqualValues(t, 1, gjson.Get(replay.Body.String(), "data.version").Int())
	require.EqualValues(t, 2, gjson.Get(f.do(http.MethodGet, "", nil).Body.String(), "data.version").Int(), "a replay changes nothing")

	mismatch := f.put("h3-line-replay-1", putBody("compshare", 0))
	require.Equal(t, http.StatusConflict, mismatch.Code, mismatch.Body.String())
	require.Equal(t, "idempotency_payload_mismatch", gjson.Get(mismatch.Body.String(), "message").String())
	t.Logf("409 idempotency_payload_mismatch body: %s", mismatch.Body.String())

	// 只带其中一个头也行。
	onlyX := f.do(http.MethodPut, putBody("compshare", 2), map[string]string{"X-Idempotency-Key": "h3-line-only-x-1"})
	require.Equal(t, http.StatusOK, onlyX.Code, onlyX.Body.String())
	onlyPlain := f.do(http.MethodPut, putBody("metaso", 3), map[string]string{"Idempotency-Key": "h3-line-only-plain-1"})
	require.Equal(t, http.StatusOK, onlyPlain.Code, onlyPlain.Body.String())
}

// 一次被拒绝的请求，同键重放得到同样的拒绝，不是「重试退避」。
func TestH3LineARejectedRequestReplaysTheSameRejection(t *testing.T) {
	f := newH3LineFixture(t)
	require.Equal(t, http.StatusOK, f.put("h3-line-conflict-0", putBody("metaso", 0)).Code)

	first := f.put("h3-line-conflict-1", putBody("compshare", 0))
	second := f.put("h3-line-conflict-1", putBody("compshare", 0))

	require.Equal(t, http.StatusConflict, first.Code, first.Body.String())
	require.Equal(t, http.StatusConflict, second.Code, second.Body.String())
	require.Equal(t, "h3_line_version_conflict", gjson.Get(second.Body.String(), "message").String())
	require.Equal(t, gjson.Get(first.Body.String(), "data.version").Int(), gjson.Get(second.Body.String(), "data.version").Int())
}

// 版本冲突：409 h3_line_version_conflict，体内带当前完整状态；设置值不变。
func TestH3LineVersionConflictCarriesTheCurrentState(t *testing.T) {
	f := newH3LineFixture(t)
	require.Equal(t, http.StatusOK, f.put("h3-line-vc-0", putBody("metaso", 0)).Code)

	recorder := f.put("h3-line-vc-1", putBody("compshare", 0))

	require.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())
	body := recorder.Body.String()
	require.EqualValues(t, 409, gjson.Get(body, "code").Int())
	require.Equal(t, "h3_line_version_conflict", gjson.Get(body, "message").String())
	require.Equal(t, "H3_LINE_VERSION_CONFLICT", gjson.Get(body, "reason").String())
	require.Equal(t, "metaso", gjson.Get(body, "data.line").String(), "the refreshed state, so the card can show what happened")
	require.EqualValues(t, 1, gjson.Get(body, "data.version").Int())
	require.Equal(t, "metaso", gjson.Get(f.repo.values[service.SettingKeyH3LinePolicy], "line").String(), "nothing was written")
	t.Logf("409 h3_line_version_conflict body: %s", body)
}

// 不允许切到没有可用账号的线路：409 h3_line_no_account，原线路不变。auto 不受此限。
func TestH3LineCannotSwitchToALineWithoutAServingAccount(t *testing.T) {
	f := newH3LineFixture(t)
	require.Equal(t, http.StatusOK, f.put("h3-line-na-0", putBody("compshare", 0)).Code)
	f.accounts.mu.Lock()
	f.accounts.accounts[1] = h3LineAccount(28, "https://metaso.cn", 1, service.CompShareH3Model, "MiniMax-H3-paused")
	f.accounts.mu.Unlock()

	recorder := f.put("h3-line-na-1", putBody("metaso", 1))

	require.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())
	body := recorder.Body.String()
	require.Equal(t, "h3_line_no_account", gjson.Get(body, "message").String())
	require.Equal(t, "compshare", gjson.Get(body, "data.line").String(), "the original line stays")
	require.False(t, gjson.Get(body, "data.lines.1.serving").Bool())
	require.EqualValues(t, 1, gjson.Get(body, "data.lines.1.accounts.total").Int())
	require.EqualValues(t, 0, gjson.Get(body, "data.lines.1.accounts.schedulable").Int())
	require.EqualValues(t, 1, gjson.Get(body, "data.lines.1.accounts.paused").Int())
	require.EqualValues(t, 1, gjson.Get(f.repo.values[service.SettingKeyH3LinePolicy], "version").Int())
	t.Logf("409 h3_line_no_account body: %s", body)

	// 账号暂停（不可调度）同样算没有可用账号。
	f.accounts.mu.Lock()
	f.accounts.accounts[1] = h3LineAccount(28, "https://metaso.cn", 1, service.CompShareH3Model, service.H3LineMetasoModel)
	f.accounts.accounts[1].Schedulable = false
	f.accounts.mu.Unlock()
	require.Equal(t, "h3_line_no_account", gjson.Get(f.put("h3-line-na-2", putBody("metaso", 1)).Body.String(), "message").String())

	// auto 不指定线路：任何时候都能切回去。
	require.Equal(t, http.StatusOK, f.put("h3-line-na-3", putBody("auto", 1)).Code)
}

func TestH3LineRejectsInvalidRequests(t *testing.T) {
	f := newH3LineFixture(t)
	operator := `"operator":{"id":"u1","name":"李四"}`
	for _, tc := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"unknown line", `{"line":"other","expected_version":0,` + operator + `}`, http.StatusBadRequest, "h3_line_invalid"},
		{"empty line", `{"line":"","expected_version":0,` + operator + `}`, http.StatusBadRequest, "h3_line_invalid"},
		{"missing line", `{"expected_version":0,` + operator + `}`, http.StatusBadRequest, "h3_line_invalid"},
		{"missing expected_version", `{"line":"metaso",` + operator + `}`, http.StatusBadRequest, "h3_line_invalid"},
		{"negative expected_version", `{"line":"metaso","expected_version":-1,` + operator + `}`, http.StatusBadRequest, "h3_line_invalid"},
		{"not json", `not json`, http.StatusBadRequest, "h3_line_invalid"},
		{"reason too long", `{"line":"metaso","expected_version":0,"reason":"` + strings.Repeat("长", 201) + `",` + operator + `}`, http.StatusBadRequest, "h3_line_invalid"},
		{"missing operator", `{"line":"metaso","expected_version":0}`, http.StatusUnprocessableEntity, "h3_line_operator_required"},
		{"blank operator", `{"line":"metaso","expected_version":0,"operator":{"id":" ","name":""}}`, http.StatusUnprocessableEntity, "h3_line_operator_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := f.put("h3-line-invalid-"+strings.ReplaceAll(tc.name, " ", "-"), tc.body)
			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			require.Equal(t, tc.code, gjson.Get(recorder.Body.String(), "message").String())
			require.EqualValues(t, tc.status, gjson.Get(recorder.Body.String(), "code").Int())
			if tc.name == "unknown line" {
				t.Logf("400 h3_line_invalid body: %s", recorder.Body.String())
			}
		})
	}
	require.Empty(t, f.repo.values, "rejected requests write nothing")

	for _, key := range []string{"", "short", strings.Repeat("k", 181), "has space in it"} {
		recorder := f.do(http.MethodPut, putBody("metaso", 0), map[string]string{"X-Idempotency-Key": key})
		require.Equal(t, http.StatusBadRequest, recorder.Code, "key %q: %s", key, recorder.Body.String())
		require.Equal(t, "idempotency_key_invalid", gjson.Get(recorder.Body.String(), "message").String(), key)
	}
	// 129 到 180 个字符的键可以用：超过协调器上限的先取摘要，不同的长键仍然不同。
	longKey := strings.Repeat("a", 150)
	require.Equal(t, http.StatusOK, f.put(longKey, putBody("metaso", 0)).Code)
	require.Equal(t, "idempotency_payload_mismatch", gjson.Get(f.put(longKey, putBody("compshare", 0)).Body.String(), "message").String())
	require.Equal(t, "h3_line_version_conflict", gjson.Get(f.put(strings.Repeat("a", 149)+"b", putBody("compshare", 0)).Body.String(), "message").String(), "a different long key is a different request")
}

// 两个人同时改：只有一个成功，另一个得到版本冲突。
func TestH3LineTwoConcurrentEditsOnlyOneSucceeds(t *testing.T) {
	for round := 0; round < 20; round++ {
		f := newH3LineFixture(t)
		start := make(chan struct{})
		var wg sync.WaitGroup
		statuses := make([]int, 2)
		codes := make([]string, 2)
		for i, line := range []string{"metaso", "compshare"} {
			wg.Add(1)
			go func(i int, line string) {
				defer wg.Done()
				<-start
				recorder := f.put(fmt.Sprintf("h3-line-race-%d-%d", round, i), putBody(line, 0))
				statuses[i], codes[i] = recorder.Code, gjson.Get(recorder.Body.String(), "message").String()
			}(i, line)
		}
		close(start)
		wg.Wait()

		ok, conflict := 0, 0
		for i := range statuses {
			switch {
			case statuses[i] == http.StatusOK:
				ok++
			case statuses[i] == http.StatusConflict && codes[i] == "h3_line_version_conflict":
				conflict++
			}
		}
		require.Equal(t, 1, ok, "round %d: %v %v", round, statuses, codes)
		require.Equal(t, 1, conflict, "round %d: %v %v", round, statuses, codes)
		require.EqualValues(t, 1, gjson.Get(f.repo.values[service.SettingKeyH3LinePolicy], "version").Int())
	}
}

// 损坏的策略值按 auto 处理，仍能在它的基础上切换（版本从 0 起）。
func TestH3LineACorruptedPolicyValueIsAutoAndCanBeReplaced(t *testing.T) {
	f := newH3LineFixture(t)
	f.repo.values[service.SettingKeyH3LinePolicy] = `{"line":"nowhere","version":`

	state := f.do(http.MethodGet, "", nil)
	require.Equal(t, "auto", gjson.Get(state.Body.String(), "data.line").String())

	require.Equal(t, http.StatusOK, f.put("h3-line-corrupt-1", putBody("compshare", 0)).Code)
	require.Equal(t, "compshare", gjson.Get(f.repo.values[service.SettingKeyH3LinePolicy], "line").String())
}
