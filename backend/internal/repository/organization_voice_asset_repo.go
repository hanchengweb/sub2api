package repository

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
)

type organizationVoiceAssetRepository struct {
	db            *sql.DB
	memberReclaim bool
	idleTracking  bool
}

// usableVoiceSlot admits only speakers whose supplier trainings were verified to
// be left. A speaker never reconciled with the supplier has NULL remaining
// trainings and is not offered, so unchecked inventory cannot be spent by guess.
const usableVoiceSlot = `retired_at IS NULL AND remaining_trainings>0`

func NewOrganizationVoiceAssetRepository(db *sql.DB) voiceassets.Store {
	return &organizationVoiceAssetRepository{db: db,
		memberReclaim: os.Getenv("WXM_VOICE_MEMBER_RECLAIM_ENABLED") == "true" && os.Getenv("WXM_VOICE_MEMBER_RECLAIM_EXECUTE") == "true",
		idleTracking:  os.Getenv("WXM_VOICE_EXPIRY_RECLAIM_ENABLED") == "true",
	}
}

const voiceAssetColumns = `id::text,user_id,actor_id::text,group_id,kind,name,model,speaker_id,account_id,enabled,status,COALESCE(request_id::text,''),digest,error_code,deleted_at IS NOT NULL,created_at,updated_at,training_baseline`

