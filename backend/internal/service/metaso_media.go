package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	metasoMediaLimit        = 12
	metasoImageWait         = 15 * time.Minute
	metasoMediaRecheckDelay = 2 * time.Minute
	metasoMediaPollInterval = 30 * time.Second
	metasoMediaCacheTimeout = 3 * time.Second
	metasoMediaRetention    = 7 * 24 * time.Hour
)

type MetasoMediaLease struct {
	UID string
	ID  string
}

type MetasoMediaTask struct {
	Key            string
	TaskID         string
	AccountID      int64
	UserID         int64
	APIKeyID       int64
	GroupID        int64
	Lease          MetasoMediaLease
	CreatedAt      time.Time
	QuotaRequestID string
	SubmissionKey  string
	RequestID      string
	PayloadHash    string
	ImageTier      string
	BillingPending bool
	Video          bool
	Failed         *MetasoImageFailure
	RefundPending  bool
	Settled        bool
	Completed      *MetasoImageTaskResponse `json:",omitempty"`

	// This provider result has passed validation and is waiting for a billing check.
	PendingCompletion *MetasoImageTaskResponse `json:",omitempty"`
}

func (t *MetasoMediaTask) ReadyToDequeue() bool {
	return t.Settled && !t.RefundPending
}

var ErrMetasoImageAlreadyCompleted = errors.New("H3 image already completed")

type MetasoImageReceiptRepository interface {
	SaveMetasoImageReceipt(context.Context, *MetasoMediaTask, time.Duration) (*MetasoMediaTask, error)
	GetMetasoImageReceipt(ctx context.Context, taskKey, submissionKey string) (*MetasoMediaTask, error)
	PendingMetasoImageReceipts(context.Context, int) ([]*MetasoMediaTask, error)
	MarkMetasoImageReceiptSynced(context.Context, *MetasoMediaTask) error
	CompleteMetasoImage(context.Context, *MetasoMediaTask, MetasoImageTaskResponse, time.Duration) (*MetasoMediaTask, error)
}

func (s *OpenAIGatewayService) metasoImageReceipts() MetasoImageReceiptRepository {
	repo, _ := s.usageBillingRepo.(MetasoImageReceiptRepository)
	return repo
}

// MetasoMediaStore uses the gateway Redis so different API instances count the
// same upstream UID and resume delayed checks after a gateway restart.
type MetasoMediaStore interface {
	PinMetasoImageAccount(context.Context, int64, string, int64, time.Duration) (int64, error)
	AcquireMetasoMediaLease(context.Context, MetasoMediaLease, int, time.Time, time.Time) (bool, error)
	ReleaseMetasoMediaLease(context.Context, MetasoMediaLease) error
	TrackMetasoMediaTask(context.Context, *MetasoMediaTask, time.Time, time.Duration) (bool, error)
	GetMetasoMediaTask(context.Context, string) (*MetasoMediaTask, error)
	GetMetasoImageSubmission(context.Context, string) (*MetasoMediaTask, error)
	PruneMissingMetasoMediaTask(context.Context, string) error
	DueMetasoMediaTasks(context.Context, time.Time, int64) ([]string, error)
	UpdateMetasoMediaTask(context.Context, *MetasoMediaTask, time.Time, time.Duration, string) (int64, error)
	LockMetasoMedia(context.Context, string, string, time.Duration) (bool, error)
	UnlockMetasoMedia(context.Context, string, string) error
	GetMetasoBalance(context.Context, int64) (*MetasoBalance, error)
	CacheMetasoBalance(context.Context, int64, *MetasoBalance, time.Duration) error
}

func (s *OpenAIGatewayService) metasoMediaStore() MetasoMediaStore {
	if s == nil {
		return nil
	}
	store, _ := s.cache.(MetasoMediaStore)
	return store
}

