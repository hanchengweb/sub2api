package repository

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func voiceSlotRow(t *testing.T, db *sql.DB, speaker string) (owner sql.NullInt64, remaining sql.NullInt64, retired bool, reason string, held bool) {
	t.Helper()
	require.NoError(t, db.QueryRow(`SELECT allocated_user_id,remaining_trainings,retired_at IS NOT NULL,retired_reason,asset_id IS NOT NULL FROM organization_voice_speaker_slots WHERE account_id=7 AND speaker_id=$1`, speaker).Scan(&owner, &remaining, &retired, &reason, &held))
	return
}

func TestVoiceCloneIsDisabledUntilAnAllowanceExists(t *testing.T) {
	db, store, manager := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	owner := mediatasks.Owner{UserID: 1, GroupID: 4, ActorID: uuid.NewString()}

	// No policy row: the verified, unreserved inventory is not available to borrow.
	state, err := store.CloneState(ctx, owner, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneDisabled, state)
	_, _, err = store.ClaimClone(ctx, voiceClaim(1), slots)
	require.ErrorIs(t, err, voiceassets.ErrCloneDisabled)
	summary, err := manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.False(t, summary.Managed)
	require.Zero(t, summary.Total)
	require.Zero(t, summary.Available)

	// A policy of zero is the same, even when a speaker is already reserved.
	voiceReserve(t, db, 1, 0, "S_a")
	state, err = store.CloneState(ctx, owner, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneDisabled, state)
	_, _, err = store.ClaimClone(ctx, voiceClaim(1), slots)
	require.ErrorIs(t, err, voiceassets.ErrCloneDisabled)
	summary, err = manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.Zero(t, summary.Available, "a reservation under a zero allowance is not available")

	// An enabled organization can clone; once full it is "unavailable", not "disabled".
	voiceReserve(t, db, 1, 1, "S_a")
	state, err = store.CloneState(ctx, owner, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneAvailable, state)
	claimed, created, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, "S_a", claimed.SpeakerID)
	state, err = store.CloneState(ctx, owner, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneSlotUnavailable, state)
	_, _, err = store.ClaimClone(ctx, voiceClaim(1), slots)
	require.ErrorIs(t, err, voiceassets.ErrNoSlot)

	// Another organization stays disabled throughout.
	_, _, err = store.ClaimClone(ctx, voiceClaim(2), slots)
	require.ErrorIs(t, err, voiceassets.ErrCloneDisabled)
}

func TestVoiceAllowanceCapsHoldingsEvenWithMoreReservedSpeakers(t *testing.T) {
	db, store, _ := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 2, "S_a", "S_b", "S_c")
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			_, created, err := store.ClaimClone(ctx, voiceClaim(1), slots)
			if err == nil && created {
				ok.Add(1)
			} else if err != nil && !errors.Is(err, voiceassets.ErrNoSlot) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 2, ok.Load(), "total_slots is a hard cap")
}

func TestVoiceDeleteKeepsReservationAndNeverRestoresTrainings(t *testing.T) {
	db, store, manager := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 1, "S_a")
	clone, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	left := 14
	clone.Status, clone.Remaining = "ready", &left
	require.NoError(t, store.UpdateTraining(ctx, clone))

	require.NoError(t, store.Delete(ctx, clone.Owner, clone.ID))
	owner, remaining, retired, _, held := voiceSlotRow(t, db, "S_a")
	require.EqualValues(t, 1, owner.Int64, "the reservation stays with its organization")
	require.EqualValues(t, 14, remaining.Int64, "deleting a voice does not give a training back")
	require.False(t, retired)
	require.False(t, held)
	summary, err := manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.EqualValues(t, 1, summary.Available)
	require.EqualValues(t, 14, summary.RemainingTrainings)
	require.EqualValues(t, 2, summary.Allocatable, "the other two fixture speakers; the deleted voice's speaker never joins the pool")
	again, created, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, again.Recycled)
	require.Equal(t, "S_a", again.SpeakerID)
}

