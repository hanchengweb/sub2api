package voiceassets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/google/uuid"
)

var (
	// ErrSlotAccount means the import names an account that is not an active
	// speech supplier account.
	ErrSlotAccount = errors.New("voice_clone_slot_account_invalid")
)

// MaxTrainingsPerSlot is what the supplier grants a new prepaid speaker. It is
// shown as the denominator of remaining trainings; it is not enforced here.
const MaxTrainingsPerSlot = 15

// MaxImportSpeakers bounds one import so it can be verified within one request.
const MaxImportSpeakers = 200

// States a single slot can be in. A slot held by a voice is in use even when it
// has run out of trainings: its last voice keeps working until it is deleted.
const (
	SlotStateFree       = "free"
	SlotStateInUse      = "in_use"
	SlotStateExhausted  = "exhausted"
	SlotStateRetired    = "retired"
	SlotStateUnverified = "unverified"
)

// Import line statuses.
const (
	ImportImported       = "imported"
	ImportInvalid        = "invalid"
	ImportDuplicate      = "duplicate"
	ImportAlreadyPresent = "already_present"
)

// SlotRef is a stable reference to a speaker that does not reveal it.
func SlotRef(accountID int64, speakerID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", accountID, speakerID)))
	return hex.EncodeToString(sum[:])[:12]
}

// maskTail is how many trailing characters of a speaker a label shows.
const maskTail = 4

// maskPrefix is what a label shows of a speaker: the last four characters, or
// nothing for an id too short to give any away.
func maskPrefix(speakerID string) string {
	if len(speakerID) < 8 {
		return "S_****"
	}
	return "S_****" + speakerID[len(speakerID)-maskTail:]
}

// MaskSpeakers labels speakers for display, one label per distinct speaker.
// A label is the last four characters plus the first hex digits of the
// speaker's SHA-256, such as "S_****zpf2·3f9a", so speakers that share their last
// four characters can still be told apart. The hash is four digits long and grows
// by two for any speaker whose label would otherwise equal another's in the same
// batch, so labels within one call never repeat. A speaker passed twice gets the
// same label both times.
func MaskSpeakers(speakerIDs []string) map[string]string {
	byPrefix := map[string][]string{}
	seen := map[string]bool{}
	for _, id := range speakerIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		prefix := maskPrefix(id)
		byPrefix[prefix] = append(byPrefix[prefix], id)
	}
	labels := make(map[string]string, len(seen))
	for prefix, group := range byPrefix {
		sums := make(map[string]string, len(group))
		for _, id := range group {
			sum := sha256.Sum256([]byte(id))
			sums[id] = hex.EncodeToString(sum[:])
		}
		for _, id := range group {
			width := 4
			for ; width < len(sums[id]); width += 2 {
				unique := true
				for _, other := range group {
					if other != id && sums[other][:width] == sums[id][:width] {
						unique = false
						break
					}
				}
				if unique {
					break
				}
			}
			labels[id] = prefix + "·" + sums[id][:width]
		}
	}
	return labels
}

// MaskSpeaker labels one speaker; see MaskSpeakers.
func MaskSpeaker(speakerID string) string {
	return MaskSpeakers([]string{speakerID})[speakerID]
}

// SlotOrganization names the organization a slot is reserved for.
type SlotOrganization struct {
	OrganizationID          string `json:"organization_id"`
	OrganizationIssuer      string `json:"organization_issuer"`
	OrganizationEnvironment string `json:"organization_environment"`
}

// SlotDetail describes one speaker without revealing it.
type SlotDetail struct {
	Ref                string            `json:"slot_ref"`
	Label              string            `json:"slot_label"`
	AccountID          int64             `json:"account_id"`
	Organization       *SlotOrganization `json:"organization"`
	State              string            `json:"state"`
	RemainingTrainings *int              `json:"remaining_trainings"`
	MaxTrainings       int               `json:"max_trainings"`
	RetiredReason      string            `json:"retired_reason"`
	LastSyncedAt       *time.Time        `json:"last_synced_at"`
}

// InventoryCounts describes the whole inventory, whatever page is shown.
type InventoryCounts struct {
	Total      int64 `json:"total"`
	Assigned   int64 `json:"assigned"`
	Unassigned int64 `json:"unassigned"`
	// Allocatable speakers are unassigned, healthy and verified.
	Allocatable        int64 `json:"allocatable"`
	InUse              int64 `json:"in_use"`
	Exhausted          int64 `json:"exhausted"`
	Retired            int64 `json:"retired"`
	Unverified         int64 `json:"unverified"`
	RemainingTrainings int64 `json:"total_remaining_trainings"`
}

type InventoryFilter struct {
	// UserID limits the list to one organization's slots.
	UserID int64
	// Assignment is "", "assigned" or "unassigned".
	Assignment string
	State      string
	Limit      int
	Offset     int
}

