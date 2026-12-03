package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
)

// Recheck only non-secret inventory metadata while normal account updates are locked.
func configuredVoiceSlots(ctx context.Context, tx *sql.Tx, userID int64, candidates []voiceassets.Slot, lock bool) ([]voiceassets.Slot, error) {
	candidates = voiceassets.SortedSlots(candidates)
	out := make([]voiceassets.Slot, 0, len(candidates))
	var accountID int64
	allowed := map[voiceassets.Slot]bool{}
	for _, slot := range candidates {
		if slot.AccountID != accountID {
			accountID = slot.AccountID
			allowed = map[voiceassets.Slot]bool{}
			query := `SELECT extra FROM accounts WHERE id=$1 AND status='active' AND deleted_at IS NULL`
			if lock {
				query += ` FOR SHARE`
			}
			var raw []byte
			err := tx.QueryRowContext(ctx, query, accountID).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var extra map[string]any
			if json.Unmarshal(raw, &extra) != nil {
				continue
			}
			for _, configured := range voiceassets.ConfiguredSlots(accountID, userID, extra) {
				allowed[configured] = true
			}
			// Imported speakers are inventory by their own row, not by a list.
			imported, err := tx.QueryContext(ctx, `SELECT speaker_id FROM organization_voice_speaker_slots WHERE account_id=$1 AND imported_at IS NOT NULL`, accountID)
			if err != nil {
				return nil, err
			}
			for imported.Next() {
				var speaker string
				if err = imported.Scan(&speaker); err != nil {
					_ = imported.Close()
					return nil, err
				}
				allowed[voiceassets.Slot{AccountID: accountID, SpeakerID: speaker}] = true
			}
			err = imported.Err()
			_ = imported.Close()
			if err != nil {
				return nil, err
			}
		}
		if allowed[slot] {
			out = append(out, slot)
		}
	}
	return out, nil
}

func voiceSlotsJSON(slots []voiceassets.Slot) []byte {
	if slots == nil {
		slots = []voiceassets.Slot{}
	}
	raw, _ := json.Marshal(slots)
	return raw
}

func voiceSlotSummary(ctx context.Context, tx *sql.Tx, userID int64, slots []voiceassets.Slot) (*voiceassets.SlotSummary, error) {
	value := &voiceassets.SlotSummary{UserID: userID}
	err := tx.QueryRowContext(ctx, `SELECT managed,version,total_slots FROM organization_voice_slot_policies WHERE user_id=$1`, userID).Scan(&value.Managed, &value.Version, &value.Total)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Used means a speaker is held by an asset. Failed and indeterminate assets,
	// and deleted ones whose training never settled, still hold theirs.
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM organization_voice_speaker_slots s JOIN organization_voice_assets a ON a.id=s.asset_id WHERE a.user_id=$1`, userID).Scan(&value.Used); err != nil {
		return nil, err
	}
	// Without a policy the allowance is zero: cloning is disabled, not unlimited.
	if value.Managed && value.Total < value.Used {
		return nil, mediatasks.ErrUnavailable
	}
	// Reserved speakers by health. Only a free speaker with supplier trainings
	// left can start a clone, so only that counts as available, however large the
	// allowance is. A speaker never reconciled (NULL trainings) counts nowhere.
	err = tx.QueryRowContext(ctx, `SELECT
        COUNT(*) FILTER (WHERE asset_id IS NULL AND `+usableVoiceSlot+`),
        COUNT(*) FILTER (WHERE retired_at IS NULL AND remaining_trainings=0),
        COUNT(*) FILTER (WHERE retired_at IS NOT NULL),
        COALESCE(SUM(remaining_trainings) FILTER (WHERE retired_at IS NULL),0)
        FROM organization_voice_speaker_slots WHERE allocated_user_id=$1`, userID).Scan(&value.Available, &value.Exhausted, &value.Retired, &value.RemainingTrainings)
	if err != nil {
		return nil, err
	}
	if free := value.Total - value.Used; value.Available > free {
		value.Available = max(free, 0)
	}
	err = tx.QueryRowContext(ctx, `
        SELECT COUNT(*) FROM jsonb_to_recordset($1::jsonb) AS c(account_id BIGINT,speaker_id TEXT)
        JOIN organization_voice_speaker_slots s USING(account_id,speaker_id)
        WHERE s.asset_id IS NULL AND s.allocated_user_id IS NULL AND s.`+usableVoiceSlot, voiceSlotsJSON(slots)).Scan(&value.Allocatable)
	if err != nil {
		return nil, err
	}
	return value, nil
}

func (r *organizationVoiceAssetRepository) SlotSummary(ctx context.Context, userID int64, slots []voiceassets.Slot) (*voiceassets.SlotSummary, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND account_type='organization_service' AND deleted_at IS NULL)`, userID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, mediatasks.ErrNotFound
	}
	slots, err = configuredVoiceSlots(ctx, tx, userID, slots, false)
	if err != nil {
		return nil, err
	}
	value, err := voiceSlotSummary(ctx, tx, userID, slots)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return value, nil
}