func TestVoiceExhaustedSpeakerKeepsItsVoiceThenRetiresOnDelete(t *testing.T) {
	db, store, manager := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 1, "S_a")
	clone, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	none := 0
	clone.Status, clone.Remaining = "ready", &none
	require.NoError(t, store.UpdateTraining(ctx, clone))

	// The last successful voice still works; the speaker just cannot train again.
	got, err := store.Get(ctx, clone.Owner, clone.ID)
	require.NoError(t, err)
	require.True(t, got.Public().CanSynthesize)
	_, _, retired, _, held := voiceSlotRow(t, db, "S_a")
	require.False(t, retired)
	require.True(t, held)
	summary, err := manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.EqualValues(t, 1, summary.Used)
	require.EqualValues(t, 1, summary.Exhausted)
	require.Zero(t, summary.Retired)
	require.Zero(t, summary.RemainingTrainings)

	require.NoError(t, store.Delete(ctx, clone.Owner, clone.ID))
	owner, remaining, retired, reason, held := voiceSlotRow(t, db, "S_a")
	require.EqualValues(t, 1, owner.Int64, "a retired speaker stays on record with its organization")
	require.EqualValues(t, 0, remaining.Int64)
	require.True(t, retired)
	require.Equal(t, voiceassets.RetireExhausted, reason)
	require.False(t, held)
	state, err := store.CloneState(ctx, clone.Owner, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneSlotUnavailable, state, "enabled, but nothing is left to train")
	_, _, err = store.ClaimClone(ctx, voiceClaim(1), slots)
	require.ErrorIs(t, err, voiceassets.ErrNoSlot)
	summary, err = manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.Zero(t, summary.Used)
	require.Zero(t, summary.Available)
	require.Zero(t, summary.Exhausted)
	require.EqualValues(t, 1, summary.Retired)
}

func TestVoiceActivatedSpeakerRetiresWithItsReason(t *testing.T) {
	db, store, _ := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 1, "S_a")
	clone, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	left := 9
	clone.Status, clone.Remaining, clone.RetireSlot, clone.RetireReason = "ready", &left, true, voiceassets.RetireActivated
	require.NoError(t, store.UpdateTraining(ctx, clone))
	require.NoError(t, store.Delete(ctx, clone.Owner, clone.ID))
	_, remaining, retired, reason, _ := voiceSlotRow(t, db, "S_a")
	require.True(t, retired, "an activated speaker can never be trained again, whatever count is left")
	require.EqualValues(t, 9, remaining.Int64)
	require.Equal(t, voiceassets.RetireActivated, reason)
	// A later retirement never overwrites the first reason.
	clone.RetireReason = voiceassets.RetireExternal
	require.NoError(t, store.UpdateTraining(ctx, clone))
	_, _, _, reason, _ = voiceSlotRow(t, db, "S_a")
	require.Equal(t, voiceassets.RetireActivated, reason)
}

func TestVoiceSpeakersNeverCheckedWithTheSupplierAreNotOffered(t *testing.T) {
	db, store, manager := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 1, "S_a")
	_, err := db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=NULL,last_synced_at=NULL WHERE speaker_id='S_a'`)
	require.NoError(t, err)
	state, err := store.CloneState(ctx, mediatasks.Owner{UserID: 1}, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneSlotUnavailable, state)
	_, _, err = store.ClaimClone(ctx, voiceClaim(1), slots)
	require.ErrorIs(t, err, voiceassets.ErrNoSlot)
	summary, err := manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.Zero(t, summary.Available)
	// Unchecked inventory is not offered to administrators either.
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=NULL WHERE allocated_user_id IS NULL`)
	require.NoError(t, err)
	pool, err := manager.SlotSummary(ctx, 2, slots)
	require.NoError(t, err)
	require.Zero(t, pool.Allocatable)
	_, err = manager.SetSlots(ctx, 2, slots, voiceChange(2, 0, 1), 9)
	require.ErrorIs(t, err, voiceassets.ErrSlotInventory)
	// An existing reservation is kept when its count is merely unknown.
	again, err := manager.SetSlots(ctx, 1, slots, voiceChange(1, 1, 1), 9)
	require.NoError(t, err)
	require.EqualValues(t, 1, again.Total)
	require.Zero(t, again.Available)
}

func TestVoiceSummaryCountsOnlyHealthyFreeSpeakersAsAvailable(t *testing.T) {
	db, store, manager := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	_, err := manager.SetSlots(ctx, 1, slots, voiceChange(1, 0, 3), 9)
	require.NoError(t, err)
	// Total 3: one held, one retired, one healthy and free.
	held, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET retired_at=NOW(),retired_reason='supplier_activated' WHERE speaker_id='S_b' AND asset_id IS NULL AND speaker_id<>$1`, held.SpeakerID)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=7 WHERE allocated_user_id=1 AND retired_at IS NULL AND asset_id IS NULL`)
	require.NoError(t, err)

	summary, err := manager.SlotSummary(ctx, 1, slots)
	require.NoError(t, err)
	require.EqualValues(t, 3, summary.Total)
	require.EqualValues(t, 1, summary.Used)
	require.EqualValues(t, 1, summary.Available, "total-used would claim 2 and be wrong")
	require.EqualValues(t, 1, summary.Retired)
	require.Zero(t, summary.Exhausted)
	require.EqualValues(t, 15+7, summary.RemainingTrainings, "held speaker plus the healthy free one; the retired one counts for nothing")
}

