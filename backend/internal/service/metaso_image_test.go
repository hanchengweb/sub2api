package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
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
	task              MetasoMediaTask
	due               time.Time
	orphanDays        []string
	released          int
	readErr           error
	lockErr           error
	trackErr          error
	releaseErr        error
	terminalUpdateErr error
	updateDeadline    time.Time
	pruned            int
}

func (m *metasoImagePollStore) TrackMetasoMediaTask(ctx context.Context, task *MetasoMediaTask, due time.Time, _ time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if task.ReadyToDequeue() && m.trackErr == nil {
		if m.releaseErr != nil || m.terminalUpdateErr != nil {
			return false, errors.Join(m.releaseErr, m.terminalUpdateErr)
		}
		created := m.task.Key == ""
		m.task, m.due = *task, time.Time{}
		m.released++
		return created, nil
	}
	if m.trackErr != nil || m.task.Key != "" {
		return false, m.trackErr
	}
	m.task, m.due = *task, due
	return true, nil
}
func (m *metasoImagePollStore) DueMetasoMediaTasks(_ context.Context, now time.Time, _ int64) ([]string, error) {
	if m.task.Key != "" && !m.due.IsZero() && !m.due.After(now) {
		return []string{m.task.Key}, nil
	}
	return nil, nil
}
func (m *metasoImagePollStore) GetMetasoImageSubmission(ctx context.Context, key string) (*MetasoMediaTask, error) {
	if m.task.SubmissionKey != key {
		return nil, nil
	}
	return m.GetMetasoMediaTask(ctx, m.task.Key)
}

