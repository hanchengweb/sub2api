//go:build unit

package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMetasoImageAndVideoShareDispatchSlots(t *testing.T) {
	f, _ := newMetasoImageHandlerFixture(t)
	f.upstream.create = func(_ string, attempt int) (int, string, error) {
		return http.StatusOK, fmt.Sprintf(`{"task_id":"fixture-%d"}`, attempt), nil
	}
	for i := 0; i < 11; i++ {
		rec := f.post(uuid.NewString(), h3TextBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	rec := postMetasoImage(f)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.post(uuid.NewString(), h3TextBody)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	require.Len(t, f.upstream.hostPaths(), 12)
}

func newMetasoImageHandlerFixture(t *testing.T) (*h3Fixture, *mediaQuotaStub) {
	t.Helper()
	f := newH3Fixture(t, 10, 20)
	t.Cleanup(f.cleanup)
	f.accounts.accounts[0].Credentials["model_mapping"].(map[string]any)[service.MetasoImageModel] = service.MetasoImageModel
	// The other account also advertises the image model. It must never receive
	// a request for this provider's model, even when the selected line fails.
	f.accounts.accounts[1].Credentials["model_mapping"].(map[string]any)[service.MetasoImageModel] = service.MetasoImageModel
	f.apiKey.User.AccountType = "organization_service"
	f.apiKey.User.OrganizationID = "school-fixture"
	price := 2.5
	f.apiKey.Group.ImagePrice1K = &price
	quota := &mediaQuotaStub{enabled: true}
	f.receipts.imageQuota = quota
	f.handler.mediaQuota = quota
	f.gateway.StartMetasoMediaReconciliation(quota, nil)
	t.Cleanup(f.gateway.StopMetasoMediaReconciliation)
	f.router.POST("/v1/images/generations", f.handler.OrganizationMediaQuotaMiddleware(), f.handler.GrokImages)
	f.router.GET("/v1/images/generations/:task_id", f.handler.OrganizationMediaQuotaMiddleware(), f.handler.ImageGenerationTask)
	return f, quota
}

func postMetasoImage(f *h3Fixture) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(
		`{"model":"MiniMax-H3-Image","prompt":"纸船","size":"16:9","resolution":"1k","n":5,"callback_url":"https://example.test/callback"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Request-ID", "media-fixture-request")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func TestMetasoImageSimpleModeStopsBeforeDispatch(t *testing.T) {
	f, quota := newMetasoImageHandlerFixture(t)
	f.cfg.RunMode = config.RunModeSimple
	rec := postMetasoImage(f)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, "failed", gjson.Get(rec.Body.String(), "status").String())
	require.Equal(t, "image_billing_mode_unavailable", gjson.Get(rec.Body.String(), "error.code").String())
	require.Contains(t, gjson.Get(rec.Body.String(), "error.message").String(), "简易模式")
	require.Empty(t, f.upstream.snapshot())
	require.Empty(t, f.receipts.imageCharges)
	require.Equal(t, []int64{0}, quota.settlements)
	active, err := f.redis.ZCard(context.Background(), "h3_media:active").Result()
	require.NoError(t, err)
	require.Zero(t, active)
}

func TestMetasoImageSubmitRejectionsReleaseQuotaWithoutFailover(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		upstreamStatus, gatewayStatus int
		body, code                    string
	}{
		{"trial", 402, 402, `{"type":"error","error":{"code":"image_trial_exhausted","message":"metaso raw"}}`, "insufficient_balance"},
		{"concurrency", 429, 429, `{"error":{"code":"image_concurrency_limit"}}`, "rate_limit_error"},
		{"moderation", 422, 422, `{"error":{"code":"1026","message":"秘塔 raw"}}`, "content_rejected"},
		{"server", 503, 502, `{"error":{"message":"metaso raw"}}`, "image_generation_failed"},
		{"200 error envelope", 200, 402, `{"type":"error","error":{"http_code":"402","type":"insufficient_balance_error"}}`, "insufficient_balance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, quota := newMetasoImageHandlerFixture(t)
			f.upstream.create = func(string, int) (int, string, error) { return tc.upstreamStatus, tc.body, nil }
			rec := postMetasoImage(f)
			require.Equal(t, tc.gatewayStatus, rec.Code, rec.Body.String())
			require.Equal(t, "failed", gjson.Get(rec.Body.String(), "status").String())
			require.Equal(t, tc.code, gjson.Get(rec.Body.String(), "error.code").String())
			require.NotContains(t, rec.Body.String(), "metaso")
			require.NotContains(t, rec.Body.String(), "秘塔")
			require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/image_generation"}, f.upstream.hostPaths())
			require.Len(t, quota.claims, 1)
			require.EqualValues(t, 1, quota.claims[0].Units)
			require.Equal(t, []int64{0}, quota.settlements)
			require.Empty(t, f.receipts.imageCharges)
		})
	}
}

func TestMetasoImageQueryFailureRefundsOnlyOnce(t *testing.T) {
	f, quota := newMetasoImageHandlerFixture(t)
	f.upstream.create = func(string, int) (int, string, error) { return 200, `{"task_id":"image-123"}`, nil }
	f.upstream.status = func(_, _ string) (int, string) {
		return 500, `{"type":"error","error":{"message":"metaso raw"}}`
	}
	rec := postMetasoImage(f)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"id":"image-123","task_id":"image-123","status":"queued"}`, rec.Body.String())
	first := f.upstream.snapshot()[0]
	require.Equal(t, uuid.Version(5), uuid.MustParse(first.IdempotencyKey).Version())
	require.JSONEq(t, `{"model":"MiniMax-H3-Image","prompt":"纸船","size":"1376x768"}`, string(first.Body))
	require.Equal(t, []string{"image-123"}, quota.bindings)
	require.Len(t, f.receipts.imageCharges, 1)
	f.accounts.missingOnGet[h3MetasoAccountID] = true
	lookupUnavailable := httptest.NewRecorder()
	f.router.ServeHTTP(lookupUnavailable, httptest.NewRequest(http.MethodGet, "/v1/images/generations/image-123", nil))
	require.Equal(t, http.StatusOK, lookupUnavailable.Code, lookupUnavailable.Body.String())
	require.Equal(t, "running", gjson.Get(lookupUnavailable.Body.String(), "status").String())
	require.Len(t, f.upstream.snapshot(), 1)
	delete(f.accounts.missingOnGet, h3MetasoAccountID)
	lookup := httptest.NewRecorder()
	f.router.ServeHTTP(lookup, httptest.NewRequest(http.MethodGet, "/v1/images/generations/image-123", nil))
	require.Equal(t, "running", gjson.Get(lookup.Body.String(), "status").String())
	require.Empty(t, quota.settlements)
	require.Zero(t, f.receipts.imageRefunds)
	f.upstream.status = func(_, _ string) (int, string) {
		return 200, `{"task":{"id":"image-123","status":"failed","error_message":"metaso raw detail"}}`
	}
	for i := 0; i < 2; i++ {
		lookup := httptest.NewRecorder()
		f.router.ServeHTTP(lookup, httptest.NewRequest(http.MethodGet, "/v1/images/generations/image-123", nil))
		require.Equal(t, http.StatusOK, lookup.Code, lookup.Body.String())
		require.Equal(t, "failed", gjson.Get(lookup.Body.String(), "status").String())
		require.NotContains(t, lookup.Body.String(), "metaso")
	}
	require.Equal(t, 1, f.receipts.imageRefunds)
	require.Equal(t, []int64{0}, quota.settlements)
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/image_generation",
		"GET metaso.cn/api/minimax/v2/query/image_generation/image-123",
		"GET metaso.cn/api/minimax/v2/query/image_generation/image-123"}, f.upstream.hostPaths())
}

