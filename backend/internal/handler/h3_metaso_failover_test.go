//go:build unit

package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// 两家 H3 上游的替身：记录每一次到达的请求（主机、路径、幂等键、请求体），
// 并按主机与调用序号返回脚本化的响应。没有脚本时创建任务返回成功。
type h3Hit struct {
	Host, Path, Method, IdempotencyKey, Authorization string
	Body                                              []byte
}

type h3StandIn struct {
	mu      sync.Mutex
	hits    []h3Hit
	creates map[string]int
	// create 按主机与该主机上第几次创建（从 1 起）返回状态码、响应体或传输错误。
	create func(host string, n int) (int, string, error)
	// status 按任务号返回查询响应。
	status func(host, taskID string) (int, string)
	// doStatus 若设置，接管全部 GET：可以阻塞到请求被取消、返回传输错误或脚本化响应。
	// 它在锁外执行，所以挂起的查询不会卡住其他请求，也不会卡住 hits 的读取。
	doStatus func(req *http.Request) (*http.Response, error)
}

func (u *h3StandIn) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if req.Method == http.MethodGet && u.doStatus != nil {
		u.mu.Lock()
		u.hits = append(u.hits, h3Hit{Host: req.URL.Host, Path: req.URL.Path, Method: req.Method, Authorization: req.Header.Get("Authorization")})
		hook := u.doStatus
		u.mu.Unlock()
		return hook(req)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	u.hits = append(u.hits, h3Hit{Host: req.URL.Host, Path: req.URL.Path, Method: req.Method, IdempotencyKey: req.Header.Get("Idempotency-Key"), Authorization: req.Header.Get("Authorization"), Body: body})
	respond := func(status int, text string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(text))}, nil
	}
	if req.Method == http.MethodPost {
		if u.creates == nil {
			u.creates = map[string]int{}
		}
		u.creates[req.URL.Host]++
		if u.create != nil {
			status, text, err := u.create(req.URL.Host, u.creates[req.URL.Host])
			if err != nil {
				return nil, err
			}
			return respond(status, text)
		}
		return respond(200, `{"task_id":"task-`+strings.ReplaceAll(req.URL.Host, ".", "-")+`"}`)
	}
	if u.status != nil {
		status, text := u.status(req.URL.Host, req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:])
		return respond(status, text)
	}
	return respond(404, `{}`)
}

func (u *h3StandIn) DoWithTLS(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error) {
	return nil, errors.New("unexpected TLS fingerprint request")
}

func (u *h3StandIn) snapshot() []h3Hit {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]h3Hit(nil), u.hits...)
}

func (u *h3StandIn) hostPaths() []string {
	var out []string
	for _, hit := range u.snapshot() {
		out = append(out, hit.Method+" "+hit.Host+hit.Path)
	}
	return out
}

// 内存版计费回执库：与真实仓库一样按请求号或任务号查回执，结算时按冻结价格计算退款。
type h3ReceiptRepo struct {
	service.UsageBillingRepository
	mu      sync.Mutex
	snaps   map[string]*service.CompShareH3Snapshot
	order   []string
	status  map[string]string
	refunds map[string]float64
	tasks   map[string]string
	// createdAt 覆盖回执的提交时间（缺省为零值），用来模拟「提交已过去多久」。
	createdAt     map[string]time.Time
	imageCharges  map[string]*service.MediaTaskChargeCommand
	imageRefunds  int
	imageApplyErr error
	imageQuota    *mediaQuotaStub
}

func newH3ReceiptRepo() *h3ReceiptRepo {
	return &h3ReceiptRepo{snaps: map[string]*service.CompShareH3Snapshot{}, status: map[string]string{}, refunds: map[string]float64{}, tasks: map[string]string{}, createdAt: map[string]time.Time{}, imageCharges: map[string]*service.MediaTaskChargeCommand{}}
}

