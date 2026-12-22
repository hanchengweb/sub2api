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
	Video          bool
	Failed         *MetasoImageFailure
	RefundPending  bool
	Settled        bool
}

// MetasoMediaStore uses the gateway Redis so different API instances count the
// same upstream UID and resume delayed checks after a gateway restart.
type MetasoMediaStore interface {
	PinMetasoImageAccount(context.Context, int64, string, int64, time.Duration) (int64, error)
	AcquireMetasoMediaLease(context.Context, MetasoMediaLease, int, time.Time, time.Time) (bool, error)
	ReleaseMetasoMediaLease(context.Context, MetasoMediaLease) error
	TrackMetasoMediaTask(context.Context, *MetasoMediaTask, time.Time, time.Duration) (bool, error)
	GetMetasoMediaTask(context.Context, string) (*MetasoMediaTask, error)
	DueMetasoMediaTasks(context.Context, time.Time, int64) ([]string, error)
	UpdateMetasoMediaTask(context.Context, *MetasoMediaTask, time.Time, time.Duration, string) (int64, error)
	LockMetasoMedia(context.Context, string, string, time.Duration) (bool, error)
	UnlockMetasoMedia(context.Context, string, string) error
	GetMetasoBalance(context.Context, int64) (*MetasoBalance, error)
	CacheMetasoBalance(context.Context, int64, *MetasoBalance, time.Duration) error
}

func (s *OpenAIGatewayService) metasoMediaStore() MetasoMediaStore {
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

func (s *OpenAIGatewayService) StartMetasoMediaReconciliation(quota OrganizationMediaQuotaRepository) {
	if s.metasoMediaStore() == nil {
		return
	}
	s.metasoMediaQuota = quota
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

func (s *OpenAIGatewayService) pollMetasoMedia(ctx context.Context, key string, background bool) (MetasoImageTaskResponse, error) {
	store := s.metasoMediaStore()
	if store == nil {
		return MetasoImageTaskResponse{}, errors.New("MiniMax H3 任务暂时无法查询。")
	}
	token := uuid.NewString()
	locked, err := store.LockMetasoMedia(ctx, key, token, 45*time.Second)
	if err != nil {
		return MetasoImageTaskResponse{}, err
	}
	if locked {
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = store.UnlockMetasoMedia(unlockCtx, key, token)
		}()
	}
	task, err := store.GetMetasoMediaTask(ctx, key)
	if task == nil || err != nil {
		if background {
			_, _ = store.UpdateMetasoMediaTask(ctx, &MetasoMediaTask{Key: key}, time.Time{}, metasoMediaRetention, "")
		}
		return MetasoImageTaskResponse{}, errors.New("MiniMax H3 任务暂时无法查询。")
	}
	if task.Failed != nil && !task.RefundPending && (!background || task.Settled) {
		return metasoImageFailed(task.TaskID, task.Failed), nil
	}
	if !locked {
		return newMetasoImageTaskResponse(task.TaskID, "running"), nil
	}
	now := time.Now()
	if task.RefundPending {
		return s.commitMetasoImageFailure(ctx, store, task, now)
	}
	account, err := s.accountRepo.GetByID(ctx, task.AccountID)
	if err != nil {
		if background {
			_, _ = store.UpdateMetasoMediaTask(ctx, task, now.Add(metasoMediaPollInterval), metasoMediaRetention, "")
		}
		return MetasoImageTaskResponse{}, err
	}
	path := metasoImageQueryPath
	if task.Video {
		path = metasoVideoQueryPath
	}
	status, raw, queryErr := s.metasoMediaRequest(ctx, account, http.MethodGet, path+task.TaskID, "", nil)
	// Once the upstream has replied, finish the ledger transition even if the
	// polling client disconnected during the request.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	next := now.Add(metasoMediaPollInterval)
	upstreamStatus := gjson.GetBytes(raw, "task.status").String()
	providerTerminal := queryErr == nil && !metasoImageBusinessError(status, raw) &&
		gjson.GetBytes(raw, "task.id").String() == task.TaskID &&
		(upstreamStatus == "succeeded" || upstreamStatus == "failed" || upstreamStatus == "cancelled" || upstreamStatus == "blocked")
	if task.Video {
		if providerTerminal || now.Sub(task.CreatedAt) >= metasoMediaRetention {
			next = time.Time{}
			s.releaseMetasoMedia(ctx, task.Lease)
		}
		_, err = store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, "")
		return MetasoImageTaskResponse{}, err
	}

	out, terminal := normalizeMetasoImageQuery(task.TaskID, status, raw)
	// An HTTP transport deadline can occur before or after a response arrives.
	// Keep polling until the overall image deadline in that case.
	if queryErr != nil && status == 0 {
		out = newMetasoImageTaskResponse(task.TaskID, "running")
		terminal = false
	}
	if task.Settled {
		return out, nil
	}
	if task.Failed != nil {
		return s.recheckMetasoImage(ctx, store, task, now, providerTerminal, upstreamStatus)
	}
	if !terminal && out.Status == "running" && now.Sub(task.CreatedAt) >= metasoImageWait {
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
		if err := s.settleMetasoImage(ctx, task, out); err != nil {
			_, _ = store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, "")
			return MetasoImageTaskResponse{}, err
		}
		task.Settled = true
		next = time.Time{}
		s.releaseMetasoMedia(ctx, task.Lease)
	}
	_, err = store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, "")
	return out, err
}

