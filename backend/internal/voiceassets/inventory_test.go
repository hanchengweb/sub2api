package voiceassets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSlotReferenceAndLabelDoNotRevealTheSpeaker(t *testing.T) {
	sum := sha256.Sum256([]byte("S_abcdefghijklmnopwxyz"))
	require.Equal(t, "S_****wxyz·"+hex.EncodeToString(sum[:])[:4], MaskSpeaker("S_abcdefghijklmnopwxyz"))
	short := sha256.Sum256([]byte("S_a"))
	require.Equal(t, "S_****·"+hex.EncodeToString(short[:])[:4], MaskSpeaker("S_a"), "a short id keeps no tail")
	ref := SlotRef(7, "S_abcdefghijklmnopwxyz")
	require.Len(t, ref, 12)
	require.Equal(t, ref, SlotRef(7, "S_abcdefghijklmnopwxyz"))
	require.NotEqual(t, ref, SlotRef(8, "S_abcdefghijklmnopwxyz"))
	require.NotContains(t, ref, "abcdef")
}

func TestParseImportReportsPositionsAndNeverEchoesInput(t *testing.T) {
	valid, lines := ParseImport([]string{"S_first_0001", "  S_second_0002\t", "S_first_0001", "", "secret-token", "S_" + strings.Repeat("a", 121), "S_ok-1_2"})
	require.Equal(t, []ImportEntry{
		{1, "S_first_0001", MaskSpeaker("S_first_0001")}, {2, "S_second_0002", MaskSpeaker("S_second_0002")}, {7, "S_ok-1_2", MaskSpeaker("S_ok-1_2")},
	}, valid)
	require.Equal(t, []ImportLine{
		{Index: 3, Label: MaskSpeaker("S_first_0001"), Status: ImportDuplicate},
		{Index: 4, Status: ImportInvalid}, {Index: 5, Status: ImportInvalid}, {Index: 6, Status: ImportInvalid},
	}, lines)
	require.True(t, strings.HasPrefix(lines[0].Label, "S_****0001·"))
}

func TestMaskSpeakersTellsSpeakersWithTheSameTailApart(t *testing.T) {
	// Seven speakers whose last four characters are identical, as on production.
	var ids []string
	for i := 0; i < 7; i++ {
		ids = append(ids, fmt.Sprintf("S_%02dxxxxxxxxxxxxzpf2", i))
	}
	labels := MaskSpeakers(ids)
	seen := map[string]bool{}
	for _, id := range ids {
		label := labels[id]
		require.Regexp(t, `^S_\*\*\*\*zpf2·[0-9a-f]{4}$`, label)
		require.False(t, seen[label], "two speakers share %s", label)
		seen[label] = true
		// Nothing of the speaker shows beyond its last four characters.
		require.NotContains(t, label, id[2:len(id)-4])
		require.Equal(t, label, MaskSpeakers(append([]string{id}, ids...))[id], "a label does not depend on which batch asked for it")
	}
	require.Equal(t, labels[ids[0]], MaskSpeakers([]string{ids[0], ids[0]})[ids[0]], "a repeated speaker keeps its label")
}

func TestMaskSpeakersLengthensTheHashOnlyForSpeakersWhoseLabelsCollide(t *testing.T) {
	// Search for two speakers with the same tail and the same first four hash digits.
	byLabel := map[string]string{}
	var a, b string
	for i := 0; a == ""; i++ {
		id := fmt.Sprintf("S_%d_tail", i)
		label := MaskSpeaker(id)
		if other, ok := byLabel[label]; ok {
			a, b = other, id
		}
		byLabel[label] = id
	}
	other := "S_unrelated_tail"
	labels := MaskSpeakers([]string{a, b, other})
	require.Regexp(t, `^S_\*\*\*\*tail·[0-9a-f]{6,}$`, labels[a])
	require.Regexp(t, `^S_\*\*\*\*tail·[0-9a-f]{6,}$`, labels[b])
	require.NotEqual(t, labels[a], labels[b])
	require.Len(t, labels[other], len("S_****tail·")+4, "a speaker with no collision keeps four digits")
}

