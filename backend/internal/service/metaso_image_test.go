package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMetasoImageRequestTranslation(t *testing.T) {
	raw := []byte(`{
		"model":"MiniMax-H3-Image", "prompt":"纸船 <Picture 1>", "size":"16:9",
		"resolution":"2k", "output_format":"jpg", "n":5, "quality":"high",
		"watermark":true, "background":"transparent", "callback_url":"https://example.test/callback",
		"image_urls":["https://example.test/a.jpg"], "reference_images":[{"image_url":"mm_file://123"}]
	}`)
	body, tier, err := buildMetasoImageBody(raw)
	require.NoError(t, err)
	require.Equal(t, "2K", tier)
	require.JSONEq(t, `{"model":"MiniMax-H3-Image","prompt":"纸船 <Picture 1>","size":"2720x1536","output_format":"jpeg","images":[{"image_url":"https://example.test/a.jpg"},{"image_url":"mm_file://123"}]}`, string(body))
	for _, input := range []string{
		`{"prompt":"   "}`,
		`{"prompt":"` + strings.Repeat("字", 2001) + `"}`,
		`{"prompt":"p","reference_images":["a","b","c","d"]}`,
		`{"prompt":"p","output_format":"gif"}`,
		`{"prompt":"p","image_urls":[false]}`,
	} {
		_, _, err := buildMetasoImageBody([]byte(input))
		require.Error(t, err, input)
	}
	_, _, err = buildMetasoImageBody([]byte(`{"prompt":"` + strings.Repeat("字", 2000) + `"}`))
	require.NoError(t, err)
}

type metasoImagePollStore struct {
	GatewayCache
	MetasoMediaStore
	task       MetasoMediaTask
	due        time.Time
	orphanDays []string
	released   int
	readErr    error
	pruned     int
}