func scanVoiceAsset(row interface{ Scan(...any) error }) (*voiceassets.Asset, error) {
	a := new(voiceassets.Asset)
	var code string
	var baseline sql.NullInt32
	e := row.Scan(&a.ID, &a.Owner.UserID, &a.Owner.ActorID, &a.Owner.GroupID, &a.Kind, &a.Name, &a.Model, &a.SpeakerID, &a.AccountID, &a.Enabled, &a.Status, &a.RequestID, &a.Digest, &code, &a.Deleted, &a.CreatedAt, &a.UpdatedAt, &baseline)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, mediatasks.ErrNotFound
	}
	if e != nil {
		return nil, e
	}
	if baseline.Valid {
		v := int(baseline.Int32)
		a.TrainingBaseline = &v
	}
	if code != "" {
		message := "克隆结果需要核对，请查询原声音资产，勿重复上传。"
		if code == voiceassets.CodeNotSubmitted {
			message = voiceassets.NotSubmittedMessage
		}
		a.Error = &mediatasks.TaskError{Code: code, Message: message}
	}
	return a, nil
}
func (r *organizationVoiceAssetRepository) List(ctx context.Context, o mediatasks.Owner) ([]*voiceassets.Asset, error) {
	rows, e := r.db.QueryContext(ctx, `SELECT `+voiceAssetColumns+` FROM organization_voice_assets WHERE user_id=$1 AND actor_id=$2 AND deleted_at IS NULL ORDER BY created_at DESC LIMIT 500`, o.UserID, o.ActorID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := make([]*voiceassets.Asset, 0)
	for rows.Next() {
		a, e := scanVoiceAsset(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (r *organizationVoiceAssetRepository) Get(ctx context.Context, o mediatasks.Owner, id string) (*voiceassets.Asset, error) {
	return scanVoiceAsset(r.db.QueryRowContext(ctx, `SELECT `+voiceAssetColumns+` FROM organization_voice_assets WHERE id=$1 AND user_id=$2 AND actor_id=$3 AND deleted_at IS NULL`, id, o.UserID, o.ActorID))
}
func (r *organizationVoiceAssetRepository) CreateOfficial(ctx context.Context, a *voiceassets.Asset) error {
	_, e := r.db.ExecContext(ctx, `INSERT INTO organization_voice_assets(id,user_id,actor_id,group_id,kind,name,model,speaker_id,account_id,enabled,status) VALUES($1,$2,$3,$4,'official',$5,$6,$7,$8,TRUE,'ready')`, a.ID, a.Owner.UserID, a.Owner.ActorID, a.Owner.GroupID, a.Name, a.Model, a.SpeakerID, a.AccountID)
	return e
}
func (r *organizationVoiceAssetRepository) ClaimClone(ctx context.Context, a *voiceassets.Asset, slots []voiceassets.Slot) (*voiceassets.Asset, bool, error) {
	tx, e := r.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, false, e
	}
	defer tx.Rollback()
	// Serialize retries for this organization before checking their durable claim.
	var owner int64
	if e = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 AND account_type='organization_service' AND deleted_at IS NULL FOR UPDATE`, a.Owner.UserID).Scan(&owner); e != nil {
		return nil, false, e
	}
	old, e := scanVoiceAsset(tx.QueryRowContext(ctx, `SELECT `+voiceAssetColumns+` FROM organization_voice_assets WHERE user_id=$1 AND actor_id=$2 AND request_id=$3`, a.Owner.UserID, a.Owner.ActorID, a.RequestID))
	if e == nil {
		if old.Digest != a.Digest {
			return nil, false, mediatasks.ErrConflict
		}
		if old.Deleted {
			return nil, false, mediatasks.ErrNotFound
		}
		return old, false, nil
	}
	if !errors.Is(e, mediatasks.ErrNotFound) {
		return nil, false, e
	}
	if r.memberReclaim {
		var inactive bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_voice_member_states WHERE user_id=$1 AND actor_id=$2 AND state IN ('disabled','deleted'))`, a.Owner.UserID, a.Owner.ActorID).Scan(&inactive); e != nil {
			return nil, false, e
		}
		if inactive {
			return nil, false, mediatasks.ErrRoute
		}
	}
	slots, e = configuredVoiceSlots(ctx, tx, a.Owner.UserID, slots, true)
	if e != nil {
		return nil, false, e
	}
	// No policy row, or a policy of zero, means cloning was never enabled. Nothing
	// is borrowed from a shared pool: only speakers reserved for this organization
	// can be claimed.
	var total int64
	e = tx.QueryRowContext(ctx, `SELECT total_slots FROM organization_voice_slot_policies WHERE user_id=$1`, a.Owner.UserID).Scan(&total)
	if errors.Is(e, sql.ErrNoRows) || (e == nil && total <= 0) {
		return nil, false, voiceassets.ErrCloneDisabled
	}
	if e != nil {
		return nil, false, e
	}
	var held int64
	if e = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM organization_voice_speaker_slots s JOIN organization_voice_assets h ON h.id=s.asset_id WHERE h.user_id=$1`, a.Owner.UserID).Scan(&held); e != nil {
		return nil, false, e
	}
	if held >= total {
		return nil, false, voiceassets.ErrNoSlot
	}
	found := false
	for _, slot := range slots {
		if _, e = tx.ExecContext(ctx, `INSERT INTO organization_voice_speaker_slots(account_id,speaker_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, slot.AccountID, slot.SpeakerID); e != nil {
			return nil, false, e
		}
		var account int64
		var speaker string
		var recycled bool
		e = tx.QueryRowContext(ctx, `SELECT account_id,speaker_id,released_at IS NOT NULL FROM organization_voice_speaker_slots
            WHERE account_id=$1 AND speaker_id=$2 AND asset_id IS NULL AND allocated_user_id=$3 AND `+usableVoiceSlot+`
            FOR UPDATE SKIP LOCKED`, slot.AccountID, slot.SpeakerID, a.Owner.UserID).Scan(&account, &speaker, &recycled)
		if errors.Is(e, sql.ErrNoRows) {
			continue
		}
		if e != nil {
			return nil, false, e
		}
		a.AccountID, a.SpeakerID, a.Recycled = account, speaker, recycled
		found = true
		break
	}
	if !found {
		return nil, false, voiceassets.ErrNoSlot
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO organization_voice_assets(id,user_id,actor_id,group_id,kind,name,model,speaker_id,account_id,enabled,status,request_id,digest,error_code) VALUES($1,$2,$3,$4,'clone',$5,$6,$7,$8,TRUE,'indeterminate',$9,$10,'voice_clone_verification_pending')`, a.ID, a.Owner.UserID, a.Owner.ActorID, a.Owner.GroupID, a.Name, a.Model, a.SpeakerID, a.AccountID, a.RequestID, a.Digest)
	if e != nil {
		return nil, false, e
	}
	result, e := tx.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET asset_id=$3,allocated_user_id=$4 WHERE account_id=$1 AND speaker_id=$2 AND asset_id IS NULL`, a.AccountID, a.SpeakerID, a.ID, a.Owner.UserID)
	if e != nil {
		return nil, false, e
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return nil, false, voiceassets.ErrNoSlot
	}
	if e = tx.Commit(); e != nil {
		return nil, false, e
	}
	return a, true, nil
}
func (r *organizationVoiceAssetRepository) Patch(ctx context.Context, o mediatasks.Owner, id string, name *string, enabled *bool) (*voiceassets.Asset, error) {
	return scanVoiceAsset(r.db.QueryRowContext(ctx, `UPDATE organization_voice_assets SET name=COALESCE($4,name),enabled=COALESCE($5,enabled),updated_at=NOW() WHERE id=$1 AND user_id=$2 AND actor_id=$3 AND deleted_at IS NULL RETURNING `+voiceAssetColumns, id, o.UserID, o.ActorID, name, enabled))
}

