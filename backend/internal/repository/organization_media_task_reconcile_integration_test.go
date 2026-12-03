package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func mediaReconcileTestDB(t *testing.T, audioChars int64) (*sql.DB, service.OrganizationMediaQuotaRepository, mediatasks.Store) {
	t.Helper()
	db, q := mediaQuotaTestDB(t)
	tx, err := db.Begin()
	require.NoError(t, err)
	for _, file := range []string{"247_organization_audio_model3d.sql", "249_organization_voice_assets.sql", "258_media_task_provider_error_reconcile.sql"} {
		raw, e := os.ReadFile("../../migrations/" + file)
		require.NoError(t, e)
		_, e = tx.Exec(string(raw))
		require.NoError(t, e)
	}
	require.NoError(t, tx.Commit())
	g := mediaGrant("reconcile-grant", 0, 0)
	g.AudioCharacters = audioChars
	g.Model3DTasks = 5
	_, err = q.Grant(context.Background(), 1, g)
	require.NoError(t, err)
	return db, q, NewOrganizationMediaTaskRepository(db)
}

type mediaSeededTask struct {
	kind, status, errorCode string
	units                   int64
	age                     time.Duration
	content                 []byte
}

// seed reserves quota and stores a task exactly as the engine would have left it,
// then moves it to the wanted state and age.
func seedMediaTask(t *testing.T, db *sql.DB, q service.OrganizationMediaQuotaRepository, store mediatasks.Store, index int, s mediaSeededTask) string {
	t.Helper()
	ctx := context.Background()
	owner := mediatasks.Owner{UserID: 1, APIKeyID: 7, GroupID: 5}
	requestID := fmt.Sprintf("123e4567-e89b-42d3-a456-%012d", index)
	quotaID := fmt.Sprintf("%s:%s", s.kind, requestID)
	model := mediatasks.SpeechModel
	if s.kind == mediatasks.Model3D {
		model = mediatasks.TripoModel
	}
	require.NoError(t, mediaTaskTestQuota{q}.Reserve(ctx, owner, quotaID, strings.Repeat("a", 64), s.kind, model, s.units))
	now := time.Now().UTC()
	task := &mediatasks.Task{ID: fmt.Sprintf("media_seed_%d", index), Owner: owner, Kind: s.kind, Model: model, Status: "queued", RequestID: requestID, Digest: strings.Repeat("a", 64), QuotaRequestID: quotaID, AccountID: 9, CreatedAt: now, UpdatedAt: now, LeaseUntil: now.Add(150 * time.Second), Usage: mediatasks.Usage{Quantity: s.units}}
	_, _, err := store.Create(ctx, task)
	require.NoError(t, err)
	require.NoError(t, q.Bind(ctx, owner.UserID, quotaID, task.ID))
	_, err = db.Exec(`UPDATE organization_media_tasks SET status=$2,error_code=$3,content=$4,updated_at=NOW()-$5::interval WHERE id=$1`, task.ID, s.status, s.errorCode, s.content, fmt.Sprintf("%d seconds", int64(s.age.Seconds())))
	require.NoError(t, err)
	return task.ID
}

func mediaTaskRow(t *testing.T, db *sql.DB, id string) (status, errorCode string, settlement sql.NullInt64) {
	t.Helper()
	require.NoError(t, db.QueryRow(`SELECT status,error_code,settlement_units FROM organization_media_tasks WHERE id=$1`, id).Scan(&status, &errorCode, &settlement))
	return
}