func (r *h3ReceiptRepo) Apply(_ context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cmd.CompShareH3 != nil {
		copied := *cmd.CompShareH3
		if _, exists := r.snaps[copied.RequestID]; !exists {
			r.snaps[copied.RequestID] = &copied
			r.order = append(r.order, copied.RequestID)
		}
	}
	if cmd.MetasoImageCharge != nil {
		if r.imageApplyErr != nil {
			return nil, r.imageApplyErr
		}
		r.imageCharges[cmd.MetasoImageCharge.TaskKey] = cmd.MetasoImageCharge
	}
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

func (r *h3ReceiptRepo) RefundMetasoImageCharge(ctx context.Context, task *service.MetasoMediaTask) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.imageQuota != nil && task.QuotaRequestID != "" {
		if err := r.imageQuota.Settle(ctx, task.UserID, task.QuotaRequestID, task.TaskID, 0, "provider_failure"); err != nil {
			return false, err
		}
	}
	key := service.OpenAIImageTaskChargeHash(task.TaskID, task.UserID, task.APIKeyID)
	if _, ok := r.imageCharges[key]; !ok {
		return false, nil
	}
	delete(r.imageCharges, key)
	r.imageRefunds++
	return true, nil
}

func (r *h3ReceiptRepo) GetCompShareH3(_ context.Context, id string, user, key int64) (*service.CompShareH3Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, requestID := range r.order {
		snap := r.snaps[requestID]
		if (requestID == id || r.tasks[requestID] == id) && snap.UserID == user && snap.APIKeyID == key {
			copied := *snap
			copied.TaskID = r.tasks[requestID]
			copied.Dispatched = snap.Dispatched
			copied.Settled = r.status[requestID] != ""
			copied.TerminalStatus = r.status[requestID]
			copied.CreatedAt = r.createdAt[requestID]
			return &copied, nil
		}
	}
	return nil, nil
}

func (r *h3ReceiptRepo) ClaimCompShareH3(_ context.Context, id string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := r.snaps[id]
	if snap == nil || snap.Dispatched || r.status[id] != "" {
		return false, nil
	}
	snap.Dispatched = true
	return true, nil
}

func (r *h3ReceiptRepo) BindCompShareH3(_ context.Context, id, task string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tasks[id] = task
	return nil
}

func (r *h3ReceiptRepo) SettleCompShareH3(_ context.Context, id string, _, _ int64, status, res string, seconds float64) (float64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := r.snaps[id]
	if r.status[id] != "" {
		return 0, nil
	}
	amount, err := service.CompShareH3SettlementAmount(snap, status, res, seconds)
	if err != nil {
		return 0, err
	}
	r.status[id] = status
	r.refunds[id] = snap.Credits - amount
	return snap.Credits - amount, nil
}

func (r *h3ReceiptRepo) receipts() []*service.CompShareH3Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*service.CompShareH3Snapshot, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.snaps[id])
	}
	return out
}

type h3Users struct{ service.UserRepository }

func (h3Users) GetByID(_ context.Context, id int64) (*service.User, error) {
	return &service.User{ID: id, Status: service.StatusActive, Balance: 100000}, nil
}

type h3UsageLogs struct{ service.UsageLogRepository }

// h3UsageLogSink 让线路测试读到写进用量表的那一行；没人设置时什么都不做。测试不并行，用完要清掉。
var h3UsageLogSink func(*service.UsageLog)

func (h3UsageLogs) Create(_ context.Context, l *service.UsageLog) (bool, error) {
	if h3UsageLogSink != nil {
		h3UsageLogSink(l)
	}
	return true, nil
}

type h3Fixture struct {
	router   *gin.Engine
	upstream *h3StandIn
	receipts *h3ReceiptRepo
	accounts *grokCredentialHandlerRepo
	cleanup  func()
	redis    *redis.Client
	// cfg 与网关共用同一份配置，测试可以在发请求前调整（例如压低上游响应体上限）。
	cfg *config.Config
	// 证据：每个请求结束时写进运维错误记录的上游事件，以及结构化日志（slog 与 zap）的全部输出。
	evidence *h3Evidence
	// 请求用的密钥（测试可改它的所有者角色）、网关处理器与网关服务。
	apiKey   *service.APIKey
	handler  *OpenAIGatewayHandler
	gateway  *service.OpenAIGatewayService
	settings *service.SettingService
}

type h3Evidence struct {
	mu     sync.Mutex
	events []service.OpsUpstreamErrorEvent
	slog   bytes.Buffer
	zap    *observer.ObservedLogs
}

