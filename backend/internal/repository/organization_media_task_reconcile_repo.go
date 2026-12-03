package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
)

// Unresolved means: audio, indeterminate, no output bytes, untouched since the cutoff.
const unresolvedAudioCondition = `kind='audio' AND status='indeterminate' AND (content IS NULL OR octet_length(content)=0) AND updated_at<$1`

var _ mediatasks.ReconcileStore = (*organizationMediaTaskRepository)(nil)

func (r *organizationMediaTaskRepository) ReconcileUnresolvedAudio(ctx context.Context, cutoff time.Time, limit int, execute bool) (mediatasks.ReconcileReport, error) {
	report := mediatasks.ReconcileReport{ByErrorCode: map[string]int64{}, SampleTaskIDs: []string{}, Executed: execute}
	var oldest sql.NullTime
	if err := r.db.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(quantity),0),min(updated_at) FROM organization_media_tasks WHERE `+unresolvedAudioCondition, cutoff).Scan(&report.Candidates, &report.Units, &oldest); err != nil {
		return report, err
	}
	if report.Candidates == 0 {
		return report, nil
	}
	if oldest.Valid {
		report.OldestSince = &oldest.Time
	}
	rows, err := r.db.QueryContext(ctx, `SELECT CASE WHEN error_code='' THEN 'none' ELSE error_code END,count(*) FROM organization_media_tasks WHERE `+unresolvedAudioCondition+` GROUP BY 1`, cutoff)
	if err != nil {
		return report, err
	}
	for rows.Next() {
		var code string
		var n int64
		if err = rows.Scan(&code, &n); err != nil {
			rows.Close()
			return report, err
		}
		report.ByErrorCode[code] = n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return report, err
	}
	type candidate struct {
		id     string
		userID int64
	}
	var batch []candidate
	rows, err = r.db.QueryContext(ctx, `SELECT id,user_id FROM organization_media_tasks WHERE `+unresolvedAudioCondition+` ORDER BY updated_at,id LIMIT $2`, cutoff, limit)
	if err != nil {
		return report, err
	}
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.userID); err != nil {
			rows.Close()
			return report, err
		}
		batch = append(batch, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return report, err
	}
	for i, c := range batch {
		if i < mediatasks.ReconcileSampleLimit {
			report.SampleTaskIDs = append(report.SampleTaskIDs, c.id)
		}
		if !execute {
			continue
		}
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		released, done, err := r.reconcileOne(ctx, cutoff, c.userID, c.id)
		if err != nil {
			return report, err
		}
		if !done {
			report.Skipped++
			continue
		}
		report.Reconciled++
		report.ReleasedUnits += released
	}
	return report, nil
}

// reconcileOne settles one task and writes its audit row in a single transaction,
// so a task is never failed without its reservation released, or the reverse.
func (r *organizationMediaTaskRepository) reconcileOne(ctx context.Context, cutoff time.Time, userID int64, taskID string) (released int64, done bool, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Same per-organization lock the quota settlement takes.
	var owner int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 AND account_type='organization_service' AND deleted_at IS NULL FOR UPDATE`, userID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var quotaRequestID, errorCode, providerErrorCode string
	var quantity int64
	var since time.Time
	// Re-check the whole condition under the row lock: a poll may have resolved it.
	err = tx.QueryRowContext(ctx, `SELECT quota_request_id,error_code,provider_error_code,quantity,updated_at FROM organization_media_tasks WHERE id=$2 AND `+unresolvedAudioCondition+` FOR UPDATE`, cutoff, taskID).Scan(&quotaRequestID, &errorCode, &providerErrorCode, &quantity, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var held sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT units FROM organization_media_reservations WHERE user_id=$1 AND request_id=$2 AND status IN ('reserved','submitted')`, userID, quotaRequestID).Scan(&held)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE organization_media_tasks SET status='failed',settlement_units=0,error_code=$2,updated_at=NOW() WHERE id=$1`, taskID, mediatasks.ReconciledNoOutputCode); err != nil {
		return 0, false, err
	}
	if err = settleOrganizationMediaQuota(ctx, tx, userID, quotaRequestID, taskID, 0, "reconcile_no_output"); err != nil {
		return 0, false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO organization_media_task_reconciliations(task_id,user_id,previous_status,previous_error_code,provider_error_code,quantity,settlement_units,released_units,unresolved_since) VALUES($1,$2,'indeterminate',$3,$4,$5,0,$6,$7)`, taskID, userID, errorCode, providerErrorCode, quantity, held.Int64, since); err != nil {
		return 0, false, err
	}
	if err = tx.Commit(); err != nil {
		return 0, false, err
	}
	return held.Int64, true, nil
}