func (f InventoryFilter) Validate() error {
	switch f.Assignment {
	case "", "assigned", "unassigned":
	default:
		return ErrSlotRequest
	}
	switch f.State {
	case "", SlotStateFree, SlotStateInUse, SlotStateExhausted, SlotStateRetired, SlotStateUnverified:
	default:
		return ErrSlotRequest
	}
	if f.UserID < 0 || f.Limit < 1 || f.Limit > 500 || f.Offset < 0 || f.Offset > 1_000_000 {
		return ErrSlotRequest
	}
	return nil
}

type Inventory struct {
	Counts *InventoryCounts `json:"counts,omitempty"`
	// Matched is how many slots satisfy the filter, across all pages.
	Matched int64        `json:"matched"`
	Limit   int          `json:"limit"`
	Offset  int          `json:"offset"`
	Slots   []SlotDetail `json:"slots"`
}

// SlotImport adds prepaid speakers to the inventory. Imported speakers belong to
// no organization until they are assigned.
type SlotImport struct {
	RequestID  string   `json:"request_id"`
	AccountID  int64    `json:"account_id"`
	SpeakerIDs []string `json:"speaker_ids"`
	Reason     string   `json:"reason"`
}

func (c SlotImport) Validate() error {
	id, err := uuid.Parse(c.RequestID)
	if err != nil || id == uuid.Nil || id.String() != c.RequestID || c.AccountID <= 0 || len(c.SpeakerIDs) < 1 || len(c.SpeakerIDs) > MaxImportSpeakers ||
		!utf8.ValidString(c.Reason) || strings.TrimSpace(c.Reason) != c.Reason || utf8.RuneCountInString(c.Reason) < 1 || utf8.RuneCountInString(c.Reason) > 500 {
		return ErrSlotRequest
	}
	for _, speaker := range c.SpeakerIDs {
		if len(speaker) > 200 {
			return ErrSlotRequest
		}
	}
	return nil
}

