package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestMetasoImageAndVideoShareUIDLimit(t *testing.T) {
	ctx := context.Background()
	r := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = r.Close() })
	store, ok := NewGatewayCache(r).(service.MetasoMediaStore)
	require.True(t, ok)
	otherGateway, ok := NewGatewayCache(r).(service.MetasoMediaStore)
	require.True(t, ok)
	now := time.Now()
	for i := 0; i < 12; i++ {
		lease := service.MetasoMediaLease{UID: "fixture-uid", ID: fmt.Sprintf("slot-%d", i)}
		ok, err := store.AcquireMetasoMediaLease(ctx, lease, 12, now, now.Add(time.Minute))
		require.NoError(t, err)
		require.True(t, ok)
		task := &service.MetasoMediaTask{Key: lease.ID, Lease: lease, CreatedAt: now, Video: i%2 == 0}
		ok, err = store.TrackMetasoMediaTask(ctx, task, now, time.Hour)
		require.NoError(t, err)
		require.True(t, ok)
	}
	for _, uid := range []string{"fixture-uid", ""} {
		ok, err := otherGateway.AcquireMetasoMediaLease(ctx, service.MetasoMediaLease{UID: uid, ID: "blocked"}, 12, now, now.Add(time.Minute))
		require.NoError(t, err)
		require.False(t, ok)
	}
	require.NoError(t, store.ReleaseMetasoMediaLease(ctx, service.MetasoMediaLease{UID: "fixture-uid", ID: "slot-0"}))
	ok, err := otherGateway.AcquireMetasoMediaLease(ctx, service.MetasoMediaLease{UID: "fixture-uid", ID: "admitted"}, 12, now.Add(2*time.Minute), now.Add(3*time.Minute))
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = otherGateway.AcquireMetasoMediaLease(ctx, service.MetasoMediaLease{UID: "other-uid", ID: "independent"}, 12, now, now.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, ok)
}

func TestMetasoImageOrphanCounterIncrementsOnce(t *testing.T) {
	ctx := context.Background()
	r := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = r.Close() })
	store, ok := NewGatewayCache(r).(service.MetasoMediaStore)
	require.True(t, ok)
	now := time.Now()
	task := &service.MetasoMediaTask{Key: "orphan-1", CreatedAt: now, Failed: &service.MetasoImageFailure{Code: "image_wait_expired"}}
	_, err := store.TrackMetasoMediaTask(ctx, task, now.Add(time.Minute), time.Hour)
	require.NoError(t, err)
	keys, err := store.DueMetasoMediaTasks(ctx, now, 32)
	require.NoError(t, err)
	require.Empty(t, keys)
	keys, err = store.DueMetasoMediaTasks(ctx, now.Add(time.Minute), 32)
	require.NoError(t, err)
	require.Equal(t, []string{task.Key}, keys)
	task.Settled = true
	day := now.UTC().Format(time.DateOnly)
	count, err := store.UpdateMetasoMediaTask(ctx, task, time.Time{}, time.Hour, day)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	count, err = store.UpdateMetasoMediaTask(ctx, task, time.Time{}, time.Hour, day)
	require.NoError(t, err)
	require.Zero(t, count)
	keys, err = store.DueMetasoMediaTasks(ctx, now.Add(time.Minute), 32)
	require.NoError(t, err)
	require.Empty(t, keys)
}

func TestMetasoMediaPrunesOnlyAtomicallyMissingReceipt(t *testing.T) {
	ctx := context.Background()
	r := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = r.Close() })
	store := &gatewayCache{rdb: r}
	now := time.Now()
	task := &service.MetasoMediaTask{Key: "receipt", SubmissionKey: "request", TaskID: "image-1", CreatedAt: now, BillingPending: true}
	require.NoError(t, r.ZAdd(ctx, metasoMediaDueKey, redis.Z{Score: float64(now.UnixMilli()), Member: "missing"}).Err())
	tracked, err := store.TrackMetasoMediaTask(ctx, task, now, time.Hour)
	require.NoError(t, err)
	require.True(t, tracked)
	require.NoError(t, store.PruneMissingMetasoMediaTask(ctx, "missing"))
	require.NoError(t, store.PruneMissingMetasoMediaTask(ctx, "receipt"))
	due, err := store.DueMetasoMediaTasks(ctx, now, 32)
	require.NoError(t, err)
	require.Equal(t, []string{"receipt"}, due)
	recovered, err := store.GetMetasoImageSubmission(ctx, "request")
	require.NoError(t, err)
	require.Equal(t, "image-1", recovered.TaskID)
	require.True(t, recovered.BillingPending)
}

func TestMetasoImageTrackRepairsMissingQueueAndSubmission(t *testing.T) {
	ctx := context.Background()
	r := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = r.Close() })
	store := &gatewayCache{rdb: r}
	now := time.Now()
	task := &service.MetasoMediaTask{Key: "image-receipt", SubmissionKey: "original-request", TaskID: "image-task",
		Lease: service.MetasoMediaLease{UID: "fixture", ID: "original-slot"}, CreatedAt: now}
	tracked, err := store.TrackMetasoMediaTask(ctx, task, now, time.Hour)
	require.NoError(t, err)
	require.True(t, tracked)
	require.NoError(t, r.Del(ctx, metasoMediaDueKey, metasoMediaPrefix+"image_request:"+task.SubmissionKey).Err())
	tracked, err = store.TrackMetasoMediaTask(ctx, task, now, time.Hour)
	require.NoError(t, err)
	require.False(t, tracked)
	due, err := store.DueMetasoMediaTasks(ctx, now, 32)
	require.NoError(t, err)
	require.Equal(t, []string{task.Key}, due)
	recovered, err := store.GetMetasoImageSubmission(ctx, task.SubmissionKey)
	require.NoError(t, err)
	require.Equal(t, task.TaskID, recovered.TaskID)
	unsettled := *task
	task.Settled = true
	_, err = store.TrackMetasoMediaTask(ctx, task, now, time.Hour)
	require.NoError(t, err)
	_, err = store.TrackMetasoMediaTask(ctx, &unsettled, now, time.Hour)
	require.NoError(t, err)
	due, err = store.DueMetasoMediaTasks(ctx, now, 32)
	require.NoError(t, err)
	require.Empty(t, due)
	recovered, err = store.GetMetasoImageSubmission(ctx, task.SubmissionKey)
	require.NoError(t, err)
	require.True(t, recovered.ReadyToDequeue())
}