func TestSlotImportAndAssignValidation(t *testing.T) {
	id := uuid.NewString()
	ok := SlotImport{RequestID: id, AccountID: 3, SpeakerIDs: []string{"S_a"}, Reason: "buy"}
	require.NoError(t, ok.Validate())
	many := make([]string, MaxImportSpeakers+1)
	for _, bad := range []SlotImport{
		{RequestID: "x", AccountID: 3, SpeakerIDs: []string{"S_a"}, Reason: "buy"},
		{RequestID: strings.ToUpper(id), AccountID: 3, SpeakerIDs: []string{"S_a"}, Reason: "buy"},
		{RequestID: id, AccountID: 0, SpeakerIDs: []string{"S_a"}, Reason: "buy"},
		{RequestID: id, AccountID: 3, Reason: "buy"},
		{RequestID: id, AccountID: 3, SpeakerIDs: many, Reason: "buy"},
		{RequestID: id, AccountID: 3, SpeakerIDs: []string{strings.Repeat("a", 201)}, Reason: "buy"},
		{RequestID: id, AccountID: 3, SpeakerIDs: []string{"S_a"}, Reason: " "},
		{RequestID: id, AccountID: 3, SpeakerIDs: []string{"S_a"}, Reason: strings.Repeat("r", 501)},
	} {
		require.ErrorIs(t, bad.Validate(), ErrSlotRequest)
	}
	many = many[:MaxImportSpeakers]
	require.NoError(t, SlotImport{RequestID: id, AccountID: 3, SpeakerIDs: many, Reason: "buy"}.Validate())
	require.NotEqual(t, ok.Digest(), SlotImport{RequestID: id, AccountID: 3, SpeakerIDs: []string{"S_b"}, Reason: "buy"}.Digest())

	assign := SlotAssign{RequestID: id, ExpectedUserID: 1, ExpectedVersion: 0, Count: 5, Reason: "grant"}
	require.NoError(t, assign.Validate())
	for _, bad := range []SlotAssign{
		{RequestID: id, ExpectedUserID: 0, Count: 5, Reason: "grant"}, {RequestID: id, ExpectedUserID: 1, ExpectedVersion: -1, Count: 5, Reason: "grant"},
		{RequestID: id, ExpectedUserID: 1, Count: 0, Reason: "grant"}, {RequestID: id, ExpectedUserID: 1, Count: 1_000_001, Reason: "grant"},
		{RequestID: id, ExpectedUserID: 1, Count: 5, Reason: ""},
	} {
		require.ErrorIs(t, bad.Validate(), ErrSlotRequest)
	}
	// A set and an assign never share a digest, so one request ID cannot be both.
	set := SlotChange{RequestID: id, ExpectedUserID: 1, ExpectedVersion: 0, Total: 5, Reason: "grant"}
	require.NotEqual(t, set.Digest(), assign.Digest())
	require.Error(t, InventoryFilter{Limit: 0}.Validate())
	require.Error(t, InventoryFilter{Limit: 10, State: "bogus"}.Validate())
	require.Error(t, InventoryFilter{Limit: 501}.Validate())
	require.NoError(t, InventoryFilter{Limit: 500, State: SlotStateRetired, Assignment: "unassigned"}.Validate())
}

type inventoryFake struct {
	accounts []ReconcileAccount
	mu       sync.Mutex
	recorded map[string]SupplierFacts
}

func (f *inventoryFake) ReconcileInventory(context.Context) ([]ReconcileAccount, error) {
	return f.accounts, nil
}
func (f *inventoryFake) RecordSupplierFacts(_ context.Context, _ int64, speaker string, facts SupplierFacts) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorded[speaker] = facts
	return nil
}

type slowSupplier struct {
	running, peak atomic.Int32
	asked         sync.Map
}

func (s *slowSupplier) Train(context.Context, mediatasks.Provider, string, string, string, []byte, string) TrainingResult {
	panic("never trains")
}
func (s *slowSupplier) Query(_ context.Context, _ mediatasks.Provider, _ string, speaker string) TrainingResult {
	now := s.running.Add(1)
	for {
		peak := s.peak.Load()
		if now <= peak || s.peak.CompareAndSwap(peak, now) {
			break
		}
	}
	time.Sleep(20 * time.Millisecond)
	s.running.Add(-1)
	s.asked.Store(speaker, true)
	remaining := 15
	if speaker == "S_empty" {
		remaining = 0
	}
	if speaker == "S_silent" {
		return TrainingResult{Status: "indeterminate", ErrorCode: "voice_clone_unconfirmed"}
	}
	return TrainingResult{Status: "untrained", Remaining: &remaining}
}

func TestReconcilerCanBeLimitedAndRunInParallelWithStableReport(t *testing.T) {
	speakers := []string{"S_a", "S_b", "S_c", "S_d", "S_e", "S_empty", "S_silent", "S_other"}
	store := &inventoryFake{recorded: map[string]SupplierFacts{}, accounts: []ReconcileAccount{
		{Provider: mediatasks.Provider{AccountID: 1, Key: "k1"}, Speakers: speakers},
		{Provider: mediatasks.Provider{AccountID: 2, Key: "k2"}, Speakers: []string{"S_untouched"}},
	}}
	supplier := &slowSupplier{}
	only := func(account int64, speaker string) bool { return account == 1 && speaker != "S_other" }
	r := &Reconciler{Store: store, Supplier: supplier, Execute: true, Only: only, Workers: 4}
	report, err := r.Run(context.Background())
	require.NoError(t, err)
	require.Len(t, report.Accounts, 1, "an account with nothing selected is left out of a limited run")
	got := report.Accounts[0]
	require.Equal(t, ReconcileAccountReport{AccountID: 1, Speakers: 7, Verified: 6, Unconfirmed: 1, Exhausted: 1, Lines: got.Lines}, got)
	require.Equal(t, "speaker#6 remaining=0 activated=false", got.Lines[5])
	require.Equal(t, "speaker#7 unconfirmed", got.Lines[6])
	_, askedOther := supplier.asked.Load("S_other")
	_, askedUntouched := supplier.asked.Load("S_untouched")
	require.False(t, askedOther || askedUntouched)
	require.Len(t, store.recorded, 6)
	require.Greater(t, supplier.peak.Load(), int32(1))
	require.LessOrEqual(t, supplier.peak.Load(), int32(4))

	// Without a filter every account is reported and the run stays serial by default.
	serial := &slowSupplier{}
	report, err = (&Reconciler{Store: &inventoryFake{recorded: map[string]SupplierFacts{}, accounts: store.accounts}, Supplier: serial}).Run(context.Background())
	require.NoError(t, err)
	require.Len(t, report.Accounts, 2)
	require.EqualValues(t, 1, serial.peak.Load())
}
