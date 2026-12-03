package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// inventoryTestDB is the reconcile fixture plus organization identity on users.
func inventoryTestDB(t *testing.T) (*sql.DB, *organizationVoiceAssetRepository) {
	t.Helper()
	db, store := reconcileTestDB(t)
	_, err := db.Exec(`ALTER TABLE users ADD COLUMN organization_id TEXT NOT NULL DEFAULT '', ADD COLUMN organization_issuer TEXT NOT NULL DEFAULT '', ADD COLUMN organization_environment TEXT NOT NULL DEFAULT '';
        UPDATE users SET organization_id='college',organization_issuer='wemoreai-ops',organization_environment='test' WHERE id=1;
        UPDATE users SET organization_id='studio',organization_issuer='wemoreai-ops',organization_environment='test' WHERE id=2`)
	require.NoError(t, err)
	// The three fixture speakers start unreserved; the reconcile fixture lists more.
	return db, store
}

func importRequest(account int64, ids ...string) voiceassets.SlotImport {
	return voiceassets.SlotImport{RequestID: uuid.NewString(), AccountID: account, SpeakerIDs: ids, Reason: "buy 100"}
}

func TestVoiceInventoryListsMaskedSlotsAndCounts(t *testing.T) {
	db, store := inventoryTestDB(t)
	ctx := context.Background()
	// S_a: free for org 1; S_b: in use by org 1; S_c: free, unassigned; plus one of each other state.
	_, err := db.Exec(`UPDATE organization_voice_speaker_slots SET allocated_user_id=1 WHERE speaker_id IN ('S_a','S_b')`)
	require.NoError(t, err)
	assetID := uuid.NewString()
	_, err = db.Exec(`INSERT INTO organization_voice_assets(id,user_id,actor_id,group_id,kind,name,model,speaker_id,account_id,enabled,status) VALUES($1,1,$2,4,'clone','v','m','S_b',7,TRUE,'ready')`, assetID, uuid.NewString())
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET asset_id=$1,remaining_trainings=14 WHERE speaker_id='S_b'`, assetID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,remaining_trainings,last_synced_at) VALUES(7,'S_zero_left',0,NOW());
        INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,remaining_trainings,retired_at,retired_reason,allocated_user_id) VALUES(7,'S_gone_abcd',3,NOW(),'supplier_activated',2);
        INSERT INTO organization_voice_speaker_slots(account_id,speaker_id) VALUES(7,'S_never_checked')`)
	require.NoError(t, err)

	value, err := store.SlotInventory(ctx, voiceassets.InventoryFilter{Limit: 100}, true)
	require.NoError(t, err)
	require.Equal(t, voiceassets.InventoryCounts{Total: 6, Assigned: 3, Unassigned: 3, Allocatable: 1, InUse: 1, Exhausted: 1, Retired: 1, Unverified: 1, RemainingTrainings: 15 + 14 + 15 + 0}, *value.Counts)
	require.EqualValues(t, 6, value.Matched)
	states := map[string]int{}
	for _, slot := range value.Slots {
		states[slot.State]++
		require.Equal(t, 15, slot.MaxTrainings)
		require.Len(t, slot.Ref, 12)
	}
	require.Equal(t, map[string]int{"free": 2, "in_use": 1, "exhausted": 1, "retired": 1, "unverified": 1}, states)

	raw, err := json.Marshal(value)
	require.NoError(t, err)
	for _, secret := range []string{"S_a", "S_b", "S_c", "S_zero_left", "S_gone_abcd", "S_never_checked", "key-seven"} {
		require.NotContains(t, string(raw), secret)
	}
	require.Contains(t, string(raw), "S_****abcd·")

	// An organization sees only what is reserved for it, with its identity.
	mine, err := store.SlotInventory(ctx, voiceassets.InventoryFilter{UserID: 1, Limit: 100}, false)
	require.NoError(t, err)
	require.Nil(t, mine.Counts)
	require.Len(t, mine.Slots, 2)
	for _, slot := range mine.Slots {
		require.Equal(t, "college", slot.Organization.OrganizationID)
	}
	retired, err := store.SlotInventory(ctx, voiceassets.InventoryFilter{State: "retired", Limit: 10}, false)
	require.NoError(t, err)
	require.Len(t, retired.Slots, 1)
	require.Equal(t, "supplier_activated", retired.Slots[0].RetiredReason)
	require.Equal(t, "studio", retired.Slots[0].Organization.OrganizationID)
	pool, err := store.SlotInventory(ctx, voiceassets.InventoryFilter{Assignment: "unassigned", Limit: 2, Offset: 1}, false)
	require.NoError(t, err)
	require.EqualValues(t, 3, pool.Matched)
	require.Len(t, pool.Slots, 2)
	for _, slot := range pool.Slots {
		require.Nil(t, slot.Organization)
	}
}