func TestVoiceSlotAdministrationLeavesRetiredSpeakersOnRecord(t *testing.T) {
	db, _, manager := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	_, err := manager.SetSlots(ctx, 1, slots, voiceChange(1, 0, 2), 9)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET retired_at=NOW(),retired_reason='trainings_exhausted',remaining_trainings=0 WHERE speaker_id='S_a'`)
	require.NoError(t, err)
	// A dead speaker is replaced from verified inventory, not kept in the count.
	replaced, err := manager.SetSlots(ctx, 1, slots, voiceChange(1, 1, 2), 9)
	require.NoError(t, err)
	require.EqualValues(t, 2, replaced.Available)
	require.EqualValues(t, 1, replaced.Retired)
	// Reducing to zero returns the healthy ones only.
	zero, err := manager.SetSlots(ctx, 1, slots, voiceChange(1, 2, 0), 9)
	require.NoError(t, err)
	require.Zero(t, zero.Available)
	require.EqualValues(t, 1, zero.Retired)
	require.EqualValues(t, 2, zero.Allocatable)
	owner, _, retired, _, _ := voiceSlotRow(t, db, "S_a")
	require.True(t, retired)
	require.EqualValues(t, 1, owner.Int64)
}

func TestVoiceReclaimRetiresExhaustedSpeakersAndKeepsTheRest(t *testing.T) {
	ctx := context.Background()
	db, store, r := voiceReclaimTestDB(t, voiceassets.ReclaimConfig{MemberEnabled: true, MemberExecute: true, IdleDays: 180})
	actor := uuid.NewString()
	voiceReserve(t, db, 1, 2, "S_a", "S_b")
	reclaimAsset(t, db, 1, actor, "clone", "ready", "S_a", 0)
	reclaimAsset(t, db, 1, actor, "clone", "ready", "S_b", 0)
	_, err := db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=CASE speaker_id WHEN 'S_a' THEN 0 ELSE 6 END WHERE speaker_id IN ('S_a','S_b')`)
	require.NoError(t, err)
	items, err := r.MemberState(ctx, 1, voiceassets.MemberState{ActorID: actor, State: "deleted", Version: 1})
	require.NoError(t, err)
	require.Len(t, items, 2)

	owner, remaining, retired, reason, held := voiceSlotRow(t, db, "S_a")
	require.EqualValues(t, 1, owner.Int64)
	require.EqualValues(t, 0, remaining.Int64)
	require.True(t, retired)
	require.Equal(t, voiceassets.RetireExhausted, reason)
	require.False(t, held)
	owner, remaining, retired, _, held = voiceSlotRow(t, db, "S_b")
	require.EqualValues(t, 1, owner.Int64, "a speaker with trainings left stays reserved for reuse")
	require.EqualValues(t, 6, remaining.Int64)
	require.False(t, retired)
	require.False(t, held)
	state, err := store.CloneState(ctx, mediatasks.Owner{UserID: 1, ActorID: uuid.NewString()}, voiceInventory())
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneAvailable, state)
}

