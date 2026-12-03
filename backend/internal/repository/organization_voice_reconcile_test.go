package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
	"github.com/stretchr/testify/require"
)

type reconcileSupplier struct {
	sync.Mutex
	answers map[string]voiceassets.TrainingResult
	keys    map[string]int
	asked   int
}

func (s *reconcileSupplier) Train(context.Context, mediatasks.Provider, string, string, string, []byte, string) voiceassets.TrainingResult {
	panic("reconciliation must never train")
}
func (s *reconcileSupplier) Query(_ context.Context, p mediatasks.Provider, _ string, speaker string) voiceassets.TrainingResult {
	s.Lock()
	defer s.Unlock()
	s.asked++
	s.keys[p.Key]++
	return s.answers[speaker]
}

func reconcileTestDB(t *testing.T) (*sql.DB, *organizationVoiceAssetRepository) {
	t.Helper()
	db, store, _ := voiceSlotTestDB(t, true)
	_, err := db.Exec(`ALTER TABLE accounts ADD COLUMN platform TEXT NOT NULL DEFAULT 'openai', ADD COLUMN type TEXT NOT NULL DEFAULT 'apikey', ADD COLUMN credentials JSONB NOT NULL DEFAULT '{}'`)
	require.NoError(t, err)
	// Account 7 serves the speech supplier. 8 serves something else, 9 is retired
	// and 10 has no key: none of them may be queried.
	_, err = db.Exec(`UPDATE accounts SET credentials='{"api_key":"key-seven","base_url":"https://openspeech.bytedance.com/"}',
        extra='{"media_provider":"volcengine_speech","voice_clone_speaker_ids":["S_a","S_new"],"voice_clone_speaker_ids_by_user":{"2":["S_b"],"x":["S_bad"]}}' WHERE id=7`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO accounts(id,extra,status,credentials) VALUES
        (8,'{"media_provider":"tripo","voice_clone_speaker_ids":["S_other"]}','active','{"api_key":"key-eight","base_url":"https://openapi.tripo3d.com/v3"}'),
        (9,'{"media_provider":"volcengine_speech","voice_clone_speaker_ids":["S_gone"]}','disabled','{"api_key":"key-nine","base_url":"https://openspeech.bytedance.com"}'),
        (10,'{"media_provider":"volcengine_speech","voice_clone_speaker_ids":["S_nokey"]}','active','{"base_url":"https://openspeech.bytedance.com"}')`)
	require.NoError(t, err)
	return db, store.(*organizationVoiceAssetRepository)
}

func reconcileAnswers() map[string]voiceassets.TrainingResult {
	n := func(v int) *int { return &v }
	return map[string]voiceassets.TrainingResult{
		"S_a":   {Status: "ready", Remaining: n(13)},
		"S_b":   {Status: "ready", Activated: true, Remaining: n(6)},
		"S_c":   {Status: "ready", Remaining: n(0)},
		"S_new": {Status: "untrained", Remaining: n(15)},
	}
}

func TestVoiceReconcileFillsRemainingTrainingsFromTheSupplier(t *testing.T) {
	ctx := context.Background()
	db, repo := reconcileTestDB(t)
	_, err := db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=NULL,last_synced_at=NULL`)
	require.NoError(t, err)
	// S_a is held by a voice; it reports nothing left and must keep serving it.
	voiceReserve(t, db, 1, 1, "S_a")
	_, _, err = repo.ClaimClone(ctx, voiceClaim(1), []voiceassets.Slot{{AccountID: 7, SpeakerID: "S_a"}})
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=NULL WHERE speaker_id='S_a'`)
	require.NoError(t, err)
	answers := reconcileAnswers()
	zero := 0
	answers["S_a"] = voiceassets.TrainingResult{Status: "ready", Remaining: &zero}
	// S_c is on record but no longer named by the account's lists.
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=9 WHERE speaker_id='S_c'`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO organization_voice_speaker_slots(account_id,speaker_id) VALUES(7,'S_new')`)
	require.NoError(t, err)

	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET last_synced_at=NULL`)
	require.NoError(t, err)
	supplier := &reconcileSupplier{answers: answers, keys: map[string]int{}}
	dry, err := (&voiceassets.Reconciler{Store: repo, Supplier: supplier}).Run(ctx)
	require.NoError(t, err)
	require.Len(t, dry.Accounts, 1, "only the speech supplier account is queried")
	require.Equal(t, 4, dry.Accounts[0].Speakers, "S_a, S_b, S_c and S_new, each once")
	var synced int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM organization_voice_speaker_slots WHERE last_synced_at IS NOT NULL`).Scan(&synced))
	require.Zero(t, synced, "a dry run writes nothing")

	supplier = &reconcileSupplier{answers: answers, keys: map[string]int{}}
	report, err := (&voiceassets.Reconciler{Store: repo, Supplier: supplier, Execute: true}).Run(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, report.Accounts[0].Speakers)
	require.Equal(t, 4, report.Accounts[0].Verified)
	require.Zero(t, report.Accounts[0].Err)
	require.Equal(t, map[string]int{"key-seven": 4}, supplier.keys, "no other account's key leaves the platform")

	check := func(speaker string, remaining int64, retired bool, reason string, held bool) {
		t.Helper()
		_, got, isRetired, gotReason, isHeld := voiceSlotRow(t, db, speaker)
		require.EqualValues(t, remaining, got.Int64, speaker)
		require.Equal(t, retired, isRetired, speaker)
		require.Equal(t, reason, gotReason, speaker)
		require.Equal(t, held, isHeld, speaker)
		var at sql.NullTime
		require.NoError(t, db.QueryRow(`SELECT last_synced_at FROM organization_voice_speaker_slots WHERE speaker_id=$1`, speaker).Scan(&at))
		require.True(t, at.Valid, speaker)
	}
	check("S_a", 0, false, "", true)                          // held: keeps its voice, retires when deleted
	check("S_b", 6, true, voiceassets.RetireActivated, false) // activated: never trainable again
	check("S_c", 0, true, voiceassets.RetireExhausted, false) // free and spent: retired, count only goes down
	check("S_new", 15, false, "", false)                      // newly named inventory is verified

	// The count never rises: a stale answer cannot undo a training spent since.
	lower := 2
	answers["S_new"] = voiceassets.TrainingResult{Status: "untrained", Remaining: &lower}
	_, err = db.Exec(`UPDATE organization_voice_speaker_slots SET remaining_trainings=1 WHERE speaker_id='S_new'`)
	require.NoError(t, err)
	_, err = (&voiceassets.Reconciler{Store: repo, Supplier: &reconcileSupplier{answers: answers, keys: map[string]int{}}, Execute: true}).Run(ctx)
	require.NoError(t, err)
	_, got, _, _, _ := voiceSlotRow(t, db, "S_new")
	require.EqualValues(t, 1, got.Int64)

	// Verified inventory can now be reserved, and the exhausted one cannot.
	_, err = repo.SetSlots(ctx, 2, []voiceassets.Slot{{AccountID: 7, SpeakerID: "S_new"}, {AccountID: 7, SpeakerID: "S_c"}}, voiceChange(2, 0, 1), 9)
	require.NoError(t, err)
}

func TestVoiceReconcileOutputNeverCarriesSecrets(t *testing.T) {
	ctx := context.Background()
	_, repo := reconcileTestDB(t)
	supplier := &reconcileSupplier{answers: reconcileAnswers(), keys: map[string]int{}}
	report, err := (&voiceassets.Reconciler{Store: repo, Supplier: supplier}).Run(ctx)
	require.NoError(t, err)
	text := fmt.Sprintf("%+v", report)
	for _, secret := range []string{"key-seven", "key-eight", "S_a", "S_b", "S_new", "S_other", "S_gone", "S_nokey"} {
		require.False(t, strings.Contains(text, secret), secret)
	}
}