func (e *h3Evidence) opsEvents() []service.OpsUpstreamErrorEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]service.OpsUpstreamErrorEvent(nil), e.events...)
}

// allText 把日志与运维事件拼成一段文字，供「不得出现密钥和提示词」类断言使用。
func (e *h3Evidence) allText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var b strings.Builder
	b.WriteString(e.slog.String())
	for _, entry := range e.zap.All() {
		b.WriteString(entry.Message)
		for k, v := range entry.ContextMap() {
			fmt.Fprintf(&b, " %s=%v", k, v)
		}
		b.WriteString("\n")
	}
	for _, ev := range e.events {
		fmt.Fprintf(&b, "%+v\n", ev)
	}
	return b.String()
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

const h3MetasoAccountID, h3CompShareAccountID = int64(951), int64(952)

func newH3Fixture(t *testing.T, metasoPriority, compSharePriority int) *h3Fixture {
	t.Helper()
	return newH3FixtureWithSettings(t, metasoPriority, compSharePriority, nil)
}

// newH3FixtureWithSettings 与 newH3Fixture 相同，另把设置服务接进网关（线路策略从 settings 读）。
func newH3FixtureWithSettings(t *testing.T, metasoPriority, compSharePriority int, settings *service.SettingService) *h3Fixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(904)
	account := func(id int64, name, baseURL string, priority int) service.Account {
		return service.Account{
			ID: id, Name: name, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: priority, GroupIDs: []int64{groupID},
			Credentials: map[string]any{"base_url": baseURL, "api_key": "fixture-" + name, "model_mapping": map[string]any{service.CompShareH3Model: service.CompShareH3Model}},
		}
	}
	accounts := &grokCredentialHandlerRepo{accounts: []service.Account{
		account(h3MetasoAccountID, "metaso", "https://metaso.cn", metasoPriority),
		account(h3CompShareAccountID, "compshare", "https://cp.compshare.cn", compSharePriority),
	}, missingOnGet: map[int64]bool{}}
	upstream := &h3StandIn{}
	receipts := newH3ReceiptRepo()
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Gateway.MaxAccountSwitches = 3
	billingCache := service.NewBillingCacheService(nil, h3Users{}, nil, nil, nil, nil, cfg, nil)
	redisClient := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	gateway := service.NewOpenAIGatewayService(
		accounts, h3UsageLogs{}, receipts, nil, nil, nil, repository.NewGatewayCache(redisClient), cfg, nil, nil,
		service.NewBillingService(cfg, nil), nil, billingCache, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, settings, nil,
	)
	cache := &concurrencyCacheMock{
		acquireUserSlotFn:    func(context.Context, int64, int, string) (bool, error) { return true, nil },
		acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil },
	}
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billingCache, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	prices := map[string]float64{service.VideoBillingResolution480P: 5.9, service.VideoBillingResolution768P: 11.79, service.VideoBillingResolution1080P: 22.4, service.VideoBillingResolution2K: 23.58, service.VideoBillingResolution4K: 25.93}
	apiKey := &service.APIKey{
		ID: 905, UserID: 903, GroupID: &groupID, Key: "sk-fixture",
		User:  &service.User{ID: 903, Status: service.StatusActive, Balance: 100000},
		Group: &service.Group{ID: groupID, Platform: service.PlatformGrok, Status: service.StatusActive, RateMultiplier: 1, AllowImageGeneration: true, VideoModelPrices: map[string]map[string]float64{service.CompShareH3Model: prices}},
	}
	evidence := &h3Evidence{}
	core, observed := observer.New(zap.DebugLevel)
	evidence.zap = observed
	previousSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{mu: &evidence.mu, w: &evidence.slog}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
		c.Request = c.Request.WithContext(logger.IntoContext(c.Request.Context(), zap.New(core)))
		c.Next()
		if raw, ok := c.Get(service.OpsUpstreamErrorsKey); ok {
			if events, ok := raw.([]*service.OpsUpstreamErrorEvent); ok {
				evidence.mu.Lock()
				for _, ev := range events {
					evidence.events = append(evidence.events, *ev)
				}
				evidence.mu.Unlock()
			}
		}
	})
	router.POST("/openai/v1/videos/generations", h.GrokVideoGeneration)
	router.GET("/openai/v1/videos/:request_id", h.GrokVideoStatus)
	router.GET("/openai/v1/videos/:request_id/content", h.GrokVideoContent)
	return &h3Fixture{router: router, upstream: upstream, receipts: receipts, accounts: accounts, evidence: evidence, cfg: cfg, apiKey: apiKey, handler: h, gateway: gateway, settings: settings, redis: redisClient, cleanup: func() {
		slog.SetDefault(previousSlog)
		billingCache.Stop()
	}}
}