func (m *metasoImagePollStore) LockMetasoMedia(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (m *metasoImagePollStore) UnlockMetasoMedia(context.Context, string, string) error { return nil }
func (m *metasoImagePollStore) GetMetasoMediaTask(context.Context, string) (*MetasoMediaTask, error) {
	if m.readErr != nil {
		return nil, m.readErr
	}
	if m.task.Key == "" {
		return nil, nil
	}
	task := m.task
	return &task, nil
}
func (m *metasoImagePollStore) PruneMissingMetasoMediaTask(context.Context, string) error {
	m.pruned++
	return nil
}
func (m *metasoImagePollStore) UpdateMetasoMediaTask(_ context.Context, task *MetasoMediaTask, due time.Time, _ time.Duration, orphanDay string) (int64, error) {
	m.task = *task
	m.due = due
	if orphanDay != "" {
		m.orphanDays = append(m.orphanDays, orphanDay)
	}
	return int64(len(m.orphanDays)), nil
}
func (m *metasoImagePollStore) ReleaseMetasoMediaLease(context.Context, MetasoMediaLease) error {
	m.released++
	return nil
}

type metasoImagePollAccount struct {
	AccountRepository
	err error
}

func (m metasoImagePollAccount) GetByID(_ context.Context, id int64) (*Account, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &Account{ID: id, Platform: PlatformGrok, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": "https://metaso.cn", "api_key": "fixture-key"}}, nil
}

type metasoImagePollBilling struct {
	UsageBillingRepository
	refunds int
	quota   *metasoImagePollQuota
}

func (m *metasoImagePollBilling) RefundMetasoImageCharge(ctx context.Context, task *MetasoMediaTask) (bool, error) {
	if m.quota != nil && task.QuotaRequestID != "" {
		if err := m.quota.Settle(ctx, task.UserID, task.QuotaRequestID, task.TaskID, 0, "provider_failure"); err != nil {
			return false, err
		}
	}
	m.refunds++
	return true, nil
}

type metasoImagePollQuota struct {
	OrganizationMediaQuotaRepository
	settlements []int64
}

func (m *metasoImagePollQuota) Settle(_ context.Context, _ int64, _, _ string, units int64, _ string) error {
	m.settlements = append(m.settlements, units)
	return nil
}

func TestMetasoImageTimeoutRechecksLateSuccess(t *testing.T) {
	store := &metasoImagePollStore{task: MetasoMediaTask{
		Key: "fixture", TaskID: "123", AccountID: 5, UserID: 1, APIKeyID: 2,
		CreatedAt: time.Now().Add(-metasoImageWait - time.Minute), QuotaRequestID: "media-fixture",
	}}
	quota := &metasoImagePollQuota{}
	billing := &metasoImagePollBilling{quota: quota}
	upstream := &httpUpstreamStub{}
	respond := func(body string) {
		upstream.resp = &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	}
	gateway := &OpenAIGatewayService{cache: store, metasoMediaQuota: quota, accountRepo: metasoImagePollAccount{}, usageBillingRepo: billing, httpUpstream: upstream}
	respond(`{"task":{"id":"123","status":"running"}}`)
	ctx := context.Background()
	now := time.Now()
	timedOut, err := gateway.pollMetasoMedia(ctx, "fixture", false)
	require.NoError(t, err)
	require.Equal(t, "image_wait_expired", timedOut.Error.Code)
	require.Equal(t, []int64{0}, quota.settlements)
	require.Equal(t, 1, billing.refunds)
	require.Zero(t, store.released, "still-running task retains the upstream slot")
	require.True(t, !store.due.Before(now.Add(metasoMediaRecheckDelay)))
	respond(`{"task":{"id":"123","status":"succeeded","content":{"url":"https://files.metaso.cn/image?expires=1&signature=x"}}}`)
	out, err := gateway.pollMetasoMedia(ctx, "fixture", true)
	require.NoError(t, err)
	require.Equal(t, "failed", out.Status)
	require.Equal(t, []string{time.Now().UTC().Format(time.DateOnly)}, store.orphanDays)
	require.Equal(t, []int64{0}, quota.settlements)
	require.Equal(t, 1, billing.refunds)
	require.Equal(t, 1, store.released)
	require.True(t, store.due.IsZero())
	_, err = gateway.pollMetasoMedia(ctx, "fixture", true)
	require.NoError(t, err)
	require.Len(t, store.orphanDays, 1)
}

func TestMetasoImageReadErrorsPreserveReceiptAndDeadlines(t *testing.T) {
	ctx := context.Background()
	temporary := errors.New("temporary storage outage")
	billing := &metasoImagePollBilling{}
	store := &metasoImagePollStore{
		task:    MetasoMediaTask{Key: "fixture", TaskID: "123", CreatedAt: time.Now().Add(-metasoImageWait - time.Minute)},
		readErr: temporary,
	}
	gateway := &OpenAIGatewayService{cache: store, accountRepo: metasoImagePollAccount{err: temporary}, usageBillingRepo: billing}
	_, err := gateway.pollMetasoMedia(ctx, "fixture", true)
	require.ErrorIs(t, err, temporary)
	require.Zero(t, store.pruned)
	require.Equal(t, "123", store.task.TaskID)
	require.Zero(t, billing.refunds)
	store.readErr = nil
	out, err := gateway.pollMetasoMedia(ctx, "fixture", true)
	require.NoError(t, err)
	require.Equal(t, "image_wait_expired", out.Error.Code)
	require.Equal(t, 1, billing.refunds)
	require.Zero(t, store.released)
	store.task.CreatedAt = time.Now().Add(-25 * time.Hour)
	out, err = gateway.pollMetasoMedia(ctx, "fixture", true)
	require.NoError(t, err)
	require.Equal(t, "failed", out.Status)
	require.Equal(t, 1, store.released)
	require.True(t, store.due.IsZero())
	require.Equal(t, 1, billing.refunds)
	store.task = MetasoMediaTask{}
	_, err = gateway.pollMetasoMedia(ctx, "missing", true)
	require.Error(t, err)
	require.Equal(t, 1, store.pruned)
}

func TestMetasoImageResolution(t *testing.T) {
	for _, tc := range []struct{ size, resolution, want, tier string }{
		{"", "", "1024x1024", "1K"},
		{"16:9", "1k", "1376x768", "1K"},
		{"16:9", "2K", "2720x1536", "2K"},
		{"21:9", "2K", "3136x1344", "2K"},
		{"1024x1024", "1k", "1024x1024", "1K"},
		{"1184x896", "1k", "1184x896", "1K"},
		{"2560x1440", "2k", "2560x1440", "2K"},
		{"1:3", "2k", "1184x3552", "2K"},
		{"16:9", "4k", "", ""},
		{"5472x3072", "", "", ""},
		{"4096x4096", "", "", ""},
		{"4096x1024", "2k", "", ""},
		{"65536x65536", "", "", ""},
		{"64x64", "", "", ""},
		{"2048x2048", "1k", "", ""},
	} {
		t.Run(tc.size+"/"+tc.resolution, func(t *testing.T) {
			got, tier, err := metasoImageSize(tc.size, tc.resolution)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.tier, tier)
		})
	}
	for _, presets := range metasoImageSizes {
		for i, size := range presets {
			_, _, err := metasoImageSize(size, []string{"1k", "2k"}[i])
			require.NoError(t, err, size)
		}
	}
}

func TestMetasoImageIdempotencyIsTenantScoped(t *testing.T) {
	a := &User{ID: 1, OrganizationID: "organization-a"}
	b := &User{ID: 1, OrganizationID: "organization-b"}
	id := "media-550e8400-e29b-41d4-a716-446655440012"
	key := metasoImageIdempotencyKey(a, 7, 3, id)
	require.Equal(t, uuid.Version(5), uuid.MustParse(key).Version())
	require.Equal(t, key, metasoImageIdempotencyKey(a, 7, 3, id))
	require.NotEqual(t, key, metasoImageIdempotencyKey(b, 7, 3, id))
	require.NotEqual(t, key, metasoImageIdempotencyKey(a, 7, 4, id))
	require.NotEqual(t, key, metasoImageIdempotencyKey(a, 8, 3, id))
	random := metasoImageIdempotencyKey(a, 7, 3, "")
	require.Equal(t, uuid.Version(4), uuid.MustParse(random).Version())
	require.NotEqual(t, random, metasoImageIdempotencyKey(a, 7, 3, ""))
}

func TestMetasoImageFailureAndSignedURL(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{402, `{"type":"error","error":{"code":"image_trial_exhausted","message":"metaso upstream detail"}}`, "insufficient_balance"},
		{429, `{"type":"error","error":{"code":"image_concurrency_limit"}}`, "rate_limit_error"},
		{422, `{"error":{"message":"metaso content error (1026)"}}`, "content_rejected"},
		{200, `{"base_resp":{"status_code":1026,"status_message":"metaso raw message"}}`, "content_rejected"},
		{503, `{"task":{"status":"running"}}`, "image_generation_failed"},
		{200, `{"task":{"id":"test-123","status":"failed","error_message":"秘塔图片生成触发内容安全审核"}}`, "content_rejected"},
	} {
		got := metasoImageFailed("test-123", metasoImageFailure(tc.status, []byte(tc.body)))
		require.Equal(t, "failed", got.Status)
		require.Equal(t, tc.code, got.Error.Code)
		body := string(marshalMetasoImageTask(got))
		require.NotContains(t, body, "metaso")
		require.NotContains(t, body, "秘塔")
		require.True(t, OpenAIImageTaskFailed([]byte(body)))
	}
	for _, tc := range []struct {
		status int
		body   string
	}{
		{503, `{"task":{"id":"123","status":"failed"}}`},
		{429, `{"error":{"code":"image_concurrency_limit"}}`},
		{200, `{"base_resp":{"status_code":1026}}`},
		{200, `{"task":{"id":"456","status":"failed"}}`},
		{200, `{"task":{"status":"failed"}}`},
		{200, `{"task":{"id":"123","status":"succeeded","content":{"url":"https://example.test/file"}}}`},
	} {
		got, terminal := normalizeMetasoImageQuery("123", tc.status, []byte(tc.body))
		require.False(t, terminal)
		require.Equal(t, "running", got.Status)
	}
	failed, terminal := normalizeMetasoImageQuery("123", 200, []byte(`{"task":{"id":"123","status":"failed","error_message":"内容安全审核"}}`))
	require.True(t, terminal)
	require.Equal(t, "content_rejected", failed.Error.Code)
	for _, raw := range []string{
		"https://metaso.cn/file?expires=1&signature=x",
		"https://files.metaso.cn/file?expires=1&signature=x",
	} {
		body := []byte(`{"task":{"id":"123","status":"succeeded","content":{"url":"` + raw + `"},"enhanced_prompt":"Boat"}}`)
		got, terminal := normalizeMetasoImageQuery("123", http.StatusOK, body)
		require.True(t, terminal)
		require.Equal(t, "completed", got.Status)
		require.Equal(t, raw, got.Data[0].URL)
		require.Equal(t, "Boat", got.Data[0].RevisedPrompt)
	}
	for _, raw := range []string{
		"http://files.metaso.cn/file?expires=1&signature=x",
		"https://files.metaso.cn.example.test/file?expires=1&signature=x",
		"https://files.metaso.cn@127.0.0.1/file?expires=1&signature=x",
		"https://fake@files.metaso.cn/file?expires=1&signature=x",
		"https://files.metaso.cn:8443/file?expires=1&signature=x",
		"https://files.metaso.cn/file?expires=1",
		"//files.metaso.cn/file?expires=1&signature=x",
	} {
		require.False(t, validMetasoImageURL(raw))
	}
}