func (m *metasoImagePollStore) LockMetasoMedia(context.Context, string, string, time.Duration) (bool, error) {
	return m.lockErr == nil, m.lockErr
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
func (m *metasoImagePollStore) UpdateMetasoMediaTask(ctx context.Context, task *MetasoMediaTask, due time.Time, _ time.Duration, orphanDay string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.updateDeadline, _ = ctx.Deadline()
	m.task = *task
	m.due = due
	if orphanDay != "" {
		m.orphanDays = append(m.orphanDays, orphanDay)
	}
	return int64(len(m.orphanDays)), nil
}
func (m *metasoImagePollStore) ReleaseMetasoMediaLease(context.Context, MetasoMediaLease) error {
	if m.releaseErr != nil {
		return m.releaseErr
	}
	m.released++
	return nil
}

type metasoImageDurableFixture struct {
	metasoImagePollBilling
	task        *MetasoMediaTask
	pending     bool
	paid        bool
	billingErr  error
	checkDebit  func(context.Context) error
	completeErr error
	commits     int
}

func (m *metasoImageDurableFixture) SaveMetasoImageReceipt(_ context.Context, task *MetasoMediaTask, _ time.Duration) (*MetasoMediaTask, error) {
	copy := *task
	m.task, m.pending = &copy, true
	return m.task, nil
}
func (m *metasoImageDurableFixture) GetMetasoImageReceipt(_ context.Context, taskKey, submissionKey string) (*MetasoMediaTask, error) {
	if m.task != nil && (m.task.Key == taskKey || (submissionKey != "" && m.task.SubmissionKey == submissionKey)) {
		return m.task, nil
	}
	return nil, nil
}
func (m *metasoImageDurableFixture) PendingMetasoImageReceipts(context.Context, int) ([]*MetasoMediaTask, error) {
	if m.pending {
		return []*MetasoMediaTask{m.task}, nil
	}
	return nil, nil
}
func (m *metasoImageDurableFixture) MarkMetasoImageReceiptSynced(context.Context, *MetasoMediaTask) error {
	m.pending = false
	return nil
}
func (m *metasoImageDurableFixture) CompleteMetasoImage(ctx context.Context, task *MetasoMediaTask, out MetasoImageTaskResponse, _ time.Duration) (*MetasoMediaTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.completeErr != nil {
		return nil, m.completeErr
	}
	paid, err := m.MetasoImageBillingApplied(ctx, task.RequestID, task.APIKeyID)
	if err != nil {
		return nil, err
	}
	if !paid {
		return nil, ErrMediaQuotaConflict
	}
	copy := *task
	copy.Completed, copy.PendingCompletion, copy.Settled = &out, nil, true
	m.task, m.pending = &copy, true
	m.commits++
	return m.task, nil
}

func (m *metasoImageDurableFixture) MetasoImageBillingApplied(ctx context.Context, _ string, _ int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if m.checkDebit != nil {
		if err := m.checkDebit(ctx); err != nil {
			return false, err
		}
	}
	return m.billingErr == nil && m.paid, m.billingErr
}

func TestMetasoImageReceiptRecoveryAfterRedisTrackFailure(t *testing.T) {
	for _, via := range []string{"original submission", "background reconciliation"} {
		t.Run(via, func(t *testing.T) {
			ctx := context.Background()
			store := &metasoImagePollStore{trackErr: errors.New("fixture redis write failure")}
			ledger := &metasoImageDurableFixture{}
			gateway := &OpenAIGatewayService{cache: store, accountRepo: metasoImagePollAccount{}, usageBillingRepo: ledger}
			task := &MetasoMediaTask{
				Key: OpenAIImageTaskSessionHash("123", 1, 2), TaskID: "123", AccountID: 5, UserID: 1, APIKeyID: 2,
				CreatedAt: time.Now(), RequestID: "vendor-request", SubmissionKey: "fixture-submission", BillingPending: true,
			}
			require.ErrorIs(t, gateway.registerMetasoImageReceipt(ctx, task), store.trackErr)
			require.Empty(t, store.task.Key)
			require.True(t, ledger.pending)
			store.trackErr = nil
			if via == "original submission" {
				c, _ := gin.CreateTestContext(nil)
				c.Request, _ = http.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
				key := &APIKey{UserID: task.UserID, ID: task.APIKeyID}
				account, out, err := gateway.RecoverMetasoImageSubmission(c, ctx, key, &OpenAIImagesRequest{}, task.SubmissionKey, "")
				require.NoError(t, err)
				require.Equal(t, task.AccountID, account.ID)
				require.Equal(t, task.TaskID, out.ResponseID)
				require.Equal(t, task.RequestID, out.RequestID)
			} else {
				gateway.reconcileMetasoMedia(ctx)
			}
			require.Equal(t, *task, store.task)
			require.Equal(t, task.CreatedAt.Add(metasoMediaPollInterval), store.due)
			require.False(t, ledger.pending)
		})
	}
}

func TestMetasoImageCompletedLedgerWinsAfterRedisCleanupFailure(t *testing.T) {
	for _, fault := range []string{"release", "update"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			key := OpenAIImageTaskSessionHash("123", 1, 2)
			store := &metasoImagePollStore{task: MetasoMediaTask{Key: key, TaskID: "123", AccountID: 5, UserID: 1, APIKeyID: 2,
				CreatedAt: time.Now().Add(-metasoImageWait - time.Minute), RequestID: "fixture-billing-request"}}
			ledger := &metasoImageDurableFixture{task: &store.task, paid: true}
			upstream := &httpUpstreamStub{resp: &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"task":{"id":"123","status":"succeeded","content":{"url":"https://files.metaso.cn/image?expires=1&signature=x"}}}`))}}
			gateway := &OpenAIGatewayService{cache: store, accountRepo: metasoImagePollAccount{}, usageBillingRepo: ledger, httpUpstream: upstream}
			if fault == "release" {
				store.releaseErr = errors.New("fixture redis release failure")
			} else {
				store.terminalUpdateErr = errors.New("fixture redis update failure")
			}
			out, err := gateway.pollMetasoMedia(ctx, key, false)
			require.NoError(t, err)
			require.Equal(t, "completed", out.Status)
			require.True(t, ledger.pending)
			require.Nil(t, store.task.Completed)
			store.lockErr = errors.New("fixture redis lock failure")
			again, err := gateway.pollMetasoMedia(ctx, key, false)
			require.NoError(t, err)
			require.Equal(t, out, again)
			require.True(t, ledger.pending)
			store.lockErr = nil
			store.releaseErr, store.terminalUpdateErr = nil, nil
			// A provider outage would now trigger timeout handling if the
			// polling path ignored the committed PostgreSQL result.
			gateway.accountRepo = metasoImagePollAccount{err: errors.New("fixture provider unavailable")}
			again, err = gateway.pollMetasoMedia(ctx, key, false)
			require.NoError(t, err)
			require.Equal(t, out, again)
			require.Equal(t, &out, store.task.Completed)
			require.Zero(t, ledger.refunds)
			require.Equal(t, 1, ledger.commits)
			require.True(t, store.due.IsZero())
			require.False(t, ledger.pending)
		})
	}
}

func TestMetasoImageDeferredCompletionMovesQueue(t *testing.T) {
	for _, paid := range []bool{false, true} {
		name := "cached receipt lacks a committed debit"
		if paid {
			name = "completion transaction temporarily fails"
		}
		t.Run(name, func(t *testing.T) {
			key := OpenAIImageTaskSessionHash("123", 1, 2)
			now := time.Now()
			store := &metasoImagePollStore{task: MetasoMediaTask{Key: key, TaskID: "123", RequestID: "original", AccountID: 5,
				UserID: 1, APIKeyID: 2, CreatedAt: now.Add(-time.Minute)}, due: now}
			transient := errors.New("fixture transaction unavailable")
			ledger := &metasoImageDurableFixture{task: &store.task, paid: paid, completeErr: transient}
			upstream := &httpUpstreamStub{resp: &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"task":{"id":"123","status":"succeeded","content":{"url":"https://files.metaso.cn/image?expires=1&signature=x"}}}`))}}
			gateway := &OpenAIGatewayService{cache: store, accountRepo: metasoImagePollAccount{}, usageBillingRepo: ledger, httpUpstream: upstream}
			out, err := gateway.pollMetasoMedia(context.Background(), key, true)
			if paid {
				require.ErrorIs(t, err, transient)
			} else {
				require.NoError(t, err)
				require.Equal(t, "running", out.Status)
				require.Empty(t, out.Data)
			}
			require.False(t, store.due.Before(now.Add(metasoMediaPollInterval)))
			require.Zero(t, ledger.refunds)
			require.Zero(t, ledger.commits)
		})
	}
}