type lockedVoiceSlot struct {
	voiceassets.Slot
	Claimed bool
	Owner   int64
	// Dead speakers can never be trained again and are not handed out.
	Dead bool
	// Verified speakers have supplier trainings known to be left. Only verified
	// inventory leaves the public pool; a reservation made earlier is kept.
	Verified bool
}

func (r *organizationVoiceAssetRepository) SetSlots(ctx context.Context, userID int64, slots []voiceassets.Slot, change voiceassets.SlotChange, actorID int64) (*voiceassets.SlotSummary, error) {
	if err := change.Validate(); err != nil {
		return nil, err
	}
	if change.ExpectedUserID != userID {
		return nil, voiceassets.ErrSlotIdentity
	}
	if actorID <= 0 {
		return nil, voiceassets.ErrSlotRequest
	}
	return r.changeSlots(ctx, userID, slots, slotChangeRequest{kind: "set", requestID: change.RequestID, digest: change.Digest(),
		expectedVersion: change.ExpectedVersion, reason: change.Reason,
		total: func(*voiceassets.SlotSummary) (int64, error) { return change.Total, nil }}, actorID)
}

// AssignSlots adds count reservations to what the organization already has.
func (r *organizationVoiceAssetRepository) AssignSlots(ctx context.Context, userID int64, slots []voiceassets.Slot, change voiceassets.SlotAssign, actorID int64) (*voiceassets.SlotSummary, error) {
	if err := change.Validate(); err != nil {
		return nil, err
	}
	if change.ExpectedUserID != userID {
		return nil, voiceassets.ErrSlotIdentity
	}
	if actorID <= 0 {
		return nil, voiceassets.ErrSlotRequest
	}
	return r.changeSlots(ctx, userID, slots, slotChangeRequest{kind: "assign", requestID: change.RequestID, digest: change.Digest(),
		expectedVersion: change.ExpectedVersion, reason: change.Reason,
		total: func(before *voiceassets.SlotSummary) (int64, error) {
			if before.Total+change.Count > 1_000_000_000 {
				return 0, voiceassets.ErrSlotRequest
			}
			return before.Total + change.Count, nil
		}}, actorID)
}

// slotChangeRequest is one reservation change: how it is recorded and how the new
// total follows from the organization's state when the change is applied.
type slotChangeRequest struct {
	kind            string
	requestID       string
	digest          string
	expectedVersion int64
	reason          string
	total           func(before *voiceassets.SlotSummary) (int64, error)
}