func (s *OpenAIGatewayService) acquireMetasoMedia(ctx context.Context, a *Account) (MetasoMediaLease, error) {
	lease := MetasoMediaLease{UID: strings.TrimSpace(a.GetExtraString("metaso_uid")), ID: uuid.NewString()}
	store := s.metasoMediaStore()
	if store == nil {
		return lease, metasoImageFailure(0, nil)
	}
	now := time.Now()
	ok, err := store.AcquireMetasoMediaLease(ctx, lease, metasoMediaLimit, now, now.Add(30*time.Minute))
	if err != nil {
		return lease, metasoImageFailure(0, nil)
	}
	if !ok {
		return lease, metasoImageFailure(429, nil)
	}
	return lease, nil
}

func (s *OpenAIGatewayService) releaseMetasoMedia(ctx context.Context, lease MetasoMediaLease) {
	if err := s.metasoMediaStore().ReleaseMetasoMediaLease(ctx, lease); err != nil {
		slog.Warn("h3_media_slot_release_failed")
	}
}

func (s *OpenAIGatewayService) trackMetasoMedia(ctx context.Context, task *MetasoMediaTask) error {
	tracked, err := s.metasoMediaStore().TrackMetasoMediaTask(ctx, task, task.CreatedAt.Add(metasoMediaPollInterval), metasoMediaRetention)
	if err == nil && !tracked {
		// An idempotent create returned the original upstream task.
		s.releaseMetasoMedia(ctx, task.Lease)
	}
	return err
}

func (s *OpenAIGatewayService) StartMetasoMediaReconciliation(quota OrganizationMediaQuotaRepository, authCache APIKeyAuthCacheInvalidator) {
	if s.metasoMediaStore() == nil {
		return
	}
	s.metasoMediaQuota = quota
	s.metasoMediaAuthCache = authCache
	ctx, cancel := context.WithCancel(context.Background())
	s.stopMetasoMedia = cancel
	s.metasoMediaDone = make(chan struct{})
	go func() {
		defer close(s.metasoMediaDone)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.reconcileMetasoMedia(ctx)
			}
		}
	}()
}

func (s *OpenAIGatewayService) StopMetasoMediaReconciliation() {
	if s.stopMetasoMedia != nil {
		s.stopMetasoMedia()
		<-s.metasoMediaDone
	}
}

func (s *OpenAIGatewayService) reconcileMetasoMedia(ctx context.Context) {
	if repo := s.metasoImageReceipts(); repo != nil {
		syncCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		tasks, err := repo.PendingMetasoImageReceipts(syncCtx, 32)
		if err == nil {
			for _, task := range tasks {
				if syncCtx.Err() != nil {
					break
				}
				if err := s.syncMetasoImageReceipt(syncCtx, task); err != nil {
					slog.Warn("h3_image_receipt_sync_pending", "task_id", task.TaskID)
				}
			}
		} else if ctx.Err() == nil {
			slog.Warn("h3_image_receipt_queue_unavailable")
		}
		cancel()
	}
	keys, err := s.metasoMediaStore().DueMetasoMediaTasks(ctx, time.Now(), 32)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("h3_media_queue_unavailable")
		}
		return
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		_, _ = s.pollMetasoMedia(ctx, key, true)
	}
}

func (s *OpenAIGatewayService) syncMetasoImageReceipt(ctx context.Context, task *MetasoMediaTask) error {
	due := time.Time{}
	if !task.ReadyToDequeue() {
		due = task.CreatedAt.Add(metasoMediaPollInterval)
	}
	if _, err := s.metasoMediaStore().TrackMetasoMediaTask(ctx, task, due, metasoMediaRetention); err != nil {
		return err
	}
	if repo := s.metasoImageReceipts(); repo != nil {
		return repo.MarkMetasoImageReceiptSynced(ctx, task)
	}
	return nil
}