func TestMetasoImageBillingReadFailureKeepsSuccessfulOutputPastTimeout(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	key := OpenAIImageTaskSessionHash("123", 1, 2)
	accepted := MetasoMediaTask{Key: key, TaskID: "123", RequestID: "fixture-billing-request", AccountID: 5,
		UserID: 1, APIKeyID: 2, CreatedAt: now.Add(-metasoImageWait - time.Minute)}
	store := &metasoImagePollStore{task: accepted, due: now}
	transient := errors.New("fixture billing read unavailable")
	ledger := &metasoImageDurableFixture{task: &accepted, paid: true, billingErr: transient}
	const signedURL = "https://files.metaso.cn/image?expires=1&signature=x"
	upstream := &httpUpstreamStub{resp: &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
		`{"task":{"id":"123","status":"succeeded","content":{"url":"` + signedURL + `"}}}`))}}
	gateway := &OpenAIGatewayService{cache: store, accountRepo: metasoImagePollAccount{}, usageBillingRepo: ledger, httpUpstream: upstream}

	out, err := gateway.pollMetasoMedia(ctx, key, false)
	require.ErrorIs(t, err, transient)
	require.Empty(t, out)
	require.False(t, store.due.Before(now.Add(metasoMediaPollInterval)))
	require.Nil(t, store.task.Failed)
	require.False(t, store.task.RefundPending)
	require.False(t, store.task.Settled)
	require.NotNil(t, store.task.PendingCompletion)
	require.Equal(t, "completed", store.task.PendingCompletion.Status)
	require.Equal(t, []metasoImageResult{{URL: signedURL}}, store.task.PendingCompletion.Data)
	require.Zero(t, ledger.refunds)
	require.Zero(t, ledger.commits)

	// Reconciliation must use the saved result even if a fresh supplier query would fail.
	ledger.billingErr = nil
	gateway.accountRepo = metasoImagePollAccount{err: errors.New("fixture provider unavailable")}
	out, err = gateway.pollMetasoMedia(ctx, key, true)
	require.NoError(t, err)
	require.Equal(t, "completed", out.Status)
	require.Equal(t, []metasoImageResult{{URL: signedURL}}, out.Data)
	require.Nil(t, store.task.PendingCompletion)
	require.True(t, store.due.IsZero())
	again, err := gateway.pollMetasoMedia(ctx, key, false)
	require.NoError(t, err)
	require.Equal(t, out, again)
	require.Equal(t, 1, ledger.commits)
	require.Zero(t, ledger.refunds)
}

