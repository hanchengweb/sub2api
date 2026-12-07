// Package voiceassets owns private, account-bound official and cloned voices.
package voiceassets

import (
	"context"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"time"
)

const MaxSampleBytes = 8 << 20

var (
	// ErrCloneDisabled means the organization has no clone allowance at all:
	// no policy row, or a policy with zero slots.
	ErrCloneDisabled = errors.New("voice_clone_disabled")
	// ErrNoSlot means cloning is enabled but every slot is held, exhausted or retired.
	ErrNoSlot  = errors.New("voice_clone_slot_unavailable")
	ErrConsent = errors.New("voice_clone_consent_required")
)

// CloneState tells whether an organization may start a clone right now. The two
// refusals are different problems for an operator: enable cloning, or add slots.
type CloneState string

const (
	CloneAvailable       CloneState = "available"
	CloneDisabled        CloneState = "voice_clone_disabled"
	CloneSlotUnavailable CloneState = "voice_clone_slot_unavailable"
)

// SlotUsage counts an organization's clone allowance for the member asking, so a
// refusal can say why. It carries numbers only: no names, assets or speakers.
type SlotUsage struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
	// Mine is how many of the used slots hold the asking member's own voices.
	Mine int64 `json:"mine"`
	// Exhausted and Retired count free reserved speakers that cannot be trained
	// again: no trainings left, or closed for any other reason.
	Exhausted int64 `json:"exhausted"`
	Retired   int64 `json:"retired"`
}

// A claim stores CodeVerificationPending and clears it only right before the
// training request, so an asset that still carries it never sent one.
// CodeNotSubmitted is where such an attempt ends: the asset has failed and may be
// deleted, which frees its speaker.
const (
	CodeVerificationPending = "voice_clone_verification_pending"
	CodeNotSubmitted        = "voice_clone_not_submitted"
	NotSubmittedMessage     = "训练没有提交到供应商，可以删除这条后重新克隆。"
)

// SubmitWindow is how long after its claim a clone request may still be working.
// The preflight and the training share a 90 second budget.
const SubmitWindow = 5 * time.Minute

// Reasons a speaker slot is retired; they are stored in retired_reason.
const (
	RetireExhausted = "trainings_exhausted"
	RetireActivated = "supplier_activated"
	RetireExternal  = "external_trained"
)

type Asset struct {
	ID            string                `json:"id"`
	Kind          string                `json:"kind"`
	Name          string                `json:"name"`
	Model         string                `json:"model"`
	SourceVoice   string                `json:"source_voice,omitempty"`
	Enabled       bool                  `json:"enabled"`
	Status        string                `json:"status"`
	CanSynthesize bool                  `json:"can_synthesize"`
	Error         *mediatasks.TaskError `json:"error,omitempty"`
	CreatedAt     time.Time             `json:"created_at"`
	UpdatedAt     time.Time             `json:"updated_at"`
	Owner         mediatasks.Owner      `json:"-"`
	SpeakerID     string                `json:"-"`
	AccountID     int64                 `json:"-"`
	RequestID     string                `json:"-"`
	Digest        string                `json:"-"`
	Deleted       bool                  `json:"-"`
	// Recycled is set by a claim of a speaker this platform trained and released.
	Recycled bool `json:"-"`
	// TrainingBaseline is the supplier's remaining trainings before overwriting a
	// recycled speaker; a later "ready" only counts once that number has dropped.
	TrainingBaseline *int `json:"-"`
	// Remaining and RetireSlot carry supplier facts to the slot row on update.
	Remaining    *int   `json:"-"`
	RetireSlot   bool   `json:"-"`
	RetireReason string `json:"-"`
}

func (a *Asset) Public() *Asset {
	v := *a
	v.CanSynthesize = v.Enabled && !v.Deleted && v.Status == "ready"
	if v.Kind == "official" {
		v.SourceVoice = v.SpeakerID
	}
	return &v
}

type Slot struct {
	AccountID int64  `json:"account_id"`
	SpeakerID string `json:"speaker_id"`
}
type Store interface {
	List(context.Context, mediatasks.Owner) ([]*Asset, error)
	Get(context.Context, mediatasks.Owner, string) (*Asset, error)
	CreateOfficial(context.Context, *Asset) error
	ClaimClone(context.Context, *Asset, []Slot) (*Asset, bool, error)
	Patch(context.Context, mediatasks.Owner, string, *string, *bool) (*Asset, error)
	Delete(context.Context, mediatasks.Owner, string) error
	UpdateTraining(context.Context, *Asset) error
	// BeginTraining clears the pending marker before the training request. It
	// reports false when the attempt was given up or deleted in the meantime, and
	// then no training may be sent.
	BeginTraining(context.Context, *Asset) (bool, error)
	// AbandonClone fails a clone that still carries the pending marker and is older
	// than the given age; any other asset is left as it is.
	AbandonClone(context.Context, string, time.Duration) error
	CloneUsage(context.Context, mediatasks.Owner) (SlotUsage, error)
	// CloneState reports whether the organization may clone now. Only slots
	// reserved for the organization count; there is no shared pool to borrow from.
	CloneState(context.Context, mediatasks.Owner, []Slot) (CloneState, error)
}
type Routes interface {
	Resolve(context.Context, mediatasks.Owner, string, string) (mediatasks.Provider, error)
	Reopen(context.Context, mediatasks.Owner, *mediatasks.Task) (mediatasks.Provider, error)
	CloneSlots(context.Context, mediatasks.Owner) ([]Slot, error)
}
type TrainingResult struct {
	Status, ErrorCode string
	// Activated speakers are permanently fixed by the supplier and cannot retrain.
	Activated bool
	// Remaining is the supplier's available_training_times, when reported.
	Remaining *int
}

// Reusable reports whether a speaker this platform already trained may be
// trained again: training has finished, it is not activated, and attempts remain.
func (r TrainingResult) Reusable() bool {
	return (r.Status == "ready" || r.ErrorCode == "voice_clone_training_failed") && !r.Activated && r.Remaining != nil && *r.Remaining > 0
}

// Unusable reports a definitive supplier answer that the speaker can never be
// trained by a new clone, so the slot must not be offered again.
func (r TrainingResult) Unusable() bool {
	return r.Activated || (r.Remaining != nil && *r.Remaining == 0)
}

type Supplier interface {
	Train(context.Context, mediatasks.Provider, string, string, string, []byte, string) TrainingResult
	Query(context.Context, mediatasks.Provider, string, string) TrainingResult
}