// LookupMetasoImageTask uses the authenticated receipt before loading account
// credentials. A temporary account read failure is a pending task, not a 404.
func (s *OpenAIGatewayService) LookupMetasoImageTask(ctx context.Context, groupID *int64, taskID string, userID, keyID int64) (*MetasoImageTaskResponse, int64, error) {
	store := s.metasoMediaStore()
	if store == nil {
		return nil, 0, nil
	}
	key := OpenAIImageTaskSessionHash(taskID, userID, keyID)
	task, err := store.GetMetasoMediaTask(ctx, key)
	if repo := s.metasoImageReceipts(); repo != nil && (err != nil || task == nil) {
		durable, durableErr := repo.GetMetasoImageReceipt(ctx, key, "")
		if durableErr != nil {
			return nil, 0, durableErr
		}
		if durable != nil {
			task, err = durable, nil
		}
	}
	if err != nil {
		return nil, 0, err
	}
	if task == nil || task.GroupID != derefGroupID(groupID) || task.UserID != userID || task.APIKeyID != keyID || task.Video {
		return nil, 0, nil
	}
	out, err := s.pollMetasoMedia(ctx, key, false)
	if err != nil && task.Completed != nil {
		return task.Completed, task.AccountID, nil
	}
	return &out, task.AccountID, err
}