func TestVoiceImportAddsUnassignedSpeakersAndRecordsOneAuditRow(t *testing.T) {
	db, store := inventoryTestDB(t)
	ctx := context.Background()
	change := importRequest(7, "S_new1_aaaa", " S_new2_bbbb ", "S_new1_aaaa", "not-a-speaker", "S_a", "S_"+strings.Repeat("x", 121))
	result, added, replay, err := store.ImportSlots(ctx, change, 9)
	require.NoError(t, err)
	require.False(t, replay)
	require.Equal(t, 6, result.Submitted)
	require.Equal(t, 2, result.Imported)
	require.Equal(t, 1, result.Duplicate)
	require.Equal(t, 2, result.Invalid)
	require.Equal(t, 1, result.AlreadyPresent)
	require.ElementsMatch(t, []voiceassets.Slot{{AccountID: 7, SpeakerID: "S_new1_aaaa"}, {AccountID: 7, SpeakerID: "S_new2_bbbb"}}, added)
	require.Equal(t, []voiceassets.ImportLine{
		{Index: 1, Label: voiceassets.MaskSpeaker("S_new1_aaaa"), Status: "imported"}, {Index: 2, Label: voiceassets.MaskSpeaker("S_new2_bbbb"), Status: "imported"},
		{Index: 3, Label: voiceassets.MaskSpeaker("S_new1_aaaa"), Status: "duplicate"}, {Index: 4, Status: "invalid"},
		{Index: 5, Label: voiceassets.MaskSpeaker("S_a"), Status: "already_present"}, {Index: 6, Status: "invalid"},
	}, result.Lines)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "S_new1_aaaa")
	require.NotContains(t, string(raw), "not-a-speaker")

	// Imported speakers belong to nobody and are not usable until verified.
	var owner sql.NullInt64
	var remaining sql.NullInt64
	var imported bool
	require.NoError(t, db.QueryRow(`SELECT allocated_user_id,remaining_trainings,imported_at IS NOT NULL FROM organization_voice_speaker_slots WHERE speaker_id='S_new1_aaaa'`).Scan(&owner, &remaining, &imported))
	require.False(t, owner.Valid)
	require.False(t, remaining.Valid)
	require.True(t, imported)
	require.NoError(t, db.QueryRow(`SELECT imported_at IS NOT NULL FROM organization_voice_speaker_slots WHERE speaker_id='S_a'`).Scan(&imported))
	require.False(t, imported, "a speaker already on record is left as it was")

	// The audit row names the actor and counts, and holds only masked labels.
	var actor int64
	var submitted, imports int
	var receipt string
	require.NoError(t, db.QueryRow(`SELECT actor_user_id,submitted,imported,receipt::text FROM organization_voice_slot_imports WHERE request_id=$1`, change.RequestID).Scan(&actor, &submitted, &imports, &receipt))
	require.EqualValues(t, 9, actor)
	require.Equal(t, 6, submitted)
	require.Equal(t, 2, imports)
	require.NotContains(t, receipt, "S_new1_aaaa")

	// The same request replays; a different body under its ID is refused.
	again, added, replay, err := store.ImportSlots(ctx, change, 9)
	require.NoError(t, err)
	require.True(t, replay)
	require.Empty(t, added)
	require.Equal(t, result, again)
	changed := change
	changed.SpeakerIDs = []string{"S_other"}
	_, _, _, err = store.ImportSlots(ctx, changed, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotIdempotency)

	// An account that is not an active speech supplier cannot hold speakers.
	for _, account := range []int64{8, 9, 10, 404} {
		_, _, _, err = store.ImportSlots(ctx, importRequest(account, "S_zzzz"), 9)
		require.ErrorIs(t, err, voiceassets.ErrSlotAccount, "account %d", account)
	}
	var rows int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM organization_voice_speaker_slots WHERE speaker_id='S_zzzz'`).Scan(&rows))
	require.Zero(t, rows)
	// A speaker present under another account is not imported a second time.
	_, err = db.Exec(`UPDATE accounts SET extra='{"media_provider":"volcengine_speech"}',credentials='{"api_key":"k","base_url":"https://openspeech.bytedance.com"}' WHERE id=9; UPDATE accounts SET status='active' WHERE id=9`)
	require.NoError(t, err)
	other, _, _, err := store.ImportSlots(ctx, importRequest(9, "S_new1_aaaa"), 9)
	require.NoError(t, err)
	require.Equal(t, 1, other.AlreadyPresent)
	require.Zero(t, other.Imported)
}

func TestVoiceImportVerifiesNewSpeakersThenTheyCanBeAssigned(t *testing.T) {
	db, store := inventoryTestDB(t)
	ctx := context.Background()
	// Start clean: only the speakers this import brings.
	_, err := db.Exec(`DELETE FROM organization_voice_speaker_slots; UPDATE accounts SET extra='{"media_provider":"volcengine_speech"}' WHERE id=7`)
	require.NoError(t, err)
	supplier := &reconcileSupplier{keys: map[string]int{}, answers: map[string]voiceassets.TrainingResult{}}
	ten, fifteen := 10, 15
	zero := 0
	supplier.answers["S_fresh1"] = voiceassets.TrainingResult{Status: "untrained", Remaining: &fifteen}
	supplier.answers["S_fresh2"] = voiceassets.TrainingResult{Status: "untrained", Remaining: &ten}
	supplier.answers["S_used"] = voiceassets.TrainingResult{Status: "ready", Activated: true, Remaining: &zero}
	service := &voiceassets.Service{Store: store, Supplier: supplier}

	// Speakers that were already on record must not be asked about again.
	_, err = db.Exec(`INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,remaining_trainings) VALUES(7,'S_old',15)`)
	require.NoError(t, err)
	change := importRequest(7, "S_fresh1", "S_fresh2", "S_used", "S_old", "S_lost")
	result, err := service.ImportSlots(ctx, change, 9)
	require.NoError(t, err)
	require.Equal(t, 4, result.Imported)
	require.NotNil(t, result.Reconcile)
	require.Equal(t, voiceassets.ImportReconcile{Verified: 3, Unconfirmed: 1, Activated: 1}, *result.Reconcile)
	require.Equal(t, 4, supplier.asked)
	require.Equal(t, map[string]int{"key-seven": 4}, supplier.keys)

	var stored voiceassets.ImportResult
	var receipt []byte
	require.NoError(t, db.QueryRow(`SELECT receipt FROM organization_voice_slot_imports WHERE request_id=$1`, change.RequestID).Scan(&receipt))
	require.NoError(t, json.Unmarshal(receipt, &stored))
	require.Equal(t, result.Reconcile, stored.Reconcile)
	replayed, err := service.ImportSlots(ctx, change, 9)
	require.NoError(t, err)
	require.Equal(t, 4, supplier.asked, "a replay asks the supplier nothing")
	require.Equal(t, result.Reconcile, replayed.Reconcile)

	rows := map[string]string{}
	rs, err := db.Query(`SELECT speaker_id,COALESCE(remaining_trainings::text,'-'),retired_reason FROM organization_voice_speaker_slots`)
	require.NoError(t, err)
	for rs.Next() {
		var speaker, remaining, reason string
		require.NoError(t, rs.Scan(&speaker, &remaining, &reason))
		rows[speaker] = remaining + "/" + reason
	}
	require.NoError(t, rs.Err())
	_ = rs.Close()
	require.Equal(t, map[string]string{"S_fresh1": "15/", "S_fresh2": "10/", "S_used": "0/supplier_activated", "S_old": "15/", "S_lost": "-/"}, rows)

	// Submitting the batch again asks only about the speaker nobody answered for.
	before := supplier.asked
	late := 12
	supplier.answers["S_lost"] = voiceassets.TrainingResult{Status: "untrained", Remaining: &late}
	second := importRequest(7, "S_fresh1", "S_fresh2", "S_used", "S_old", "S_lost")
	again, err := service.ImportSlots(ctx, second, 9)
	require.NoError(t, err)
	require.Zero(t, again.Imported)
	require.Equal(t, 5, again.AlreadyPresent)
	require.Equal(t, voiceassets.ImportReconcile{Verified: 1}, *again.Reconcile)
	require.Equal(t, before+1, supplier.asked)
	var lost int
	require.NoError(t, db.QueryRow(`SELECT remaining_trainings FROM organization_voice_speaker_slots WHERE speaker_id='S_lost'`).Scan(&lost))
	require.Equal(t, 12, lost)
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=NULL,last_synced_at=NULL WHERE speaker_id='S_lost'`)
	require.NoError(t, err)

	// The routes offer imported speakers; assignment takes the verified ones only.
	slots := []voiceassets.Slot{{AccountID: 7, SpeakerID: "S_fresh1"}, {AccountID: 7, SpeakerID: "S_fresh2"}, {AccountID: 7, SpeakerID: "S_used"}, {AccountID: 7, SpeakerID: "S_lost"}}
	imported, err := store.ImportedSlots(ctx, 7)
	require.NoError(t, err)
	require.Len(t, imported, 4)
	summary, err := store.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.EqualValues(t, 2, summary.Allocatable)

	got, err := store.AssignSlots(ctx, 1, slots, voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 1, ExpectedVersion: 0, Count: 2, Reason: "first batch"}, 9)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Total)
	require.EqualValues(t, 2, got.Available)
	require.EqualValues(t, 1, got.Version)
	// A third is not there: S_used is retired and S_lost is unverified.
	_, err = store.AssignSlots(ctx, 1, slots, voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 1, ExpectedVersion: 1, Count: 1, Reason: "too many"}, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotInventory)
}

