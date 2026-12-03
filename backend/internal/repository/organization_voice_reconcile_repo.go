package repository

import (
	"context"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
)

var _ voiceassets.ReconcileStore = (*organizationVoiceAssetRepository)(nil)

// ReconcileInventory lists the supplier accounts that serve voice cloning with
// every speaker they name, plus speakers already on record for them. Only
// accounts routed to the speech supplier are listed, so no other account's key is
// ever sent to it. It writes nothing.
func (r *organizationVoiceAssetRepository) ReconcileInventory(ctx context.Context) ([]voiceassets.ReconcileAccount, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id,COALESCE(credentials->>'api_key',''),extra FROM accounts
        WHERE status='active' AND deleted_at IS NULL AND platform='openai' AND type='apikey'
        AND extra->>'media_provider'='volcengine_speech' AND rtrim(COALESCE(credentials->>'base_url',''),'/')='https://openspeech.bytedance.com'
        AND COALESCE(credentials->>'api_key','')<>'' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type found struct {
		id    int64
		key   string
		extra map[string]any
	}
	var accounts []found
	for rows.Next() {
		var f found
		var raw []byte
		if err = rows.Scan(&f.id, &f.key, &raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if json.Unmarshal(raw, &f.extra) != nil {
			continue
		}
		accounts = append(accounts, f)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	out := make([]voiceassets.ReconcileAccount, 0, len(accounts))
	for _, f := range accounts {
		slots := voiceassets.AllConfiguredSlots(f.id, f.extra)
		recorded, err := r.db.QueryContext(ctx, `SELECT speaker_id FROM organization_voice_speaker_slots WHERE account_id=$1`, f.id)
		if err != nil {
			return nil, err
		}
		for recorded.Next() {
			var speaker string
			if err = recorded.Scan(&speaker); err != nil {
				_ = recorded.Close()
				return nil, err
			}
			slots = append(slots, voiceassets.Slot{AccountID: f.id, SpeakerID: speaker})
		}
		err = recorded.Err()
		_ = recorded.Close()
		if err != nil {
			return nil, err
		}
		item := voiceassets.ReconcileAccount{Provider: mediatasks.Provider{AccountID: f.id, Kind: mediatasks.Audio, Key: f.key}}
		for _, slot := range voiceassets.SortedSlots(slots) {
			item.Speakers = append(item.Speakers, slot.SpeakerID)
		}
		out = append(out, item)
	}
	return out, nil
}

// RecordSupplierFacts stores what the supplier reported. The count only ever goes
// down: a reply that raced a training cannot raise it. An activated speaker is
// retired, and so is a free one with nothing left; a held one keeps serving its
// voice and retires when that voice is deleted.
func (r *organizationVoiceAssetRepository) RecordSupplierFacts(ctx context.Context, accountID int64, speaker string, facts voiceassets.SupplierFacts) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `INSERT INTO organization_voice_speaker_slots(account_id,speaker_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, accountID, speaker); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE organization_voice_speaker_slots SET
        remaining_trainings=LEAST(COALESCE(remaining_trainings,$3::INTEGER),$3::INTEGER),
        last_synced_at=NOW(),
        retired_reason=CASE WHEN retired_at IS NOT NULL THEN retired_reason
            WHEN $4::BOOLEAN THEN $5 WHEN $3::INTEGER=0 AND asset_id IS NULL THEN $6 ELSE retired_reason END,
        retired_at=CASE WHEN retired_at IS NOT NULL THEN retired_at
            WHEN $4::BOOLEAN OR ($3::INTEGER=0 AND asset_id IS NULL) THEN NOW() END
        WHERE account_id=$1 AND speaker_id=$2`, accountID, speaker, facts.Remaining, facts.Activated, voiceassets.RetireActivated, voiceassets.RetireExhausted)
	if err != nil {
		return err
	}
	return tx.Commit()
}