func (s *OpenAIGatewayService) pollMetasoMedia(ctx context.Context, key string, background bool) (MetasoImageTaskResponse, error) {
	store := s.metasoMediaStore()
	if store == nil {
		return MetasoImageTaskResponse{}, errors.New("MiniMax H3 任务暂时无法查询。")
	}
	token := uuid.NewString()
	locked, lockErr := store.LockMetasoMedia(ctx, key, token, 45*time.Second)
	if locked {
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = store.UnlockMetasoMedia(unlockCtx, key, token)
		}()
	}
	task, readErr := store.GetMetasoMediaTask(ctx, key)
	if repo := s.metasoImageReceipts(); repo != nil && strings.HasPrefix(key, "openai-image-task:") {
		durable, err := repo.GetMetasoImageReceipt(ctx, key, "")
		if err != nil {
			return MetasoImageTaskResponse{}, err
		}
		if durable != nil && (durable.Completed != nil || (durable.Failed != nil && durable.ReadyToDequeue())) {
			if locked {
				s.syncSettledMetasoImage(ctx, durable)
			}
			if durable.Completed != nil {
				return *durable.Completed, nil
			}
			return metasoImageFailed(durable.TaskID, durable.Failed), nil
		}
		if locked && durable == nil && task != nil && !task.Video {
			if err := s.backfillMetasoImageReceipt(ctx, repo, task); err != nil {
				return MetasoImageTaskResponse{}, err
			}
		}
		if durable != nil && task == nil && locked {
			if err := s.syncMetasoImageReceipt(ctx, durable); err != nil {
				return MetasoImageTaskResponse{}, err
			}
			task, readErr = durable, nil
		}
	}
	if lockErr != nil {
		return MetasoImageTaskResponse{}, lockErr
	}
	if readErr != nil {
		return MetasoImageTaskResponse{}, readErr
	}
	if task == nil {
		if background && locked {
			_ = store.PruneMissingMetasoMediaTask(ctx, key)
		}
		return MetasoImageTaskResponse{}, errors.New("MiniMax H3 任务暂时无法查询。")
	}
	if locked && task.ReadyToDequeue() {
		// Clean up receipts queued by older gateways as well as restored ones.
		if err := s.syncMetasoImageReceipt(ctx, task); err != nil {
			return MetasoImageTaskResponse{}, err
		}
		if task.Completed != nil {
			return *task.Completed, nil
		}
	}
	if task.Failed != nil && !task.RefundPending && (!background || task.Settled) {
		return metasoImageFailed(task.TaskID, task.Failed), nil
	}
	if !locked {
		return newMetasoImageTaskResponse(task.TaskID, "running"), nil
	}
	now := time.Now()
	if task.RefundPending {
		if !task.Settled && now.Sub(task.CreatedAt) >= 24*time.Hour {
			if err := store.ReleaseMetasoMediaLease(ctx, task.Lease); err != nil {
				return MetasoImageTaskResponse{}, err
			}
		}
		return s.commitMetasoImageFailure(ctx, store, task, now)
	}
	if task.Failed != nil && now.Sub(task.CreatedAt) >= 24*time.Hour {
		return s.recheckMetasoImage(ctx, store, task, now, false, "")
	}
	var status int
	var raw []byte
	var queryErr error
	if task.PendingCompletion == nil {
		queryCtx, queryCancel := context.WithTimeout(ctx, 18*time.Second)
		var account *Account
		account, queryErr = s.accountRepo.GetByID(queryCtx, task.AccountID)
		if queryErr == nil {
			path := metasoImageQueryPath
			if task.Video {
				path = metasoVideoQueryPath
			}
			status, raw, queryErr = s.metasoMediaRequest(queryCtx, account, http.MethodGet, path+task.TaskID, "", nil)
		}
		queryCancel()
	}
	// Once the upstream has replied, finish the ledger transition even if the
	// polling client disconnected during the request.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	now = time.Now()
	next := now.Add(metasoMediaPollInterval)
	upstreamStatus := gjson.GetBytes(raw, "task.status").String()
	providerTerminal := queryErr == nil && !metasoImageBusinessError(status, raw) &&
		gjson.GetBytes(raw, "task.id").String() == task.TaskID &&
		(upstreamStatus == "succeeded" || upstreamStatus == "failed" || upstreamStatus == "cancelled" || upstreamStatus == "blocked")
	if task.Video {
		if providerTerminal || now.Sub(task.CreatedAt) >= metasoMediaRetention {
			next = time.Time{}
			if err := store.ReleaseMetasoMediaLease(ctx, task.Lease); err != nil {
				return MetasoImageTaskResponse{}, err
			}
		}
		_, err := store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, "")
		return MetasoImageTaskResponse{}, err
	}

	var out MetasoImageTaskResponse
	var terminal bool
	switch {
	case task.PendingCompletion != nil:
		out, terminal = *task.PendingCompletion, true
	case queryErr != nil:
		// A transport error leaves the provider outcome unknown.
		out = newMetasoImageTaskResponse(task.TaskID, "running")
	default:
		out, terminal = normalizeMetasoImageQuery(task.TaskID, status, raw)
	}
	if task.Settled {
		return out, nil
	}
	if task.Failed != nil {
		return s.recheckMetasoImage(ctx, store, task, now, providerTerminal, upstreamStatus)
	}
	repo := s.metasoImageReceipts()
	if out.Status == "completed" {
		// Save the verified result and next poll before either billing check can fail.
		task.PendingCompletion = &out
		cacheCtx, cacheCancel := context.WithTimeout(context.WithoutCancel(ctx), metasoMediaCacheTimeout)
		_, err := store.UpdateMetasoMediaTask(cacheCtx, task, next, metasoMediaRetention, "")
		cacheCancel()
		if err != nil {
			return MetasoImageTaskResponse{}, err
		}
		if task.BillingPending || repo != nil {
			applied, err := s.metasoImageBillingApplied(ctx, task)
			if err != nil {
				return MetasoImageTaskResponse{}, err
			}
			if applied {
				task.BillingPending = false
			} else {
				task.PendingCompletion = nil
				out = newMetasoImageTaskResponse(task.TaskID, "running")
				terminal = false
			}
		}
	}
	if !terminal && now.Sub(task.CreatedAt) >= metasoImageWait {
		out = metasoImageFailed(task.TaskID, &MetasoImageFailure{Code: "image_wait_expired",
			Message: "图片生成等待超时，已释放本次预留额度。"})
	}
	if out.Status == "failed" {
		task.Failed, task.RefundPending, task.Settled = out.Error, true, terminal
		if _, err := store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, ""); err != nil {
			return MetasoImageTaskResponse{}, err
		}
		return s.commitMetasoImageFailure(ctx, store, task, now)
	}
	if out.Status == "completed" {
		if repo != nil {
			completed, err := repo.CompleteMetasoImage(ctx, task, out, metasoMediaRetention)
			if err != nil {
				return MetasoImageTaskResponse{}, err
			}
			s.syncSettledMetasoImage(ctx, completed)
			return *completed.Completed, nil
		}
		if err := s.settleMetasoImage(ctx, task, out); err != nil {
			return MetasoImageTaskResponse{}, err
		}
		task.Settled, task.PendingCompletion = true, nil
		next = time.Time{}
		if err := store.ReleaseMetasoMediaLease(ctx, task.Lease); err != nil {
			return MetasoImageTaskResponse{}, err
		}
	}
	_, err := store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, "")
	return out, err
}