func (f *h3Fixture) post(key, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/videos/generations", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	f.router.ServeHTTP(recorder, req)
	return recorder
}

func (f *h3Fixture) get(id string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/openai/v1/videos/"+id, nil))
	return recorder
}

func (f *h3Fixture) download(id string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/openai/v1/videos/"+id+"/content", nil))
	return recorder
}

const h3TextBody = `{"model":"MiniMax-H3","prompt":"waves at dawn","resolution":"768p","duration":4,"ratio":"16:9"}`

// 成功：同级别优先级里数值小的先用，请求按秘塔协议翻译，付费开关显式关闭。
func TestH3MetasoPreferredWhenCheaperAndTranslatesProtocol(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()

	recorder := f.post("job-1", h3TextBody)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths(), "request must reach the Metaso stand-in only")
	hit := f.upstream.snapshot()[0]
	require.Equal(t, "Bearer fixture-metaso", hit.Authorization)
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Equal(t, hit.IdempotencyKey, receipts[0].RequestID)
	require.Equal(t, h3MetasoAccountID, receipts[0].AccountID)
	require.Equal(t, "metaso", receipts[0].Vendor)
	body := hit.Body
	require.Equal(t, "768P", gjson.GetBytes(body, "resolution").String())
	require.Equal(t, "16:9", gjson.GetBytes(body, "ratio").String())
	require.Equal(t, int64(4), gjson.GetBytes(body, "duration").Int())
	require.False(t, gjson.GetBytes(body, "context_ir_enabled").Bool())
	require.True(t, gjson.GetBytes(body, "context_ir_enabled").Exists())
	require.False(t, gjson.GetBytes(body, "fast_mode").Bool())
	require.True(t, gjson.GetBytes(body, "fast_mode").Exists())
	require.False(t, gjson.GetBytes(body, "aigc_watermark").Bool())
	require.True(t, gjson.GetBytes(body, "generate_audio").Bool())
	require.Equal(t, "task-metaso-cn", gjson.Get(recorder.Body.String(), "request_id").String())
}