func (s *OpenAIGatewayService) commitMetasoImageFailure(ctx context.Context, store MetasoMediaStore, task *MetasoMediaTask, now time.Time) (MetasoImageTaskResponse, error) {
	out := metasoImageFailed(task.TaskID, task.Failed)
	if err := s.settleMetasoImage(ctx, task, out); err != nil {
		slog.Warn("h3_image_refund_pending", "task_id", task.TaskID, "account_id", task.AccountID)
		_, _ = store.UpdateMetasoMediaTask(ctx, task, now.Add(metasoMediaPollInterval), metasoMediaRetention, "")
		return MetasoImageTaskResponse{}, err
	}
	task.RefundPending = false
	next := time.Time{}
	if task.Settled {
		s.releaseMetasoMedia(ctx, task.Lease)
	} else {
		next = now.Add(metasoMediaRecheckDelay)
	}
	_, err := store.UpdateMetasoMediaTask(ctx, task, next, metasoMediaRetention, "")
	return out, err
}

func (s *OpenAIGatewayService) RecordMetasoImageUsage(ctx context.Context, input *OpenAIRecordUsageInput) error {
	store := s.metasoMediaStore()
	taskID := input.Result.ResponseID
	key := OpenAIImageTaskSessionHash(taskID, input.User.ID, input.APIKey.ID)
	token := uuid.NewString()
	locked, err := store.LockMetasoMedia(ctx, key, token, 45*time.Second)
	if err != nil || !locked {
		return errors.New("H3 image receipt is temporarily locked")
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = store.UnlockMetasoMedia(unlockCtx, key, token)
	}()
	task, err := store.GetMetasoMediaTask(ctx, key)
	if task == nil || err != nil {
		return errors.New("H3 image receipt is unavailable")
	}
	if task.Failed != nil {
		// A failure or timeout may have been processed before a create replay.
		// Do not recreate the charge after its terminal refund.
		return nil
	}
	if err := s.RecordUsage(ctx, input); err != nil {
		return err
	}
	return s.BindOpenAIImageTaskAccount(ctx, input.APIKey.GroupID, taskID, input.User.ID, input.APIKey.ID, input.Account.ID)
}

func (s *OpenAIGatewayService) settleMetasoImage(ctx context.Context, task *MetasoMediaTask, outcome MetasoImageTaskResponse) error {
	if s.metasoMediaQuota != nil && task.QuotaRequestID != "" {
		units, measurement := int64(1), "provider_output"
		if outcome.Status == "failed" {
			units, measurement = 0, "provider_failure"
		}
		if err := s.metasoMediaQuota.Settle(ctx, task.UserID, task.QuotaRequestID, task.TaskID, units, measurement); err != nil {
			return err
		}
	}
	if OpenAIImageTaskFailed(marshalMetasoImageTask(outcome)) {
		return s.refundMetasoImageCharge(ctx, task)
	}
	return nil
}

func (s *OpenAIGatewayService) refundMetasoImageCharge(ctx context.Context, task *MetasoMediaTask) error {
	repo, ok := s.usageBillingRepo.(interface {
		RefundMetasoImageCharge(context.Context, string) (bool, error)
	})
	if !ok {
		return errors.New("H3 image refund repository unavailable")
	}
	refunded, err := repo.RefundMetasoImageCharge(ctx, OpenAIImageTaskChargeHash(task.TaskID, task.UserID, task.APIKeyID))
	if err != nil {
		return err
	}
	if refunded && s.billingCacheService != nil {
		_ = s.billingCacheService.InvalidateUserBalance(ctx, task.UserID)
		_ = s.billingCacheService.InvalidateSubscription(ctx, task.UserID, task.GroupID)
	}
	return nil
}

func (s *OpenAIGatewayService) recheckMetasoImage(ctx context.Context, store MetasoMediaStore, task *MetasoMediaTask, now time.Time, terminal bool, upstreamStatus string) (MetasoImageTaskResponse, error) {
	next := now.Add(metasoMediaRecheckDelay)
	day := ""
	if terminal || now.Sub(task.CreatedAt) >= 24*time.Hour {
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
		if terminal {
			s.releaseMetasoMedia(ctx, task.Lease)
		}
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