func (s *OpenAIGatewayService) syncSettledMetasoImage(ctx context.Context, task *MetasoMediaTask) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metasoMediaCacheTimeout)
	defer cancel()
	if err := s.syncMetasoImageReceipt(ctx, task); err != nil {
		slog.Warn("h3_image_terminal_sync_pending", "task_id", task.TaskID)
	}
}

func (s *OpenAIGatewayService) commitMetasoImageFailure(ctx context.Context, store MetasoMediaStore, task *MetasoMediaTask, now time.Time) (MetasoImageTaskResponse, error) {
	out := metasoImageFailed(task.TaskID, task.Failed)
	if err := s.settleMetasoImage(ctx, task, out); err != nil {
		if errors.Is(err, ErrMetasoImageAlreadyCompleted) {
			if repo := s.metasoImageReceipts(); repo != nil {
				durable, readErr := repo.GetMetasoImageReceipt(ctx, task.Key, "")
				if readErr != nil {
					_, _ = store.UpdateMetasoMediaTask(ctx, task, now.Add(metasoMediaPollInterval), metasoMediaRetention, "")
					return MetasoImageTaskResponse{}, readErr
				}
				if durable != nil && durable.Completed != nil {
					s.syncSettledMetasoImage(ctx, durable)
					return *durable.Completed, nil
				}
			}
			_, _ = store.UpdateMetasoMediaTask(ctx, task, now.Add(metasoMediaPollInterval), metasoMediaRetention, "")
			return MetasoImageTaskResponse{}, err
		}
		slog.Warn("h3_image_refund_pending", "task_id", task.TaskID, "account_id", task.AccountID)
		_, _ = store.UpdateMetasoMediaTask(ctx, task, now.Add(metasoMediaPollInterval), metasoMediaRetention, "")
		return MetasoImageTaskResponse{}, err
	}
	task.RefundPending = false
	task.BillingPending = false
	if task.ReadyToDequeue() {
		return out, s.syncMetasoImageReceipt(ctx, task)
	}
	_, err := store.UpdateMetasoMediaTask(ctx, task, now.Add(metasoMediaRecheckDelay), metasoMediaRetention, "")
	return out, err
}