func TestH3MetasoImageReferenceUsesFirstFrameRole(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()

	recorder := f.post("job-img", `{"model":"MiniMax-H3","prompt":"waves","resolution":"480p","duration":4,"ratio":"adaptive","image":"https://files.example.invalid/ref.jpg"}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths())
	body := f.upstream.snapshot()[0].Body
	require.Equal(t, "480p", gjson.GetBytes(body, "resolution").String())
	require.Equal(t, "image_url", gjson.GetBytes(body, "content.1.type").String())
	require.Equal(t, "first_frame", gjson.GetBytes(body, "content.1.role").String())
	require.Equal(t, "https://files.example.invalid/ref.jpg", gjson.GetBytes(body, "content.1.image_url.url").String())
}

// 凭据类拒单仍可在 auto 下接力，两家扣费口径一致。
func TestH3MetasoDefiniteRejectionFailsOverToCompShare(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		wantTempDown bool
	}{
		{"401 unauthorized", 401, true},
		{"403 forbidden", 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 1, 2)
			defer f.cleanup()
			f.upstream.create = func(host string, _ int) (int, string, error) {
				if host == "metaso.cn" {
					return tc.status, `{"type":"error","error":{"type":"x","message":"fixture"}}`, nil
				}
				return 200, `{"task_id":"task-compshare"}`, nil
			}

			recorder := f.post("job-2", h3TextBody)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation", "POST cp.compshare.cn/minimax/v2/video_generation"}, f.upstream.hostPaths())
			hits := f.upstream.snapshot()
			require.Equal(t, "Bearer fixture-compshare", hits[1].Authorization)
			require.Equal(t, "768P", gjson.GetBytes(hits[1].Body, "resolution").String())
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 2)
			require.Equal(t, h3MetasoAccountID, receipts[0].AccountID)
			require.Equal(t, h3CompShareAccountID, receipts[1].AccountID)
			require.NotEqual(t, receipts[0].RequestID, receipts[1].RequestID)
			require.Equal(t, "submission_failover", f.receipts.status[receipts[0].RequestID])
			require.InDelta(t, receipts[0].Credits, f.receipts.refunds[receipts[0].RequestID], 1e-9, "the failed-over reservation is refunded in full")
			require.Empty(t, f.receipts.status[receipts[1].RequestID], "the surviving reservation stays open until the task finishes")
			// 两条链的单价、倍率、总价必须一致：用户付的钱与走哪家无关。
			require.Equal(t, receipts[0].Prices, receipts[1].Prices)
			require.Equal(t, receipts[0].Multiplier, receipts[1].Multiplier)
			require.InDelta(t, receipts[0].Credits, receipts[1].Credits, 1e-9)
			require.InDelta(t, 11.79*4, receipts[1].Credits, 1e-9)
			if tc.wantTempDown {
				require.Equal(t, []int64{h3MetasoAccountID}, f.accounts.setTempIDs, "the existing account-exception mechanism parks the Metaso account")
			} else {
				require.Empty(t, f.accounts.setTempIDs)
				require.Empty(t, f.accounts.rateLimitedAccountIDs(), "a full concurrency quota must not rate-limit lookups for existing tasks")
			}

			// 同一幂等键重放：落在换手后的有效回执上，不再向任何上游发请求。
			before := len(f.upstream.snapshot())
			replay := f.post("job-2", h3TextBody)
			require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
			require.True(t, gjson.Get(replay.Body.String(), "idempotent_replay").Bool())
			require.Len(t, f.upstream.snapshot(), before)
		})
	}
}

func TestH3MetasoBillingAndRateRejectionsStopAuto(t *testing.T) {
	for _, tc := range []struct{ status, response int }{
		{http.StatusPaymentRequired, http.StatusServiceUnavailable},
		{http.StatusTooManyRequests, http.StatusTooManyRequests},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			f := newH3Fixture(t, 1, 2)
			defer f.cleanup()
			f.upstream.create = func(string, int) (int, string, error) {
				return tc.status, `{"type":"error","error":{"message":"metaso raw detail"}}`, nil
			}
			rec := f.post("job-refused", h3TextBody)
			require.Equal(t, tc.response, rec.Code, rec.Body.String())
			require.Equal(t, "failed", gjson.Get(rec.Body.String(), "status").String())
			require.NotContains(t, rec.Body.String(), "metaso")
			require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths())
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)
			f.requireRefundedInFull(t, receipts[0], "submission_rejected")
			f.post("job-refused", h3TextBody)
			require.Len(t, f.upstream.snapshot(), 1, "same original request remains final")
		})
	}
}

// 两家都明确拒绝：预留全部释放，用户拿到最后一家的拒绝。
func TestH3AllUpstreamsRejectReleasesEveryReservation(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "metaso.cn" {
			return 401, `{"type":"error","error":{"type":"unauthorized","message":"fixture"}}`, nil
		}
		return 429, `{"error":"fixture"}`, nil
	}

	recorder := f.post("job-3", h3TextBody)

	require.Equal(t, http.StatusTooManyRequests, recorder.Code, recorder.Body.String())
	require.Equal(t, "h3_upstream_busy", gjson.Get(recorder.Body.String(), "error.code").String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation", "POST cp.compshare.cn/minimax/v2/video_generation"}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 2)
	require.Equal(t, "submission_failover", f.receipts.status[receipts[0].RequestID])
	require.Equal(t, "submission_rejected", f.receipts.status[receipts[1].RequestID])
	for _, receipt := range receipts {
		require.InDelta(t, receipt.Credits, f.receipts.refunds[receipt.RequestID], 1e-9)
	}
}

// 只有秘塔一家且余额不足：把拒绝回给用户，并且不暴露是谁家的余额问题。
func TestH3SoleMetasoBalanceExhaustedIsAnUpstreamOutageNotAUserError(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	f.accounts.accounts = f.accounts.accounts[:1]
	f.upstream.create = func(string, int) (int, string, error) {
		return 402, `{"type":"error","error":{"type":"insufficient_balance_error","message":"balance of metaso account 13800000000 is low"}}`, nil
	}

	recorder := f.post("job-4", h3TextBody)

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	require.Equal(t, "h3_upstream_unavailable", gjson.Get(recorder.Body.String(), "error.code").String())
	require.NotContains(t, recorder.Body.String(), "13800000000")
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Equal(t, "submission_rejected", f.receipts.status[receipts[0].RequestID], "with nobody to take over the rejection is final")
}

// 内容审核拒绝（422）：同样的内容换一家也会被拒，不故障转移，整笔退回。
func TestH3MetasoModerationRejectionDoesNotFailOver(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	f.upstream.create = func(string, int) (int, string, error) {
		return 422, `{"type":"error","error":{"type":"unprocessable","code":1026,"message":"content rejected"}}`, nil
	}

	recorder := f.post("job-5", h3TextBody)

	require.Equal(t, http.StatusUnprocessableEntity, recorder.Code, recorder.Body.String())
	require.Equal(t, "h3_content_rejected", gjson.Get(recorder.Body.String(), "error.code").String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Equal(t, "submission_rejected", f.receipts.status[receipts[0].RequestID])
	require.InDelta(t, receipts[0].Credits, f.receipts.refunds[receipts[0].RequestID], 1e-9)
}

// 提交后超时：结果未知，绝不向另一家再提交；同一幂等键重放时只向原上游用同一个键核实。
func TestH3MetasoTimeoutNeverResubmitsAndReplayVerifiesWithSameKey(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	f.upstream.create = func(host string, n int) (int, string, error) {
		if n == 1 {
			return 0, "", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("i/o timeout")}
		}
		return 200, `{"task_id":"task-recovered"}`, nil
	}

	first := f.post("job-6", h3TextBody)

	require.Equal(t, http.StatusBadGateway, first.Code, first.Body.String())
	require.Equal(t, "h3_submission_unknown", gjson.Get(first.Body.String(), "error.code").String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths(), "an unknown outcome must not reach CompShare")
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Empty(t, f.receipts.status[receipts[0].RequestID], "the reservation stays held")

	replay := f.post("job-6", h3TextBody)

	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	hits := f.upstream.snapshot()
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation", "POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths())
	require.Equal(t, hits[0].IdempotencyKey, hits[1].IdempotencyKey, "verification must reuse the original idempotency key")
	require.Equal(t, hits[0].Body, hits[1].Body)
	require.Len(t, f.receipts.receipts(), 1, "verification must not reserve a second time")
	require.Equal(t, "task-recovered", f.receipts.tasks[receipts[0].RequestID])
}

// 提交时 5xx：不确定是否已建单，同样不换家；账号按既有机制短暂下线。
func TestH3MetasoServerErrorAfterSubmitIsUnknown(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	f.upstream.create = func(string, int) (int, string, error) {
		return 503, `{"type":"error","error":{"type":"server_error","message":"busy"}}`, nil
	}

	recorder := f.post("job-7", h3TextBody)

	require.Equal(t, http.StatusBadGateway, recorder.Code, recorder.Body.String())
	require.Equal(t, "h3_submission_unknown", gjson.Get(recorder.Body.String(), "error.code").String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation"}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Len(t, receipts, 1)
	require.Empty(t, f.receipts.status[receipts[0].RequestID])
	require.Equal(t, []int64{h3MetasoAccountID}, f.accounts.setTempIDs)
}

// 连接建立前失败（拨号失败）：请求没发出去，可以换另一家。
func TestH3MetasoDialFailureFailsOver(t *testing.T) {
	f := newH3Fixture(t, 1, 2)
	defer f.cleanup()
	f.upstream.create = func(host string, _ int) (int, string, error) {
		if host == "metaso.cn" {
			return 0, "", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}
		return 200, `{"task_id":"task-compshare"}`, nil
	}

	recorder := f.post("job-8", h3TextBody)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/video_generation", "POST cp.compshare.cn/minimax/v2/video_generation"}, f.upstream.hostPaths())
	receipts := f.receipts.receipts()
	require.Equal(t, "submission_failover", f.receipts.status[receipts[0].RequestID])
}

// 秘塔价格表覆盖不到的请求（超 15 秒）不进秘塔，直接走 CompShare，且不在秘塔上留下预留。
func TestH3RequestsMetasoCannotPriceStayOnCompShare(t *testing.T) {
	for name, body := range map[string]string{
		"over 15 seconds": `{"model":"MiniMax-H3","prompt":"waves","resolution":"768p","duration":20,"ratio":"16:9"}`,
		"4K":              `{"model":"MiniMax-H3","prompt":"waves","resolution":"4k","duration":4,"ratio":"16:9"}`,
		"text adaptive":   `{"model":"MiniMax-H3","prompt":"waves","resolution":"768p","duration":4,"ratio":"adaptive"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newH3Fixture(t, 1, 2)
			defer f.cleanup()

			recorder := f.post("job-9", body)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, []string{"POST cp.compshare.cn/minimax/v2/video_generation"}, f.upstream.hostPaths())
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)
			require.Equal(t, h3CompShareAccountID, receipts[0].AccountID)
			require.Empty(t, f.receipts.status[receipts[0].RequestID])
		})
	}
}