func TestMetasoImageRecoversPendingChargeWithoutSubmittingAgain(t *testing.T) {
	f, quota := newMetasoImageHandlerFixture(t)
	f.upstream.create = func(string, int) (int, string, error) { return 200, `{"task_id":"image-123"}`, nil }
	f.upstream.status = func(_, _ string) (int, string) {
		return 200, `{"task":{"id":"image-123","status":"succeeded","content":{"url":"https://files.metaso.cn/file?expires=1&signature=x"}}}`
	}
	f.receipts.imageApplyErr = errors.New("temporary billing outage")
	rec := postMetasoImage(f)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, "pending_billing", gjson.Get(rec.Body.String(), "status").String())
	require.Equal(t, "media-fixture-request", gjson.Get(rec.Body.String(), "request_id").String())
	require.Empty(t, f.receipts.imageCharges)
	require.Equal(t, []string{"image-123"}, quota.bindings)
	require.Empty(t, quota.settlements)
	lookup := httptest.NewRecorder()
	f.router.ServeHTTP(lookup, httptest.NewRequest(http.MethodGet, "/v1/images/generations/image-123", nil))
	require.Equal(t, "running", gjson.Get(lookup.Body.String(), "status").String())
	require.Empty(t, quota.settlements)
	quota.replay = &service.MediaQuotaReservation{TaskID: "image-123", Status: "submitted", Replay: true}
	f.receipts.imageApplyErr = nil
	rec = postMetasoImage(f)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"id":"image-123","task_id":"image-123","status":"queued"}`, rec.Body.String())
	require.Len(t, f.receipts.imageCharges, 1)
	lookup = httptest.NewRecorder()
	f.router.ServeHTTP(lookup, httptest.NewRequest(http.MethodGet, "/v1/images/generations/image-123", nil))
	require.Equal(t, "completed", gjson.Get(lookup.Body.String(), "status").String())
	require.Equal(t, []int64{1}, quota.settlements)
	require.Equal(t, []string{"POST metaso.cn/api/minimax/v2/image_generation",
		"GET metaso.cn/api/minimax/v2/query/image_generation/image-123",
		"GET metaso.cn/api/minimax/v2/query/image_generation/image-123"}, f.upstream.hostPaths())
}

func TestMetasoImageReplayEarlyErrorsPreserveOriginalReservation(t *testing.T) {
	f, quota := newMetasoImageHandlerFixture(t)
	f.upstream.create = func(string, int) (int, string, error) { return 200, `{"task_id":"image-123"}`, nil }
	f.upstream.status = func(_, _ string) (int, string) {
		return 200, `{"task":{"id":"image-123","status":"succeeded","content":{"url":"https://files.metaso.cn/file?expires=1&signature=x"}}}`
	}
	f.receipts.imageApplyErr = errors.New("fixture billing unavailable")
	rec := postMetasoImage(f)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	quota.replay = &service.MediaQuotaReservation{TaskID: "image-123", Status: "submitted", Replay: true}

	f.apiKey.Group.AllowImageGeneration = false
	rec = postMetasoImage(f)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	f.apiKey.Group.AllowImageGeneration = true

	f.cfg.Gateway.ImageConcurrency = config.ImageConcurrencyConfig{Enabled: true, MaxConcurrentRequests: 1,
		OverflowMode: config.ImageConcurrencyOverflowModeReject}
	release, ok := f.handler.imageLimiter.TryAcquire(true, 1)
	require.True(t, ok)
	rec = postMetasoImage(f)
	release()
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "图片生成请求过多，请稍后重试。")
	require.Empty(t, quota.settlements)

	f.receipts.imageApplyErr = nil
	rec = postMetasoImage(f)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	lookup := httptest.NewRecorder()
	f.router.ServeHTTP(lookup, httptest.NewRequest(http.MethodGet, "/v1/images/generations/image-123", nil))
	require.Equal(t, "completed", gjson.Get(lookup.Body.String(), "status").String())
	require.Equal(t, []int64{1}, quota.settlements)
	require.Len(t, f.upstream.snapshot(), 2)
}

func TestMetasoImagePreDispatchReceiptErrorsReleaseOnlyFreshReservation(t *testing.T) {
	for _, fault := range []string{"lock", "read"} {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replay=%t", fault, replay), func(t *testing.T) {
				f, quota := newMetasoImageHandlerFixture(t)
				if replay {
					quota.replay = &service.MediaQuotaReservation{Status: "reserved", Replay: true}
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
				c.Request.Header.Set("X-Client-Request-ID", "media-fixture-request")
				session := service.MetasoImageSession(f.apiKey, c)
				switch fault {
				case "lock":
					require.NoError(t, f.redis.Set(context.Background(), "h3_media:lock:image-submit:"+session, "held", time.Minute).Err())
				case "read":
					require.NoError(t, f.redis.Set(context.Background(), "h3_media:image_request:"+session, "missing-task-key", time.Minute).Err())
				}
				rec := postMetasoImage(f)
				require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
				require.Empty(t, f.upstream.snapshot())
				if replay {
					require.Empty(t, quota.settlements)
				} else {
					require.Equal(t, []int64{0}, quota.settlements)
				}
			})
		}
	}
}