func TestMediaReconcileReportsFirstThenSettlesOnlyOldUnresolvedAudioWithoutOutput(t *testing.T) {
	db, q, store := mediaReconcileTestDB(t, 1000)
	ctx := context.Background()
	hour := time.Hour
	oldA := seedMediaTask(t, db, q, store, 1, mediaSeededTask{kind: "audio", status: "indeterminate", errorCode: "speech_provider_failed", units: 5, age: 25 * hour})
	oldB := seedMediaTask(t, db, q, store, 2, mediaSeededTask{kind: "audio", status: "indeterminate", errorCode: "media_submit_indeterminate", units: 7, age: 48 * hour})
	recent := seedMediaTask(t, db, q, store, 3, mediaSeededTask{kind: "audio", status: "indeterminate", errorCode: "speech_provider_failed", units: 11, age: 23 * hour})
	withOutput := seedMediaTask(t, db, q, store, 4, mediaSeededTask{kind: "audio", status: "indeterminate", errorCode: "speech_stream_incomplete", units: 13, age: 30 * hour, content: []byte("ID3")})
	running := seedMediaTask(t, db, q, store, 5, mediaSeededTask{kind: "audio", status: "running", units: 17, age: 30 * hour})
	model3d := seedMediaTask(t, db, q, store, 6, mediaSeededTask{kind: "model3d", status: "indeterminate", errorCode: "model3d_status_unknown", units: 1, age: 30 * hour})
	reservedBefore := func() int64 {
		s, err := q.Summary(ctx, 1, 1)
		require.NoError(t, err)
		return s.Audio.Reserved
	}
	require.EqualValues(t, 5+7+11+13+17, reservedBefore())

	// Report only: the default. Nothing may change.
	reporter := &mediatasks.Reconciler{Store: store.(mediatasks.ReconcileStore)}
	report, err := reporter.Run(ctx)
	require.NoError(t, err)
	require.False(t, report.Executed)
	require.EqualValues(t, 2, report.Candidates)
	require.EqualValues(t, 12, report.Units)
	require.Equal(t, map[string]int64{"speech_provider_failed": 1, "media_submit_indeterminate": 1}, report.ByErrorCode)
	require.ElementsMatch(t, []string{oldA, oldB}, report.SampleTaskIDs)
	require.NotNil(t, report.OldestSince)
	require.Zero(t, report.Reconciled)
	for _, id := range []string{oldA, oldB, recent, withOutput, model3d} {
		status, _, settlement := mediaTaskRow(t, db, id)
		require.Equal(t, "indeterminate", status, id)
		require.False(t, settlement.Valid, id)
	}
	require.EqualValues(t, 53, reservedBefore())
	var audits int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM organization_media_task_reconciliations`).Scan(&audits))
	require.Zero(t, audits)

	// Switch on: only the two old, output-free audio tasks are settled, at zero.
	executor := &mediatasks.Reconciler{Store: store.(mediatasks.ReconcileStore), Config: mediatasks.ReconcileConfig{Execute: true}}
	report, err = executor.Run(ctx)
	require.NoError(t, err)
	require.True(t, report.Executed)
	require.EqualValues(t, 2, report.Reconciled)
	require.EqualValues(t, 12, report.ReleasedUnits)
	for _, id := range []string{oldA, oldB} {
		status, code, settlement := mediaTaskRow(t, db, id)
		require.Equal(t, "failed", status)
		require.Equal(t, mediatasks.ReconciledNoOutputCode, code)
		require.True(t, settlement.Valid)
		require.Zero(t, settlement.Int64)
	}
	for _, id := range []string{recent, withOutput, running, model3d} {
		status, _, settlement := mediaTaskRow(t, db, id)
		require.NotEqual(t, "failed", status, id)
		require.False(t, settlement.Valid, id)
	}
	summary, err := q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 53-12, summary.Audio.Reserved)
	require.Zero(t, summary.Audio.Consumed, "an unresolved task with no output must never consume allowance")
	require.EqualValues(t, 1, summary.Model3D.Reserved)

	rows, err := db.Query(`SELECT task_id,previous_status,previous_error_code,quantity,settlement_units,released_units FROM organization_media_task_reconciliations ORDER BY task_id`)
	require.NoError(t, err)
	defer rows.Close()
	type audit struct {
		id, status, code               string
		quantity, settlement, released int64
	}
	var got []audit
	for rows.Next() {
		var a audit
		require.NoError(t, rows.Scan(&a.id, &a.status, &a.code, &a.quantity, &a.settlement, &a.released))
		got = append(got, a)
	}
	require.Equal(t, []audit{{oldA, "indeterminate", "speech_provider_failed", 5, 0, 5}, {oldB, "indeterminate", "media_submit_indeterminate", 7, 0, 7}}, got)

	// Idempotent: a second sweep finds nothing and releases nothing more.
	report, err = executor.Run(ctx)
	require.NoError(t, err)
	require.Zero(t, report.Candidates)
	require.Zero(t, report.Reconciled)
	summary, err = q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 53-12, summary.Audio.Reserved)

	// The owner now sees a failed task that tells them to retry with a new request id.
	engine := mediatasks.NewEngine(store, mediaTaskTestQuota{q}, &mediaTaskTestRoute{}, &mediaTaskTestSupplier{})
	task, err := engine.Get(ctx, mediatasks.Owner{UserID: 1, APIKeyID: 7, GroupID: 5}, mediatasks.Audio, oldA)
	require.NoError(t, err)
	require.Equal(t, "failed", task.Status)
	require.Contains(t, task.Error.Message, "新的请求编号")
	summary, err = q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 53-12, summary.Audio.Reserved)
}

// The 254 rows found in production are rehearsed here, never there: more rows than
// one batch, drained by successive sweeps.
func TestMediaReconcileDrainsLargeBacklogInBatches(t *testing.T) {
	db, q, store := mediaReconcileTestDB(t, 10000)
	ctx := context.Background()
	const total = 254
	for i := 1; i <= total; i++ {
		code := "speech_provider_failed"
		if i%30 == 0 {
			code = "media_submit_indeterminate"
		}
		seedMediaTask(t, db, q, store, i, mediaSeededTask{kind: "audio", status: "indeterminate", errorCode: code, units: int64(1 + i%4), age: 26 * time.Hour})
	}
	var wantUnits int64
	require.NoError(t, db.QueryRow(`SELECT sum(quantity) FROM organization_media_tasks`).Scan(&wantUnits))
	executor := &mediatasks.Reconciler{Store: store.(mediatasks.ReconcileStore), Config: mediatasks.ReconcileConfig{Execute: true}}
	var reconciled, released int64
	for sweep := 0; sweep < 5; sweep++ {
		report, err := executor.Run(ctx)
		require.NoError(t, err)
		if sweep == 0 {
			require.EqualValues(t, total, report.Candidates)
			require.Len(t, report.SampleTaskIDs, mediatasks.ReconcileSampleLimit)
		}
		reconciled += report.Reconciled
		released += report.ReleasedUnits
		if report.Candidates == 0 {
			break
		}
	}
	require.EqualValues(t, total, reconciled)
	require.Equal(t, wantUnits, released)
	summary, err := q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.Zero(t, summary.Audio.Reserved)
	require.Zero(t, summary.Audio.Consumed)
	var failed, audits int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM organization_media_tasks WHERE status='failed' AND settlement_units=0`).Scan(&failed))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM organization_media_task_reconciliations`).Scan(&audits))
	require.Equal(t, total, failed)
	require.Equal(t, total, audits)
}

func TestMediaReconcileConcurrentSweepsNeverSettleTwice(t *testing.T) {
	db, q, store := mediaReconcileTestDB(t, 1000)
	for i := 1; i <= 12; i++ {
		seedMediaTask(t, db, q, store, i, mediaSeededTask{kind: "audio", status: "indeterminate", errorCode: "speech_provider_failed", units: 3, age: 25 * time.Hour})
	}
	executor := &mediatasks.Reconciler{Store: store.(mediatasks.ReconcileStore), Config: mediatasks.ReconcileConfig{Execute: true}}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var reconciled, released int64
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report, err := executor.Run(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			reconciled += report.Reconciled
			released += report.ReleasedUnits
			mu.Unlock()
		}()
	}
	wg.Wait()
	require.EqualValues(t, 12, reconciled)
	require.EqualValues(t, 36, released)
	summary, err := q.Summary(context.Background(), 1, 1)
	require.NoError(t, err)
	require.Zero(t, summary.Audio.Reserved)
}

type mediaScriptedSupplier struct{ out mediatasks.Outcome }

func (s mediaScriptedSupplier) Submit(context.Context, mediatasks.Provider, mediatasks.Owner, string, mediatasks.Request) mediatasks.Outcome {
	return s.out
}
func (mediaScriptedSupplier) Poll(context.Context, mediatasks.Provider, string) mediatasks.Outcome {
	return mediatasks.Outcome{}
}

func TestMediaTaskProviderErrorIsStoredAndReservationReleasedOnlyForDefiniteFailure(t *testing.T) {
	db, q, store := mediaReconcileTestDB(t, 100)
	ctx := context.Background()
	owner := mediatasks.Owner{UserID: 1, APIKeyID: 7, GroupID: 5}
	run := func(requestID string, out mediatasks.Outcome) *mediatasks.Task {
		engine := mediatasks.NewEngine(store, mediaTaskTestQuota{q}, &mediaTaskTestRoute{}, mediaScriptedSupplier{out})
		task, err := engine.Create(ctx, owner, mediatasks.Audio, requestID, mediatasks.Request{Model: mediatasks.SpeechModel, Input: "你好", Speed: 1})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var status string
			return db.QueryRow(`SELECT status FROM organization_media_tasks WHERE id=$1`, task.ID).Scan(&status) == nil && status != "queued" && status != "running"
		}, 3*time.Second, 5*time.Millisecond)
		stored, err := store.Get(ctx, owner, mediatasks.Audio, task.ID)
		require.NoError(t, err)
		return stored
	}
	zero := int64(0)
	failed := run("123e4567-e89b-42d3-a456-000000000101", mediatasks.Outcome{Status: "failed", ErrorCode: "speech_provider_rejected", SettlementUnits: &zero, ProviderError: &mediatasks.ProviderError{Code: "55000001", Message: "speaker [redacted] rejected"}})
	require.Equal(t, "failed", failed.Status)
	require.Equal(t, "speech_provider_rejected", failed.Error.Code)
	require.Equal(t, &mediatasks.ProviderError{Code: "55000001", Message: "speaker [redacted] rejected"}, failed.ProviderError)
	// Settlement runs right after the result is saved.
	require.Eventually(t, func() bool {
		s, e := q.Summary(ctx, 1, 1)
		return e == nil && s.Audio.Reserved == 0
	}, 3*time.Second, 5*time.Millisecond, "definite failure releases the reservation")
	summary, err := q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.Zero(t, summary.Audio.Consumed)

	// The supplier's code and message stay in the row; no public response carries them.
	public, err := json.Marshal(failed.Public())
	require.NoError(t, err)
	require.NotContains(t, string(public), "55000001")
	require.NotContains(t, string(public), "speaker [redacted]")

	// Unknown outcome: keeps the reservation, and a later write without a provider
	// error does not wipe what was recorded.
	unknown := run("123e4567-e89b-42d3-a456-000000000102", mediatasks.Outcome{Status: "indeterminate", ErrorCode: "speech_provider_failed", ProviderError: &mediatasks.ProviderError{Code: "55000002", Message: "late"}})
	require.Equal(t, "indeterminate", unknown.Status)
	require.Equal(t, "55000002", unknown.ProviderError.Code)
	summary, err = q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, summary.Audio.Reserved)
	unknown.ProviderError = nil
	require.NoError(t, store.Update(ctx, unknown, nil))
	again, err := store.Get(ctx, owner, mediatasks.Audio, unknown.ID)
	require.NoError(t, err)
	require.Equal(t, "55000002", again.ProviderError.Code)

	lost := run("123e4567-e89b-42d3-a456-000000000103", mediatasks.Outcome{Status: "indeterminate", ErrorCode: "media_submit_indeterminate"})
	require.Equal(t, "indeterminate", lost.Status)
	require.Nil(t, lost.ProviderError)
	summary, err = q.Summary(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 4, summary.Audio.Reserved)
}
