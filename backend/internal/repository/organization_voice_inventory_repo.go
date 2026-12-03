package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
)

var (
	_ voiceassets.InventoryStore     = (*organizationVoiceAssetRepository)(nil)
	_ voiceassets.ImportedSlotSource = (*organizationVoiceAssetRepository)(nil)
)

// voiceSlotState names a slot's state. A slot held by a voice is in use even when
// it has no trainings left: its last voice keeps working until it is deleted.
const voiceSlotState = `CASE WHEN s.asset_id IS NOT NULL THEN 'in_use'
    WHEN s.retired_at IS NOT NULL THEN 'retired'
    WHEN s.remaining_trainings IS NULL THEN 'unverified'
    WHEN s.remaining_trainings=0 THEN 'exhausted'
    ELSE 'free' END`

// SlotInventory lists slots without ever selecting a speaker's name into a
// response: callers get a reference and a masked label only.
func (r *organizationVoiceAssetRepository) SlotInventory(ctx context.Context, f voiceassets.InventoryFilter, withCounts bool) (*voiceassets.Inventory, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out := &voiceassets.Inventory{Limit: f.Limit, Offset: f.Offset, Slots: []voiceassets.SlotDetail{}}
	if withCounts {
		counts := new(voiceassets.InventoryCounts)
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*),
            COUNT(*) FILTER (WHERE allocated_user_id IS NOT NULL),
            COUNT(*) FILTER (WHERE allocated_user_id IS NULL),
            COUNT(*) FILTER (WHERE allocated_user_id IS NULL AND state='free'),
            COUNT(*) FILTER (WHERE state='in_use'),
            COUNT(*) FILTER (WHERE state='exhausted'),
            COUNT(*) FILTER (WHERE state='retired'),
            COUNT(*) FILTER (WHERE state='unverified'),
            COALESCE(SUM(remaining_trainings) FILTER (WHERE retired_at IS NULL),0)
            FROM (SELECT s.allocated_user_id,s.retired_at,s.remaining_trainings,`+voiceSlotState+` AS state FROM organization_voice_speaker_slots s) t`).Scan(
			&counts.Total, &counts.Assigned, &counts.Unassigned, &counts.Allocatable, &counts.InUse, &counts.Exhausted, &counts.Retired, &counts.Unverified, &counts.RemainingTrainings)
		if err != nil {
			return nil, err
		}
		out.Counts = counts
	}
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if f.UserID > 0 {
		where = append(where, "s.allocated_user_id="+arg(f.UserID))
	}
	switch f.Assignment {
	case "assigned":
		where = append(where, "s.allocated_user_id IS NOT NULL")
	case "unassigned":
		where = append(where, "s.allocated_user_id IS NULL")
	}
	if f.State != "" {
		where = append(where, "("+voiceSlotState+")="+arg(f.State))
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM organization_voice_speaker_slots s`+clause, args...).Scan(&out.Matched); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT s.account_id,s.speaker_id,`+voiceSlotState+`,s.allocated_user_id,s.remaining_trainings,s.retired_reason,s.last_synced_at,
        COALESCE(u.organization_id,''),COALESCE(u.organization_issuer,''),COALESCE(u.organization_environment,'')
        FROM organization_voice_speaker_slots s LEFT JOIN users u ON u.id=s.allocated_user_id`+clause+
		fmt.Sprintf(` ORDER BY s.allocated_user_id NULLS LAST,s.account_id,s.speaker_id LIMIT %s OFFSET %s`, arg(f.Limit), arg(f.Offset)), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var speakers []string
	for rows.Next() {
		var (
			d         voiceassets.SlotDetail
			speaker   string
			owner     sql.NullInt64
			remaining sql.NullInt32
			synced    sql.NullTime
			org       voiceassets.SlotOrganization
		)
		if err = rows.Scan(&d.AccountID, &speaker, &d.State, &owner, &remaining, &d.RetiredReason, &synced, &org.OrganizationID, &org.OrganizationIssuer, &org.OrganizationEnvironment); err != nil {
			return nil, err
		}
		d.Ref, d.MaxTrainings = voiceassets.SlotRef(d.AccountID, speaker), voiceassets.MaxTrainingsPerSlot
		speakers = append(speakers, speaker)
		if remaining.Valid {
			v := int(remaining.Int32)
			d.RemainingTrainings = &v
		}
		if synced.Valid {
			v := synced.Time.UTC()
			d.LastSyncedAt = &v
		}
		if owner.Valid {
			d.Organization = &org
		}
		out.Slots = append(out.Slots, d)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// Labels are made over the whole page so that no two rows share one.
	labels := voiceassets.MaskSpeakers(speakers)
	for i := range out.Slots {
		out.Slots[i].Label = labels[speakers[i]]
	}
	return out, nil
}

// ImportedSlots lists the speakers imported for one supplier account.
func (r *organizationVoiceAssetRepository) ImportedSlots(ctx context.Context, accountID int64) ([]voiceassets.Slot, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT speaker_id FROM organization_voice_speaker_slots WHERE account_id=$1 AND imported_at IS NOT NULL ORDER BY speaker_id LIMIT 1000`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []voiceassets.Slot
	for rows.Next() {
		slot := voiceassets.Slot{AccountID: accountID}
		if err = rows.Scan(&slot.SpeakerID); err != nil {
			return nil, err
		}
		out = append(out, slot)
	}
	return out, rows.Err()
}