func (s *OpenAIGatewayService) RecordMetasoImageUsage(ctx context.Context, input *OpenAIRecordUsageInput) (MetasoImageTaskResponse, error) {
	store := s.metasoMediaStore()
	taskID := input.Result.ResponseID
	key := OpenAIImageTaskSessionHash(taskID, input.User.ID, input.APIKey.ID)
	token := uuid.NewString()
	locked, err := store.LockMetasoMedia(ctx, key, token, 45*time.Second)
	if err != nil || !locked {
		return MetasoImageTaskResponse{}, errors.New("H3 image receipt is temporarily locked")
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = store.UnlockMetasoMedia(unlockCtx, key, token)
	}()
	task, err := store.GetMetasoMediaTask(ctx, key)
	if repo := s.metasoImageReceipts(); repo != nil {
		durable, readErr := repo.GetMetasoImageReceipt(ctx, key, "")
		if readErr != nil {
			return MetasoImageTaskResponse{}, readErr
		}
		if durable != nil && durable.Completed != nil {
			s.syncSettledMetasoImage(ctx, durable)
			return *durable.Completed, nil
		}
		if durable != nil && durable.Failed != nil {
			if durable.ReadyToDequeue() {
				s.syncSettledMetasoImage(ctx, durable)
			}
			return metasoImageFailed(taskID, durable.Failed), nil
		}
		if durable != nil && task == nil {
			if err := s.syncMetasoImageReceipt(ctx, durable); err != nil {
				return MetasoImageTaskResponse{}, err
			}
			task, err = durable, nil
		}
		if durable == nil && task != nil {
			if err := s.backfillMetasoImageReceipt(ctx, repo, task); err != nil {
				return MetasoImageTaskResponse{}, err
			}
		}
	}
	if task == nil || err != nil {
		return MetasoImageTaskResponse{}, errors.New("H3 image receipt is unavailable")
	}
	if task.Failed != nil {
		if task.RefundPending {
			return MetasoImageTaskResponse{}, errors.New("H3 image refund is pending")
		}
		return metasoImageFailed(taskID, task.Failed), nil
	}
	if task.QuotaRequestID != "" && s.metasoMediaQuota != nil {
		if err := s.metasoMediaQuota.Bind(ctx, task.UserID, task.QuotaRequestID, taskID); err != nil {
			return MetasoImageTaskResponse{}, err
		}
	}
	if task.BillingPending {
		applied, err := s.metasoImageBillingApplied(ctx, task)
		if err != nil {
			return MetasoImageTaskResponse{}, err
		}
		if !applied {
			if time.Since(task.CreatedAt) >= metasoImageWait {
				return MetasoImageTaskResponse{}, errors.New("H3 image billing deadline expired")
			}
			input.MetasoQuotaRequestID = task.QuotaRequestID
			if err := s.RecordUsage(ctx, input); err != nil {
				return MetasoImageTaskResponse{}, err
			}
		}
		task.BillingPending = false
		if _, err := store.UpdateMetasoMediaTask(ctx, task, time.Now().Add(metasoMediaPollInterval), metasoMediaRetention, ""); err != nil {
			return MetasoImageTaskResponse{}, err
		}
	}
	if err := s.BindOpenAIImageTaskAccount(ctx, input.APIKey.GroupID, taskID, input.User.ID, input.APIKey.ID, input.Account.ID); err != nil {
		return MetasoImageTaskResponse{}, err
	}
	return newMetasoImageTaskResponse(taskID, "queued"), nil
}

func (s *OpenAIGatewayService) backfillMetasoImageReceipt(ctx context.Context, repo MetasoImageReceiptRepository, task *MetasoMediaTask) error {
	accepted := *task
	if accepted.RefundPending {
		accepted.Failed, accepted.RefundPending, accepted.Settled = nil, false, false
	}
	_, err := repo.SaveMetasoImageReceipt(ctx, &accepted, metasoMediaRetention)
	return err
}

func (s *OpenAIGatewayService) metasoImageBillingApplied(ctx context.Context, task *MetasoMediaTask) (bool, error) {
	repo, ok := s.usageBillingRepo.(interface {
		MetasoImageBillingApplied(context.Context, string, int64) (bool, error)
	})
	if !ok || task.RequestID == "" {
		return false, nil
	}
	return repo.MetasoImageBillingApplied(ctx, task.RequestID, task.APIKeyID)
}

func (s *OpenAIGatewayService) settleMetasoImage(ctx context.Context, task *MetasoMediaTask, outcome MetasoImageTaskResponse) error {
	if outcome.Status == "failed" {
		return s.refundMetasoImageCharge(ctx, task)
	}
	if s.metasoMediaQuota != nil && task.QuotaRequestID != "" {
		return s.metasoMediaQuota.Settle(ctx, task.UserID, task.QuotaRequestID, task.TaskID, 1, "provider_output")
	}
	return nil
}

func (s *OpenAIGatewayService) refundMetasoImageCharge(ctx context.Context, task *MetasoMediaTask) error {
	repo, ok := s.usageBillingRepo.(interface {
		RefundMetasoImageCharge(context.Context, *MetasoMediaTask) (bool, error)
	})
	if !ok {
		return errors.New("H3 image refund repository unavailable")
	}
	_, err := repo.RefundMetasoImageCharge(ctx, task)
	if err != nil {
		return err
	}
	s.billingCacheService.invalidateMetasoImageUsage(ctx, task.UserID, task.GroupID, task.APIKeyID)
	if s.metasoMediaAuthCache != nil {
		s.metasoMediaAuthCache.InvalidateAuthCacheByUserID(ctx, task.UserID)
	}
	return nil
}

