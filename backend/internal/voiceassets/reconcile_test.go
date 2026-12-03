package voiceassets

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAllConfiguredSlotsListsSharedAndEveryOrganizationOnce(t *testing.T) {
	extra := map[string]any{
		"voice_clone_speaker_ids": []string{"S_shared", "S_shared", "invalid"},
		"voice_clone_speaker_ids_by_user": map[string]any{
			"62": []string{"S_b", "S_shared"},
			"63": []string{"S_a"},
			"0":  []string{"S_zero"},
			"*":  []string{"S_wild"},
		},
	}
	require.Equal(t, []Slot{{9, "S_a"}, {9, "S_b"}, {9, "S_shared"}}, AllConfiguredSlots(9, extra))
	require.Empty(t, AllConfiguredSlots(9, map[string]any{}))
	require.Equal(t, []Slot{{9, "S_only"}}, AllConfiguredSlots(9, map[string]any{"voice_clone_speaker_ids": []string{"S_only"}, "voice_clone_speaker_ids_by_user": "broken"}))
}

type retireSpy struct {
	*memoryStore
	reasons []string
}

func (s *retireSpy) UpdateTraining(ctx context.Context, a *Asset) error {
	if a.RetireSlot {
		s.reasons = append(s.reasons, a.RetireReason)
	}
	return s.memoryStore.UpdateTraining(ctx, a)
}

func spiedService(sup *speakerSupplier) (*Service, *retireSpy, mediatasks.Owner) {
	s, o := speakerService(sup)
	spy := &retireSpy{memoryStore: s.Store.(*memoryStore)}
	s.Store = spy
	return s, spy, o
}

func TestRetirementRecordsWhyTheSpeakerIsClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("trained outside the platform", func(t *testing.T) {
		s, spy, o := spiedService(&speakerSupplier{remaining: 14, trained: true})
		_, e := s.Clone(ctx, o, uuid.NewString(), "声音", "wav", "", wavSample(), true)
		require.NoError(t, e)
		require.Equal(t, []string{RetireExternal}, spy.reasons)
	})
	t.Run("activated", func(t *testing.T) {
		sup := &speakerSupplier{remaining: 15}
		s, spy, o := spiedService(sup)
		require.NoError(t, s.Delete(ctx, o, readyClone(t, s, o).ID))
		sup.activated = true
		_, e := s.Clone(ctx, o, uuid.NewString(), "声音", "wav", "", wavSample(), true)
		require.NoError(t, e)
		require.Equal(t, []string{RetireActivated}, spy.reasons)
	})
	t.Run("no trainings left", func(t *testing.T) {
		sup := &speakerSupplier{remaining: 15}
		s, spy, o := spiedService(sup)
		require.NoError(t, s.Delete(ctx, o, readyClone(t, s, o).ID))
		sup.remaining = 0
		_, e := s.Clone(ctx, o, uuid.NewString(), "声音", "wav", "", wavSample(), true)
		require.NoError(t, e)
		require.Equal(t, []string{RetireExhausted}, spy.reasons)
	})
	t.Run("a refresh that finds the speaker activated", func(t *testing.T) {
		sup := &speakerSupplier{remaining: 15}
		s, spy, o := spiedService(sup)
		a := readyClone(t, s, o)
		require.Empty(t, spy.reasons)
		sup.activated = true
		a, e := s.Refresh(ctx, o, a.ID)
		require.NoError(t, e)
		require.True(t, a.CanSynthesize, "an activated voice keeps working")
		require.Equal(t, []string{RetireActivated}, spy.reasons)
	})
	t.Run("a refresh that finds no trainings left keeps the speaker with its voice", func(t *testing.T) {
		sup := &speakerSupplier{remaining: 1}
		s, spy, o := spiedService(sup)
		a := readyClone(t, s, o)
		sup.remaining = 0
		a, e := s.Refresh(ctx, o, a.ID)
		require.NoError(t, e)
		require.True(t, a.CanSynthesize)
		require.Empty(t, spy.reasons, "the speaker retires when its voice is deleted, not before")
	})
}

type reconcileFixtureStore struct {
	sync.Mutex
	accounts []ReconcileAccount
	recorded map[string]SupplierFacts
	failFor  string
}