func (c SlotImport) Digest() string {
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ImportLine reports one submitted entry by position. It never echoes the entry.
type ImportLine struct {
	Index  int    `json:"index"`
	Label  string `json:"slot_label,omitempty"`
	Status string `json:"status"`
}

type ImportReconcile struct {
	Verified     int `json:"verified"`
	Unconfirmed  int `json:"unconfirmed"`
	Activated    int `json:"activated"`
	Exhausted    int `json:"exhausted"`
	RecordErrors int `json:"record_errors"`
}

type ImportResult struct {
	RequestID      string           `json:"request_id"`
	AccountID      int64            `json:"account_id"`
	Submitted      int              `json:"submitted"`
	Imported       int              `json:"imported"`
	Invalid        int              `json:"invalid"`
	Duplicate      int              `json:"duplicate"`
	AlreadyPresent int              `json:"already_present"`
	Lines          []ImportLine     `json:"lines"`
	Reconcile      *ImportReconcile `json:"reconcile,omitempty"`
}

// SlotAssign gives an organization more slots than it has. It is the same
// reservation as setting a total, expressed as a number to add.
type SlotAssign struct {
	RequestID       string `json:"request_id"`
	ExpectedUserID  int64  `json:"expected_user_id"`
	ExpectedVersion int64  `json:"expected_version"`
	Count           int64  `json:"count"`
	Reason          string `json:"reason"`
}

func (c SlotAssign) Validate() error {
	id, err := uuid.Parse(c.RequestID)
	if err != nil || id == uuid.Nil || id.String() != c.RequestID || c.ExpectedUserID <= 0 || c.ExpectedVersion < 0 || c.ExpectedVersion == math.MaxInt64 || c.Count < 1 || c.Count > 1_000_000 || !utf8.ValidString(c.Reason) || strings.TrimSpace(c.Reason) != c.Reason || utf8.RuneCountInString(c.Reason) < 1 || utf8.RuneCountInString(c.Reason) > 500 {
		return ErrSlotRequest
	}
	return nil
}

func (c SlotAssign) Digest() string {
	b, _ := json.Marshal(struct {
		Kind string `json:"kind"`
		SlotAssign
	}{"assign", c})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// InventoryStore is the slot store's inventory side. It is separate from
// SlotAdministration so existing stores and fixtures are not forced to grow it.
type InventoryStore interface {
	SlotInventory(context.Context, InventoryFilter, bool) (*Inventory, error)
	// ImportSlots records the speakers and an audit receipt. It returns the
	// speakers newly added, or imported earlier and never verified, which still need
	// their trainings checked with the supplier, and whether
	// the request was already applied.
	ImportSlots(context.Context, SlotImport, int64) (*ImportResult, []Slot, bool, error)
	RecordImportReconcile(context.Context, string, ImportReconcile) error
	AssignSlots(context.Context, int64, []Slot, SlotAssign, int64) (*SlotSummary, error)
}

// ImportedSlotSource lists the speakers imported for a supplier account.
type ImportedSlotSource interface {
	ImportedSlots(context.Context, int64) ([]Slot, error)
}

// InventoryManager is what the admin API uses.
type InventoryManager interface {
	SlotInventory(context.Context, InventoryFilter) (*Inventory, error)
	OrganizationSlotItems(context.Context, InventoryFilter) (*Inventory, error)
	ImportSlots(context.Context, SlotImport, int64) (*ImportResult, error)
	AssignOrganizationSlots(context.Context, int64, []int64, SlotAssign, int64) (*SlotSummary, error)
}

// ImportEntry is a valid, first-seen speaker and its 1-based place in the request.
type ImportEntry struct {
	Index     int
	SpeakerID string
	// Label is the display label, distinct from every other speaker's in the request.
	Label string
}

// ParseImport sorts submitted entries into valid, new speakers and everything
// else, which is reported by position and never echoed.
func ParseImport(entries []string) (valid []ImportEntry, lines []ImportLine) {
	seen := map[string]bool{}
	var speakers []string
	// duplicateOf maps a duplicate line's position in lines to its speaker.
	duplicateOf := map[int]string{}
	for i, raw := range entries {
		speaker := strings.TrimSpace(raw)
		switch {
		case !prepaidSpeakerID.MatchString(speaker):
			lines = append(lines, ImportLine{Index: i + 1, Status: ImportInvalid})
		case seen[speaker]:
			duplicateOf[len(lines)] = speaker
			lines = append(lines, ImportLine{Index: i + 1, Status: ImportDuplicate})
		default:
			seen[speaker] = true
			speakers = append(speakers, speaker)
			valid = append(valid, ImportEntry{Index: i + 1, SpeakerID: speaker})
		}
	}
	// Labels are made over the whole request so that no two speakers share one.
	labels := MaskSpeakers(speakers)
	for i := range valid {
		valid[i].Label = labels[valid[i].SpeakerID]
	}
	for pos, speaker := range duplicateOf {
		lines[pos].Label = labels[speaker]
	}
	return valid, lines
}

func (s *Service) inventoryStore() (InventoryStore, error) {
	store, ok := s.Store.(InventoryStore)
	if !ok {
		return nil, mediatasks.ErrUnavailable
	}
	return store, nil
}

func (s *Service) SlotInventory(ctx context.Context, f InventoryFilter) (*Inventory, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	store, err := s.inventoryStore()
	if err != nil {
		return nil, err
	}
	return store.SlotInventory(ctx, f, true)
}

// OrganizationSlotItems lists the slots reserved for one organization.
func (s *Service) OrganizationSlotItems(ctx context.Context, f InventoryFilter) (*Inventory, error) {
	if f.UserID <= 0 {
		return nil, ErrSlotRequest
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	store, err := s.inventoryStore()
	if err != nil {
		return nil, err
	}
	return store.SlotInventory(ctx, f, false)
}

func (s *Service) AssignOrganizationSlots(ctx context.Context, userID int64, groups []int64, change SlotAssign, actorID int64) (*SlotSummary, error) {
	if err := change.Validate(); err != nil {
		return nil, err
	}
	if change.ExpectedUserID != userID {
		return nil, ErrSlotIdentity
	}
	if actorID <= 0 {
		return nil, ErrSlotRequest
	}
	store, err := s.inventoryStore()
	if err != nil {
		return nil, err
	}
	slots, err := s.organizationSlots(ctx, userID, groups)
	if err != nil {
		return nil, err
	}
	return store.AssignSlots(ctx, userID, slots, change, actorID)
}

// ImportSlots adds speakers to the inventory and then asks the supplier how many
// trainings each new one has left. Until a speaker is verified it is not offered.
func (s *Service) ImportSlots(ctx context.Context, change SlotImport, actorID int64) (*ImportResult, error) {
	if err := change.Validate(); err != nil {
		return nil, err
	}
	if actorID <= 0 {
		return nil, ErrSlotRequest
	}
	store, err := s.inventoryStore()
	if err != nil {
		return nil, err
	}
	result, added, replay, err := store.ImportSlots(ctx, change, actorID)
	if err != nil || replay || len(added) == 0 {
		return result, err
	}
	reconcileStore, ok := s.Store.(ReconcileStore)
	if !ok || s.Supplier == nil {
		return result, nil
	}
	only := map[Slot]bool{}
	for _, slot := range added {
		only[slot] = true
	}
	reconciler := &Reconciler{Store: reconcileStore, Supplier: s.Supplier, Execute: true, Timeout: 20 * time.Second, Workers: 8,
		Only: func(account int64, speaker string) bool { return only[Slot{AccountID: account, SpeakerID: speaker}] }}
	// Verification must outlive a caller that gives up: the speakers are recorded.
	verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	report, err := reconciler.Run(verify)
	if err != nil {
		return result, nil
	}
	outcome := ImportReconcile{}
	for _, account := range report.Accounts {
		outcome.Verified += account.Verified
		outcome.Unconfirmed += account.Unconfirmed
		outcome.Activated += account.Activated
		outcome.Exhausted += account.Exhausted
		outcome.RecordErrors += account.Err
	}
	result.Reconcile = &outcome
	if err = store.RecordImportReconcile(verify, change.RequestID, outcome); err != nil {
		return result, nil
	}
	return result, nil
}

// SortLines orders import lines by their position in the request.
func SortLines(lines []ImportLine) {
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Index < lines[j].Index })
}