func TestVoiceAssignAddsToTheTotalAndIsAuditedAndIdempotent(t *testing.T) {
	db, store := inventoryTestDB(t)
	ctx := context.Background()
	slots := voiceInventory()
	_, err := db.Exec(`UPDATE accounts SET extra='{"media_provider":"volcengine_speech","voice_clone_speaker_ids":["S_a","S_b","S_c"]}' WHERE id=7`)
	require.NoError(t, err)

	first := voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 1, ExpectedVersion: 0, Count: 1, Reason: "grant one"}
	one, err := store.AssignSlots(ctx, 1, slots, first, 9)
	require.NoError(t, err)
	require.EqualValues(t, 1, one.Total)
	second := voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 1, ExpectedVersion: 1, Count: 2, Reason: "grant two"}
	three, err := store.AssignSlots(ctx, 1, slots, second, 9)
	require.NoError(t, err)
	require.EqualValues(t, 3, three.Total)
	require.EqualValues(t, 2, three.Version)

	// A retry after the version moved on returns the same receipt, not a conflict.
	again, err := store.AssignSlots(ctx, 1, slots, second, 9)
	require.NoError(t, err)
	require.Equal(t, three, again)
	require.EqualValues(t, 3, again.Total, "the retry did not add another two")

	// Same ID with another count, or reused by a set, is refused.
	changed := second
	changed.Count = 1
	_, err = store.AssignSlots(ctx, 1, slots, changed, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotIdempotency)
	_, err = store.SetSlots(ctx, 1, slots, voiceassets.SlotChange{RequestID: second.RequestID, ExpectedUserID: 1, ExpectedVersion: 2, Total: 3, Reason: "grant two"}, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotIdempotency)

	// A stale expected version, a wrong organization and an empty pool are refused.
	_, err = store.AssignSlots(ctx, 1, slots, voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 1, ExpectedVersion: 1, Count: 1, Reason: "stale"}, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotVersion)
	_, err = store.AssignSlots(ctx, 1, slots, voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 2, ExpectedVersion: 2, Count: 1, Reason: "who"}, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotIdentity)
	_, err = store.AssignSlots(ctx, 1, slots, voiceassets.SlotAssign{RequestID: uuid.NewString(), ExpectedUserID: 1, ExpectedVersion: 2, Count: 1, Reason: "empty"}, 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotInventory)

	// Both changes are in the change log, with who, when it moved and why.
	rows, err := db.Query(`SELECT kind,actor_user_id,before_total,after_total,version,reason FROM organization_voice_slot_changes WHERE user_id=1 ORDER BY version`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var kind, reason string
		var actor, before, after, version int64
		require.NoError(t, rows.Scan(&kind, &actor, &before, &after, &version, &reason))
		got = append(got, fmt.Sprintf("%s/%d/%d>%d/v%d/%s", kind, actor, before, after, version, reason))
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"assign/9/0>1/v1/grant one", "assign/9/1>3/v2/grant two"}, got)
}