// ImportSlots adds speakers to the inventory, unreserved, and records one audit
// row naming them only by masked label. A speaker already on record, under any
// account, is left as it is; an imported one the supplier never answered for is
// returned again so that the batch can be verified a second time.
func (r *organizationVoiceAssetRepository) ImportSlots(ctx context.Context, change voiceassets.SlotImport, actorID int64) (*voiceassets.ImportResult, []voiceassets.Slot, bool, error) {
	if err := change.Validate(); err != nil {
		return nil, nil, false, err
	}
	if actorID <= 0 {
		return nil, nil, false, voiceassets.ErrSlotRequest
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Two attempts with one request ID take turns, so the second sees the receipt.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('voice-slot-import:'||$1::text,0))`, change.RequestID); err != nil {
		return nil, nil, false, err
	}
	var digest string
	var receipt []byte
	err = tx.QueryRowContext(ctx, `SELECT digest,receipt FROM organization_voice_slot_imports WHERE request_id=$1`, change.RequestID).Scan(&digest, &receipt)
	if err == nil {
		if digest != change.Digest() {
			return nil, nil, false, voiceassets.ErrSlotIdempotency
		}
		value := new(voiceassets.ImportResult)
		if err = json.Unmarshal(receipt, value); err != nil {
			return nil, nil, false, err
		}
		return value, nil, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, false, err
	}
	// Only an active speech supplier account can hold prepaid speakers; the same
	// test decides which accounts reconciliation sends a key to.
	var account int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM accounts
        WHERE id=$1 AND status='active' AND deleted_at IS NULL AND platform='openai' AND type='apikey'
        AND extra->>'media_provider'='volcengine_speech' AND rtrim(COALESCE(credentials->>'base_url',''),'/')='https://openspeech.bytedance.com'
        AND COALESCE(credentials->>'api_key','')<>'' FOR SHARE`, change.AccountID).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, false, voiceassets.ErrSlotAccount
	}
	if err != nil {
		return nil, nil, false, err
	}

	valid, lines := voiceassets.ParseImport(change.SpeakerIDs)
	result := &voiceassets.ImportResult{RequestID: change.RequestID, AccountID: change.AccountID, Submitted: len(change.SpeakerIDs)}
	var added []voiceassets.Slot
	for _, entry := range valid {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_voice_speaker_slots WHERE speaker_id=$1)`, entry.SpeakerID).Scan(&exists); err != nil {
			return nil, nil, false, err
		}
		line := voiceassets.ImportLine{Index: entry.Index, Label: entry.Label, Status: voiceassets.ImportAlreadyPresent}
		if !exists {
			var res sql.Result
			res, err = tx.ExecContext(ctx, `INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,imported_at) VALUES($1,$2,NOW()) ON CONFLICT DO NOTHING`, change.AccountID, entry.SpeakerID)
			if err != nil {
				return nil, nil, false, err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				line.Status = voiceassets.ImportImported
				added = append(added, voiceassets.Slot{AccountID: change.AccountID, SpeakerID: entry.SpeakerID})
			}
		} else {
			// Submitting a batch again checks the speakers the supplier never answered for.
			var unverified bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_voice_speaker_slots
                WHERE account_id=$1 AND speaker_id=$2 AND imported_at IS NOT NULL AND remaining_trainings IS NULL AND retired_at IS NULL)`,
				change.AccountID, entry.SpeakerID).Scan(&unverified); err != nil {
				return nil, nil, false, err
			}
			if unverified {
				added = append(added, voiceassets.Slot{AccountID: change.AccountID, SpeakerID: entry.SpeakerID})
			}
		}
		lines = append(lines, line)
	}
	voiceassets.SortLines(lines)
	for _, line := range lines {
		switch line.Status {
		case voiceassets.ImportImported:
			result.Imported++
		case voiceassets.ImportInvalid:
			result.Invalid++
		case voiceassets.ImportDuplicate:
			result.Duplicate++
		case voiceassets.ImportAlreadyPresent:
			result.AlreadyPresent++
		}
	}
	result.Lines = lines
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, nil, false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO organization_voice_slot_imports(request_id,digest,actor_user_id,account_id,reason,submitted,imported,receipt) VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb)`,
		change.RequestID, change.Digest(), actorID, change.AccountID, change.Reason, result.Submitted, result.Imported, raw); err != nil {
		return nil, nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, false, err
	}
	return result, added, false, nil
}

// RecordImportReconcile adds the supplier check to an import's audit receipt.
func (r *organizationVoiceAssetRepository) RecordImportReconcile(ctx context.Context, requestID string, outcome voiceassets.ImportReconcile) error {
	raw, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `UPDATE organization_voice_slot_imports SET receipt=jsonb_set(receipt,'{reconcile}',$2::jsonb,TRUE),created_at=created_at WHERE request_id=$1`, requestID, raw)
	return err
}