func TestVoiceSlotMigration256StartingPolicies(t *testing.T) {
	db, _, manager := voiceSlotTestDB(t, false)
	applyVoiceMigration(t, db, "252_organization_voice_clone_slots.sql")
	applyVoiceMigration(t, db, "253_organization_voice_slot_release.sql")
	// 1 has a policy, 2 holds speakers without one, 4 has nothing; 3 is a person
	// and 5 is a deleted organization.
	_, err := db.Exec(`INSERT INTO users VALUES(4,'organization_service',NULL),(5,'organization_service',NOW())`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO organization_voice_slot_policies(user_id,total_slots,version) VALUES(1,5,7)`)
	require.NoError(t, err)
	actor := uuid.NewString()
	for speaker, reservation := range map[string]any{"S_a": 2, "S_b": nil} {
		id := uuid.NewString()
		_, err = db.Exec(`INSERT INTO organization_voice_assets(id,user_id,actor_id,group_id,kind,name,model,speaker_id,account_id,status)
            VALUES($1,2,$2,4,'clone','synthetic','seed-icl-2.0',$3,7,'ready')`, id, actor, speaker)
		require.NoError(t, err)
		// One holder row has lost its reservation, which the migration restores.
		_, err = db.Exec(`INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,asset_id,allocated_user_id,remaining_trainings) VALUES(7,$1,$2,$3,11)`, speaker, id, reservation)
		require.NoError(t, err)
	}
	// Free speakers: one exhausted without a retirement, one retired with no reason.
	_, err = db.Exec(`INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,remaining_trainings) VALUES(7,'S_c',0)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO organization_voice_speaker_slots(account_id,speaker_id,remaining_trainings,retired_at) VALUES(7,'S_d',3,NOW())`)
	require.NoError(t, err)

	migration := "256_voice_clone_default_disabled.sql"
	raw, err := os.ReadFile("../../migrations/" + migration)
	require.NoError(t, err)
	// The real runner applies it once and skips it by checksum afterwards.
	files := fstest.MapFS{migration: &fstest.MapFile{Data: raw}}
	require.NoError(t, applyMigrationsFS(context.Background(), db, files))
	policies := func() map[int64][3]int64 {
		rows, err := db.Query(`SELECT user_id,total_slots,version,CASE WHEN managed THEN 1 ELSE 0 END FROM organization_voice_slot_policies ORDER BY user_id`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := map[int64][3]int64{}
		for rows.Next() {
			var user, total, version, managed int64
			require.NoError(t, rows.Scan(&user, &total, &version, &managed))
			out[user] = [3]int64{total, version, managed}
		}
		require.NoError(t, rows.Err())
		return out
	}
	want := map[int64][3]int64{
		1: {5, 7, 1}, // an existing policy is untouched
		2: {2, 1, 1}, // holders keep exactly what they hold
		4: {0, 1, 1}, // nothing held: disabled
	}
	require.Equal(t, want, policies(), "no row for the person (3) or the deleted organization (5)")
	for _, speaker := range []string{"S_a", "S_b"} {
		owner, remaining, _, _, held := voiceSlotRow(t, db, speaker)
		require.True(t, held)
		require.EqualValues(t, 2, owner.Int64, "%s: a holder owns what it holds, including the row that lost its reservation", speaker)
		require.EqualValues(t, 11, remaining.Int64)
	}

	_, _, retired, reason, _ := voiceSlotRow(t, db, "S_c")
	require.True(t, retired, "a free speaker with nothing left is retired")
	require.Equal(t, voiceassets.RetireExhausted, reason)
	_, _, retired, reason, _ = voiceSlotRow(t, db, "S_d")
	require.True(t, retired)
	require.Equal(t, "legacy_unknown", reason)
	var synced sql.NullTime
	require.NoError(t, db.QueryRow(`SELECT last_synced_at FROM organization_voice_speaker_slots WHERE speaker_id='S_a'`).Scan(&synced))
	require.False(t, synced.Valid, "the migration confirms nothing with the supplier")

	// Replaying changes nothing.
	var before, after []string
	snapshot := func(into *[]string) {
		rows, err := db.Query(`SELECT speaker_id||':'||COALESCE(allocated_user_id::text,'-')||':'||COALESCE(remaining_trainings::text,'-')||':'||(retired_at IS NOT NULL)::text||':'||retired_reason FROM organization_voice_speaker_slots ORDER BY speaker_id`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			*into = append(*into, line)
		}
		require.NoError(t, rows.Err())
	}
	snapshot(&before)
	require.NoError(t, applyMigrationsFS(context.Background(), db, files))
	applyVoiceMigration(t, db, migration) // the statements themselves are repeatable
	applyVoiceMigration(t, db, "257_voice_slot_inventory_import.sql")
	snapshot(&after)
	require.Equal(t, before, after)
	require.Equal(t, want, policies())

	// The result behaves as intended: a holder can still delete and reuse, an
	// untouched organization is disabled, and organization 2's count matches its holdings.
	summary, err := manager.SlotSummary(context.Background(), 2, voiceInventory())
	require.NoError(t, err)
	require.True(t, summary.Managed)
	require.EqualValues(t, 2, summary.Total)
	require.EqualValues(t, 2, summary.Used)
	disabled, err := manager.SlotSummary(context.Background(), 4, voiceInventory())
	require.NoError(t, err)
	require.Zero(t, disabled.Total)
	require.Zero(t, disabled.Available)
}

func TestVoiceSlotMigration256ColumnsRejectUnknownReasons(t *testing.T) {
	db, _, _ := voiceSlotTestDB(t, true)
	_, err := db.Exec(`UPDATE organization_voice_speaker_slots SET retired_reason='made_up' WHERE speaker_id='S_a'`)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "retired_reason"))
}