func TestMetasoImageSavesSuccessfulOutputBeforeBillingFailure(t *testing.T) {
	secondReadErr := errors.New("fixture billing read inside completion transaction unavailable")
	for _, test := range []struct {
		name        string
		expireFirst bool
		wantErr     error
	}{
		{name: "first check exhausts its deadline", expireFirst: true, wantErr: context.DeadlineExceeded},
		{name: "second check inside transaction fails", wantErr: secondReadErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				key := OpenAIImageTaskSessionHash("123", 1, 2)
				accepted := MetasoMediaTask{Key: key, TaskID: "123", RequestID: "original", AccountID: 5,
					UserID: 1, APIKeyID: 2, CreatedAt: now.Add(-metasoImageWait - time.Minute)}
				store := &metasoImagePollStore{task: accepted, due: now}
				ledger := &metasoImageDurableFixture{task: &accepted, paid: true}
				const signedURL = "https://files.metaso.cn/image?expires=1&signature=x"
				checks := 0
				ledger.checkDebit = func(ctx context.Context) error {
					checks++
					require.NotNil(t, store.task.PendingCompletion)
					require.Equal(t, []metasoImageResult{{URL: signedURL}}, store.task.PendingCompletion.Data)
					require.False(t, store.due.Before(now.Add(metasoMediaPollInterval)))
					debitDeadline, ok := ctx.Deadline()
					require.True(t, ok)
					require.False(t, store.updateDeadline.IsZero())
					require.True(t, store.updateDeadline.Before(debitDeadline))
					if test.expireFirst {
						<-ctx.Done()
						return ctx.Err()
					}
					if checks == 2 {
						return secondReadErr
					}
					return nil
				}
				upstream := &httpUpstreamStub{resp: &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"task":{"id":"123","status":"succeeded","content":{"url":"` + signedURL + `"}}}`))}}
				gateway := &OpenAIGatewayService{cache: store, accountRepo: metasoImagePollAccount{}, usageBillingRepo: ledger, httpUpstream: upstream}

				out, err := gateway.pollMetasoMedia(t.Context(), key, false)
				require.ErrorIs(t, err, test.wantErr)
				require.Empty(t, out)
				require.NotNil(t, store.task.PendingCompletion)
				require.Nil(t, store.task.Failed)
				require.False(t, store.task.RefundPending)
				require.False(t, store.task.Settled)
				require.Zero(t, ledger.commits)
				require.Zero(t, ledger.refunds)
				if test.expireFirst {
					require.Equal(t, 1, checks)
					require.Equal(t, 15*time.Second, time.Since(now))
				} else {
					require.Equal(t, 2, checks)
				}

				ledger.checkDebit = nil
				gateway.accountRepo = metasoImagePollAccount{err: errors.New("fixture provider unavailable")}
				out, err = gateway.pollMetasoMedia(t.Context(), key, true)
				require.NoError(t, err)
				require.Equal(t, "completed", out.Status)
				require.Equal(t, []metasoImageResult{{URL: signedURL}}, out.Data)
				require.Nil(t, store.task.PendingCompletion)
				require.True(t, store.due.IsZero())
				again, err := gateway.pollMetasoMedia(t.Context(), key, false)
				require.NoError(t, err)
				require.Equal(t, out, again)
				require.Equal(t, 1, ledger.commits)
				require.Zero(t, ledger.refunds)
			})
		})
	}
}

func TestMetasoImageSimpleModeForwardGuard(t *testing.T) {
	gateway := &OpenAIGatewayService{cfg: &config.Config{RunMode: config.RunModeSimple}}
	out, err := gateway.forwardMetasoImage(context.Background(), nil, nil, nil, nil, nil)
	require.Nil(t, out)
	var failure *MetasoImageFailure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "image_billing_mode_unavailable", failure.Code)
	err = gateway.RecordUsage(context.Background(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{MetasoImageTask: true}})
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "image_billing_mode_unavailable", failure.Code)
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