// Delete keeps the asset row for replay and audit. A clone whose training has
// finished frees its speaker for the same organization: the reservation is never
// returned to a shared pool, and the supplier trainings it used are not restored.
// A speaker with no trainings left retires. Training still in flight keeps it.
func (r *organizationVoiceAssetRepository) Delete(ctx context.Context, o mediatasks.Owner, id string) error {
	tx, e := r.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback() }()
	if e = lockVoiceOrganization(ctx, tx, o.UserID); e != nil {
		return e
	}
	if e = deleteVoiceAsset(ctx, tx, o, id); e != nil {
		return e
	}
	return tx.Commit()
}

func deleteVoiceAsset(ctx context.Context, tx *sql.Tx, o mediatasks.Owner, id string) error {
	var kind, status, code string
	e := tx.QueryRowContext(ctx, `UPDATE organization_voice_assets SET enabled=FALSE,deleted_at=NOW(),updated_at=NOW() WHERE id=$1 AND user_id=$2 AND actor_id=$3 AND deleted_at IS NULL RETURNING kind,status,error_code`, id, o.UserID, o.ActorID).Scan(&kind, &status, &code)
	if errors.Is(e, sql.ErrNoRows) {
		return mediatasks.ErrNotFound
	}
	if e != nil {
		return e
	}
	if kind == "clone" && (status == "ready" || status == "failed") {
		trained := status == "ready" || code == "voice_clone_training_failed" || code == "voice_clone_rejected"
		// The right side reads the old row: a speaker that already ran out of
		// trainings retires now, whatever else is recorded about it.
		_, e = tx.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET asset_id=NULL,
            allocated_user_id=$2::BIGINT,
            released_at=CASE WHEN $3 THEN NOW() ELSE released_at END,
            retired_at=CASE WHEN retired_at IS NULL AND remaining_trainings=0 THEN NOW() ELSE retired_at END,
            retired_reason=CASE WHEN retired_at IS NULL AND remaining_trainings=0 THEN $4 ELSE retired_reason END
            WHERE asset_id=$1`, id, o.UserID, trained, voiceassets.RetireExhausted)
		if e != nil {
			return e
		}
	}
	return nil
}
func (r *organizationVoiceAssetRepository) UpdateTraining(ctx context.Context, a *voiceassets.Asset) error {
	code := ""
	if a.Error != nil {
		code = a.Error.Code
	}
	var baseline any
	if a.TrainingBaseline != nil {
		baseline = *a.TrainingBaseline
	}
	// A clone that only now becomes usable starts its idle period here.
	if r.idleTracking && a.Status == "ready" {
		if _, e := r.db.ExecContext(ctx, `UPDATE organization_voice_assets SET last_used_at=NOW() WHERE id=$1 AND kind='clone' AND deleted_at IS NULL AND status<>'ready'`, a.ID); e != nil {
			return e
		}
	}
	_, e := r.db.ExecContext(ctx, `UPDATE organization_voice_assets SET status=$2,error_code=$3,training_baseline=COALESCE(training_baseline,$4::INTEGER),updated_at=NOW() WHERE id=$1 AND kind='clone' AND deleted_at IS NULL AND (status<>'ready' OR $2='ready')`, a.ID, a.Status, code, baseline)
	if e != nil {
		return e
	}
	if a.Remaining == nil && !a.RetireSlot {
		return nil
	}
	var remaining any
	if a.Remaining != nil {
		remaining = *a.Remaining
	}
	// Supplier facts belong to the speaker, so record them even after deletion.
	reason := a.RetireReason
	if reason == "" {
		reason = voiceassets.RetireExternal
	}
	_, e = r.db.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET remaining_trainings=COALESCE($2::INTEGER,remaining_trainings),
        retired_reason=CASE WHEN $3 AND retired_at IS NULL THEN $4 ELSE retired_reason END,
        retired_at=CASE WHEN $3 THEN COALESCE(retired_at,NOW()) ELSE retired_at END WHERE asset_id=$1`, a.ID, remaining, a.RetireSlot, reason)
	return e
}