func (r *organizationVoiceAssetRepository) changeSlots(ctx context.Context, userID int64, slots []voiceassets.Slot, change slotChangeRequest, actorID int64) (*voiceassets.SlotSummary, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var owner int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=$1 AND account_type='organization_service' AND deleted_at IS NULL FOR UPDATE`, userID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mediatasks.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	var digest string
	var receipt []byte
	err = tx.QueryRowContext(ctx, `SELECT digest,receipt FROM organization_voice_slot_changes WHERE user_id=$1 AND request_id=$2`, userID, change.requestID).Scan(&digest, &receipt)
	if err == nil {
		if digest != change.digest {
			return nil, voiceassets.ErrSlotIdempotency
		}
		value := new(voiceassets.SlotSummary)
		if err = json.Unmarshal(receipt, value); err != nil {
			return nil, err
		}
		return value, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	slots, err = configuredVoiceSlots(ctx, tx, userID, slots, true)
	if err != nil {
		return nil, err
	}
	before, err := voiceSlotSummary(ctx, tx, userID, slots)
	if err != nil {
		return nil, err
	}
	if change.expectedVersion != before.Version {
		return nil, voiceassets.ErrSlotVersion
	}
	wanted, err := change.total(before)
	if err != nil {
		return nil, err
	}
	if wanted < before.Used {
		return nil, voiceassets.ErrSlotBelowUsed
	}

	rows, err := tx.QueryContext(ctx, `SELECT s.account_id,s.speaker_id
        FROM organization_voice_speaker_slots s LEFT JOIN organization_voice_assets a ON a.id=s.asset_id
        WHERE s.allocated_user_id=$1 OR a.user_id=$1`, userID)
	if err != nil {
		return nil, err
	}
	all := append([]voiceassets.Slot{}, slots...)
	for rows.Next() {
		var slot voiceassets.Slot
		if err = rows.Scan(&slot.AccountID, &slot.SpeakerID); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, slot)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var locked []lockedVoiceSlot
	// Include historical claims before taking any inventory lock, so inserts and
	// existing rows use the same global order as every clone claim.
	for _, pair := range voiceassets.SortedSlots(all) {
		_, err = tx.ExecContext(ctx, `INSERT INTO organization_voice_speaker_slots(account_id,speaker_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, pair.AccountID, pair.SpeakerID)
		if err != nil {
			return nil, err
		}
		var slot lockedVoiceSlot
		slot.Slot = pair
		err = tx.QueryRowContext(ctx, `SELECT s.asset_id IS NOT NULL,COALESCE(s.allocated_user_id,a.user_id,0),
            s.retired_at IS NOT NULL OR COALESCE(s.remaining_trainings,-1)=0,
            s.retired_at IS NULL AND COALESCE(s.remaining_trainings,0)>0
            FROM organization_voice_speaker_slots s LEFT JOIN organization_voice_assets a ON a.id=s.asset_id
            WHERE s.account_id=$1 AND s.speaker_id=$2 FOR UPDATE OF s`, pair.AccountID, pair.SpeakerID).Scan(&slot.Claimed, &slot.Owner, &slot.Dead, &slot.Verified)
		if err != nil {
			return nil, err
		}
		locked = append(locked, slot)
	}
	eligible := map[voiceassets.Slot]bool{}
	for _, slot := range slots {
		eligible[slot] = true
	}
	keep := map[voiceassets.Slot]bool{}
	var claimed int64
	for _, slot := range locked {
		if slot.Owner == userID && slot.Claimed {
			keep[slot.Slot] = true
			claimed++
		}
	}
	if claimed != before.Used {
		return nil, mediatasks.ErrUnavailable
	}
	for _, slot := range locked {
		if int64(len(keep)) < wanted && slot.Owner == userID && !slot.Claimed && !slot.Dead {
			keep[slot.Slot] = true
		}
	}
	for _, slot := range locked {
		if int64(len(keep)) < wanted && slot.Owner == 0 && !slot.Claimed && slot.Verified && eligible[slot.Slot] {
			keep[slot.Slot] = true
		}
	}
	if int64(len(keep)) != wanted {
		return nil, voiceassets.ErrSlotInventory
	}
	for _, slot := range locked {
		if keep[slot.Slot] {
			_, err = tx.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET allocated_user_id=$3 WHERE account_id=$1 AND speaker_id=$2`, slot.AccountID, slot.SpeakerID, userID)
		} else if slot.Owner == userID && !slot.Claimed && !slot.Dead {
			// A retired speaker stays on record with its organization.
			_, err = tx.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET allocated_user_id=NULL WHERE account_id=$1 AND speaker_id=$2 AND asset_id IS NULL`, slot.AccountID, slot.SpeakerID)
		}
		if err != nil {
			return nil, err
		}
	}
	version := before.Version + 1
	_, err = tx.ExecContext(ctx, `INSERT INTO organization_voice_slot_policies(user_id,managed,total_slots,version) VALUES($1,TRUE,$2,$3)
        ON CONFLICT(user_id) DO UPDATE SET total_slots=EXCLUDED.total_slots,version=EXCLUDED.version,updated_at=NOW()`, userID, wanted, version)
	if err != nil {
		return nil, err
	}
	value, err := voiceSlotSummary(ctx, tx, userID, slots)
	if err != nil {
		return nil, err
	}
	value.RequestID = change.requestID
	receipt, err = json.Marshal(value)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO organization_voice_slot_changes(user_id,request_id,digest,actor_user_id,reason,before_total,after_total,version,receipt,kind) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10)`, userID, change.requestID, change.digest, actorID, change.reason, before.Total, value.Total, value.Version, receipt, change.kind)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return value, nil
}