// 优先级是账号字段，调整无需发版：把 CompShare 调成更高优先级后，请求先走 CompShare。
func TestH3AccountPriorityDecidesFirstUpstream(t *testing.T) {
	f := newH3Fixture(t, 2, 1)
	defer f.cleanup()

	recorder := f.post("job-10", h3TextBody)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, []string{"POST cp.compshare.cn/minimax/v2/video_generation"}, f.upstream.hostPaths())
}

// 状态查询与恢复：任务绑定在原账号上，查询、失败退款、成功结算都走原上游；
// 即使该账号因余额不足被临时下线，已建任务仍能查询。
func TestH3MetasoLookupSettlesFailedAndSucceededTasksOnOriginalAccount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		task       string
		wantStatus string
		wantRefund func(credits float64) float64
	}{
		{"failed task refunds in full", `{"task":{"id":"task-metaso-cn","status":"failed","error":{"code":"1026","message":"fixture"}}}`, "failed", func(c float64) float64 { return c }},
		{"succeeded task settles actual seconds", `{"task":{"id":"task-metaso-cn","status":"succeeded","resolution":"768P","usage":{"output_seconds":4},"content":{"url":"https://files.metaso.cn/api/minimax/v2/video_generation/task-metaso-cn/content?expires=1&signature=x"}}}`, "succeeded", func(float64) float64 { return 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newH3Fixture(t, 1, 2)
			defer f.cleanup()
			require.Equal(t, http.StatusOK, f.post("job-11", h3TextBody).Code)
			f.upstream.status = func(host, taskID string) (int, string) { return 200, tc.task }
			receipts := f.receipts.receipts()
			require.Len(t, receipts, 1)
			// 模拟余额不足告警：账号被临时下线，但已建任务仍要能查。
			until := time.Now().Add(30 * time.Minute)
			f.accounts.accounts[0].TempUnschedulableUntil = &until
			f.accounts.accounts[0].TempUnschedulableReason = "grok payment required"

			recorder := f.get("task-metaso-cn")

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, "GET metaso.cn/api/minimax/v2/query/video_generation/task-metaso-cn", f.upstream.hostPaths()[1])
			require.Equal(t, tc.wantStatus, f.receipts.status[receipts[0].RequestID])
			require.InDelta(t, tc.wantRefund(receipts[0].Credits), f.receipts.refunds[receipts[0].RequestID], 1e-9)
			if tc.wantStatus == "succeeded" {
				require.Equal(t, "succeeded", gjson.Get(recorder.Body.String(), "status").String())
				require.Contains(t, gjson.Get(recorder.Body.String(), "video.url").String(), "/videos/task-metaso-cn/content")
				require.NotContains(t, recorder.Body.String(), "signature=")
			}
		})
	}
}
