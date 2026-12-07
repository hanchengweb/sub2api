package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestVoicePendingCloneEndsEitherByTrainingOrByBeingGivenUp(t *testing.T) {
	db, store, _ := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 2, "S_a", "S_b")

	// A fresh claim is left alone: its request may still be working.
	stuck, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	require.NoError(t, store.AbandonClone(ctx, stuck.ID, voiceassets.SubmitWindow))
	got, err := store.Get(ctx, stuck.Owner, stuck.ID)
	require.NoError(t, err)
	require.Equal(t, "indeterminate", got.Status)
	require.Equal(t, voiceassets.CodeVerificationPending, got.Error.Code)

	_, err = db.Exec(`UPDATE organization_voice_assets SET created_at=NOW()-INTERVAL '6 minutes' WHERE id=$1`, stuck.ID)
	require.NoError(t, err)
	require.NoError(t, store.AbandonClone(ctx, stuck.ID, voiceassets.SubmitWindow))
	got, err = store.Get(ctx, stuck.Owner, stuck.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", got.Status)
	require.Equal(t, voiceassets.CodeNotSubmitted, got.Error.Code)
	require.Equal(t, voiceassets.NotSubmittedMessage, got.Error.Message)
	begun, err := store.BeginTraining(ctx, stuck)
	require.NoError(t, err)
	require.False(t, begun, "an abandoned attempt must never be trained")

	require.NoError(t, store.Delete(ctx, stuck.Owner, stuck.ID))
	_, remaining, retired, _, held := voiceSlotRow(t, db, stuck.SpeakerID)
	require.False(t, held, "the speaker is free again")
	require.False(t, retired)
	require.EqualValues(t, 15, remaining.Int64)
	var released bool
	require.NoError(t, db.QueryRow(`SELECT released_at IS NOT NULL FROM organization_voice_speaker_slots WHERE speaker_id=$1`, stuck.SpeakerID).Scan(&released))
	require.False(t, released, "nothing was trained, so the next claim must find the speaker empty")

	// Once training has begun the attempt can no longer be given up.
	running, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	left, baseline := 9, 10
	running.Remaining, running.TrainingBaseline = &left, &baseline
	begun, err = store.BeginTraining(ctx, running)
	require.NoError(t, err)
	require.True(t, begun)
	begun, err = store.BeginTraining(ctx, running)
	require.NoError(t, err)
	require.False(t, begun, "one training per claim")
	require.NoError(t, store.AbandonClone(ctx, running.ID, 0))
	got, err = store.Get(ctx, running.Owner, running.ID)
	require.NoError(t, err)
	require.Equal(t, "indeterminate", got.Status)
	require.Nil(t, got.Error)
	require.Equal(t, 10, *got.TrainingBaseline)
	_, remaining, _, _, _ = voiceSlotRow(t, db, running.SpeakerID)
	require.EqualValues(t, 9, remaining.Int64)

	// A deleted attempt is not trained either.
	gone, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	require.NoError(t, store.Delete(ctx, gone.Owner, gone.ID))
	begun, err = store.BeginTraining(ctx, gone)
	require.NoError(t, err)
	require.False(t, begun)
}

func TestVoiceCloneUsageCountsOnlyTheOrganizationAndTheAskingMember(t *testing.T) {
	db, store, _ := voiceSlotTestDB(t, true)
	ctx := context.Background()
	slots := voiceInventory()
	voiceReserve(t, db, 1, 3, "S_a", "S_b", "S_c")

	mine, _, err := store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	_, _, err = store.ClaimClone(ctx, voiceClaim(1), slots)
	require.NoError(t, err)
	usage, err := store.CloneUsage(ctx, mine.Owner)
	require.NoError(t, err)
	require.Equal(t, voiceassets.SlotUsage{Total: 3, Used: 2, Mine: 1}, usage)

	// The free speaker has no trainings left, then is closed for another reason.
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=0 WHERE speaker_id='S_c'`)
	require.NoError(t, err)
	state, err := store.CloneState(ctx, mine.Owner, slots)
	require.NoError(t, err)
	require.Equal(t, voiceassets.CloneSlotUnavailable, state)
	usage, err = store.CloneUsage(ctx, mine.Owner)
	require.NoError(t, err)
	require.Equal(t, voiceassets.SlotUsage{Total: 3, Used: 2, Mine: 1, Exhausted: 1}, usage)

	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=5,retired_at=$1,retired_reason='supplier_activated' WHERE speaker_id='S_c'`, time.Now())
	require.NoError(t, err)
	usage, err = store.CloneUsage(ctx, mine.Owner)
	require.NoError(t, err)
	require.Equal(t, voiceassets.SlotUsage{Total: 3, Used: 2, Mine: 1, Retired: 1}, usage)

	colleague := mine.Owner
	colleague.ActorID = uuid.NewString()
	usage, err = store.CloneUsage(ctx, colleague)
	require.NoError(t, err)
	require.EqualValues(t, 0, usage.Mine)
	require.EqualValues(t, 2, usage.Used)

	other := voiceClaim(2).Owner
	usage, err = store.CloneUsage(ctx, other)
	require.NoError(t, err)
	require.Equal(t, voiceassets.SlotUsage{}, usage)
}