// BeginTraining and AbandonClone both require the pending marker on the same row,
// so only one of them can ever win a given attempt.
func (r *organizationVoiceAssetRepository) BeginTraining(ctx context.Context, a *voiceassets.Asset) (bool, error) {
	var baseline any
	if a.TrainingBaseline != nil {
		baseline = *a.TrainingBaseline
	}
	tx, e := r.db.BeginTx(ctx, nil)
	if e != nil {
		return false, e
	}
	defer func() { _ = tx.Rollback() }()
	result, e := tx.ExecContext(ctx, `UPDATE organization_voice_assets SET error_code='',training_baseline=COALESCE(training_baseline,$2::INTEGER),updated_at=NOW()
        WHERE id=$1 AND kind='clone' AND deleted_at IS NULL AND status='indeterminate' AND error_code=$3`, a.ID, baseline, voiceassets.CodeVerificationPending)
	if e != nil {
		return false, e
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return false, e
	}
	if a.Remaining != nil {
		if _, e = tx.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET remaining_trainings=$2 WHERE asset_id=$1`, a.ID, *a.Remaining); e != nil {
			return false, e
		}
	}
	if e = tx.Commit(); e != nil {
		return false, e
	}
	return true, nil
}

func (r *organizationVoiceAssetRepository) AbandonClone(ctx context.Context, id string, olderThan time.Duration) error {
	_, e := r.db.ExecContext(ctx, `UPDATE organization_voice_assets SET status='failed',error_code=$2,updated_at=NOW()
        WHERE id=$1 AND kind='clone' AND deleted_at IS NULL AND status='indeterminate' AND error_code=$3
        AND created_at<=NOW()-$4::BIGINT*INTERVAL '1 second'`, id, voiceassets.CodeNotSubmitted, voiceassets.CodeVerificationPending, int64(olderThan/time.Second))
	return e
}

// CloneUsage counts Used the way a claim does, so a refusal and its numbers agree.
func (r *organizationVoiceAssetRepository) CloneUsage(ctx context.Context, o mediatasks.Owner) (voiceassets.SlotUsage, error) {
	var u voiceassets.SlotUsage
	e := r.db.QueryRowContext(ctx, `SELECT
        COALESCE((SELECT total_slots FROM organization_voice_slot_policies WHERE user_id=$1),0),
        (SELECT COUNT(*) FROM organization_voice_speaker_slots s JOIN organization_voice_assets h ON h.id=s.asset_id WHERE h.user_id=$1),
        (SELECT COUNT(*) FROM organization_voice_speaker_slots s JOIN organization_voice_assets h ON h.id=s.asset_id WHERE h.user_id=$1 AND h.actor_id=$2 AND h.deleted_at IS NULL),
        COUNT(*) FILTER (WHERE remaining_trainings=0 OR retired_reason=$3),
        COUNT(*) FILTER (WHERE retired_at IS NOT NULL AND remaining_trainings IS DISTINCT FROM 0 AND retired_reason IS DISTINCT FROM $3)
        FROM organization_voice_speaker_slots WHERE allocated_user_id=$1 AND asset_id IS NULL`, o.UserID, o.ActorID, voiceassets.RetireExhausted).Scan(&u.Total, &u.Used, &u.Mine, &u.Exhausted, &u.Retired)
	return u, e
}
func (r *organizationVoiceAssetRepository) CloneState(ctx context.Context, o mediatasks.Owner, slots []voiceassets.Slot) (voiceassets.CloneState, error) {
	var total int64
	err := r.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT total_slots FROM organization_voice_slot_policies WHERE user_id=$1),0)`, o.UserID).Scan(&total)
	if err != nil {
		return "", err
	}
	if total <= 0 {
		return voiceassets.CloneDisabled, nil
	}
	var free bool
	err = r.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM organization_voice_speaker_slots s JOIN organization_voice_assets h ON h.id=s.asset_id WHERE h.user_id=$2)<$3
        AND EXISTS(
        SELECT 1 FROM jsonb_to_recordset($1::jsonb) AS c(account_id BIGINT,speaker_id TEXT)
        JOIN organization_voice_speaker_slots s USING(account_id,speaker_id)
        WHERE s.asset_id IS NULL AND s.allocated_user_id=$2 AND s.`+usableVoiceSlot+`)`, voiceSlotsJSON(voiceassets.SortedSlots(slots)), o.UserID, total).Scan(&free)
	if err != nil {
		return "", err
	}
	if !free {
		return voiceassets.CloneSlotUnavailable, nil
	}
	return voiceassets.CloneAvailable, nil
}