func (s *reconcileFixtureStore) ReconcileInventory(context.Context) ([]ReconcileAccount, error) {
	return s.accounts, nil
}
func (s *reconcileFixtureStore) RecordSupplierFacts(_ context.Context, account int64, speaker string, facts SupplierFacts) error {
	s.Lock()
	defer s.Unlock()
	if speaker == s.failFor {
		return fmt.Errorf("write failed")
	}
	s.recorded[fmt.Sprintf("%d/%s", account, speaker)] = facts
	return nil
}

type reconcileFixtureSupplier struct {
	answers map[string]TrainingResult
	queries []string
	keys    map[string]bool
}

func (s *reconcileFixtureSupplier) Train(context.Context, mediatasks.Provider, string, string, string, []byte, string) TrainingResult {
	panic("reconciliation must never train")
}
func (s *reconcileFixtureSupplier) Query(_ context.Context, p mediatasks.Provider, _ string, speaker string) TrainingResult {
	s.queries = append(s.queries, speaker)
	s.keys[p.Key] = true
	return s.answers[speaker]
}

func reconcileFixture() (*reconcileFixtureStore, *reconcileFixtureSupplier) {
	n := func(v int) *int { return &v }
	store := &reconcileFixtureStore{recorded: map[string]SupplierFacts{}, accounts: []ReconcileAccount{{
		Provider: mediatasks.Provider{AccountID: 25, Kind: mediatasks.Audio, Key: "fixture-secret-key"},
		Speakers: []string{"S_fresh", "S_used", "S_done", "S_active", "S_down", "S_nocount"},
	}}}
	supplier := &reconcileFixtureSupplier{keys: map[string]bool{}, answers: map[string]TrainingResult{
		"S_fresh":   {Status: "untrained", Remaining: n(15)},
		"S_used":    {Status: "ready", Remaining: n(13)},
		"S_done":    {Status: "ready", Remaining: n(0)},
		"S_active":  {Status: "ready", Activated: true, Remaining: n(7)},
		"S_down":    {Status: "indeterminate", ErrorCode: "voice_clone_unconfirmed"},
		"S_nocount": {Status: "untrained"},
	}}
	return store, supplier
}

func TestReconcileDryRunReadsTheSupplierAndWritesNothing(t *testing.T) {
	store, supplier := reconcileFixture()
	report, err := (&Reconciler{Store: store, Supplier: supplier}).Run(context.Background())
	require.NoError(t, err)
	require.Empty(t, store.recorded)
	require.Len(t, supplier.queries, 6)
	require.Len(t, report.Accounts, 1)
	a := report.Accounts[0]
	require.Equal(t, ReconcileAccountReport{AccountID: 25, Speakers: 6, Verified: 4, Unconfirmed: 2, Activated: 1, Exhausted: 1, Lines: a.Lines}, a)
}

func TestReconcileExecuteRecordsOnlyWhatTheSupplierConfirmed(t *testing.T) {
	store, supplier := reconcileFixture()
	report, err := (&Reconciler{Store: store, Supplier: supplier, Execute: true}).Run(context.Background())
	require.NoError(t, err)
	require.Equal(t, map[string]SupplierFacts{
		"25/S_fresh":  {Remaining: 15},
		"25/S_used":   {Remaining: 13},
		"25/S_done":   {Remaining: 0},
		"25/S_active": {Remaining: 7, Activated: true},
	}, store.recorded, "an unanswered speaker or one with no count is left unverified")
	require.Equal(t, 2, report.Accounts[0].Unconfirmed)
}

func TestReconcileReportsRecordFailuresAndNeverPrintsSecrets(t *testing.T) {
	store, supplier := reconcileFixture()
	store.failFor = "S_used"
	report, err := (&Reconciler{Store: store, Supplier: supplier, Execute: true}).Run(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, report.Accounts[0].Err)
	text := fmt.Sprintf("%+v", report)
	for _, secret := range append([]string{"fixture-secret-key"}, store.accounts[0].Speakers...) {
		require.False(t, strings.Contains(text, secret), "the report must not carry %q", secret)
	}
	require.Equal(t, map[string]bool{"fixture-secret-key": true}, supplier.keys)
}