func (s *BillingCacheService) invalidateMetasoImageUsage(ctx context.Context, userID, groupID, apiKeyID int64) {
	if s == nil {
		return
	}
	_ = s.InvalidateUserBalance(ctx, userID)
	if groupID > 0 {
		_ = s.InvalidateSubscription(ctx, userID, groupID)
	}
	_ = s.InvalidateAPIKeyRateLimit(ctx, apiKeyID)
}

func (s *OpenAIGatewayService) recheckMetasoImage(ctx context.Context, store MetasoMediaStore, task *MetasoMediaTask, now time.Time, terminal bool, upstreamStatus string) (MetasoImageTaskResponse, error) {
	next := now.Add(metasoMediaRecheckDelay)
	day := ""
	if terminal || now.Sub(task.CreatedAt) >= 24*time.Hour {
		if err := store.ReleaseMetasoMediaLease(ctx, task.Lease); err != nil {
			return MetasoImageTaskResponse{}, err
		}
		task.Settled = true
		next = time.Time{}
		if upstreamStatus == "succeeded" && terminal {
			day = now.UTC().Format(time.DateOnly)
		} else if !terminal {
			slog.Warn("h3_image_recheck_unresolved", "task_id", task.TaskID, "account_id", task.AccountID)
		}
	}
	count, err := store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, day)
	if err == nil && next.IsZero() {
		if count > 0 {
			slog.Warn("h3_image_orphan_succeeded", "task_id", task.TaskID, "account_id", task.AccountID,
				"organization_user_id", task.UserID, "utc_day", day, "daily_count", count)
		}
	}
	return metasoImageFailed(task.TaskID, task.Failed), err
}

type MetasoBalance struct {
	Balance        *float64  `json:"balance,omitempty"`
	LectureBalance *float64  `json:"lecture_balance,omitempty"`
	CheckedAt      time.Time `json:"checked_at"`
	Status         string    `json:"status"`
}

func (s *OpenAIGatewayService) MetasoMediaBalance(ctx context.Context, accountID int64) (*MetasoBalance, error) {
	store := s.metasoMediaStore()
	if store == nil {
		return nil, metasoImageFailure(0, nil)
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || !account.IsMetasoImageAccount() {
		return nil, errors.New("MiniMax H3 账号不存在。")
	}
	if cached, err := store.GetMetasoBalance(ctx, accountID); cached != nil || err != nil {
		return cached, err
	}
	lockKey := "balance"
	token := uuid.NewString()
	locked, err := store.LockMetasoMedia(ctx, lockKey, token, 25*time.Second)
	if err != nil || !locked {
		return nil, metasoImageFailure(429, nil)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = store.UnlockMetasoMedia(unlockCtx, lockKey, token)
	}()
	if cached, err := store.GetMetasoBalance(ctx, accountID); cached != nil || err != nil {
		return cached, err
	}
	status, raw, err := s.metasoMediaRequest(ctx, account, http.MethodGet, metasoBalancePath, "", nil)
	result := &MetasoBalance{CheckedAt: time.Now().UTC(), Status: "unavailable"}
	if err == nil && !metasoImageBusinessError(status, raw) {
		if balance := gjson.GetBytes(raw, "balance"); balance.Type == gjson.Number {
			value := balance.Float()
			result.Balance = &value
			result.Status = "available"
		}
		if lecture := gjson.GetBytes(raw, "lecture_balance"); lecture.Type == gjson.Number {
			value := lecture.Float()
			result.LectureBalance = &value
		}
	} else if err == nil {
		result.Status = metasoImageFailure(status, raw).Code
	}
	if err := store.CacheMetasoBalance(ctx, accountID, result, 45*time.Second); err != nil {
		return nil, err
	}
	return result, nil
}
