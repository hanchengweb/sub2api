package voiceassets

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mediatasks"
	"github.com/google/uuid"
)

// AllConfiguredSlots lists every prepaid speaker an account's inventory names,
// shared and per-organization alike. It is for inventory-wide maintenance; clone
// routing only ever sees the lists that apply to one organization.
func AllConfiguredSlots(accountID int64, extra map[string]any) []Slot {
	slots := ConfiguredSlots(accountID, 0, extra)
	raw, _ := json.Marshal(extra["voice_clone_speaker_ids_by_user"])
	var byUser map[string]json.RawMessage
	if json.Unmarshal(raw, &byUser) != nil {
		return SortedSlots(slots)
	}
	users := make([]string, 0, len(byUser))
	for user := range byUser {
		users = append(users, user)
	}
	sort.Strings(users)
	for _, user := range users {
		id, err := strconv.ParseInt(user, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		slots = append(slots, ConfiguredSlots(accountID, id, extra)...)
	}
	return SortedSlots(slots)
}

// ReconcileAccount is one supplier account and every speaker known for it. The
// provider key stays inside Provider; callers must never print this value.
type ReconcileAccount struct {
	Provider mediatasks.Provider
	Speakers []string
}

// SupplierFacts are what the supplier reports for one speaker.
type SupplierFacts struct {
	Remaining int
	Activated bool
}

// ReconcileStore reads the inventory and records supplier facts.
type ReconcileStore interface {
	ReconcileInventory(context.Context) ([]ReconcileAccount, error)
	RecordSupplierFacts(context.Context, int64, string, SupplierFacts) error
}

// ReconcileReport counts outcomes only. It carries no speaker ID or credential;
// speakers are named by their position within the account's sorted list.
type ReconcileReport struct {
	Accounts []ReconcileAccountReport
}

type ReconcileAccountReport struct {
	AccountID                                                  int64
	Speakers, Verified, Unconfirmed, Activated, Exhausted, Err int
	Lines                                                      []string
}

// Reconciler asks the supplier for the trainings left on each speaker. It only
// reads: it never trains, never changes a voice and never spends a training.
type Reconciler struct {
	Store    ReconcileStore
	Supplier Supplier
	// Execute records what the supplier reports; otherwise nothing is written.
	Execute bool
	Timeout time.Duration
	// Only, when set, limits the run to the speakers it accepts.
	Only func(accountID int64, speaker string) bool
	// Workers is how many supplier queries run at once; zero or one is serial.
	Workers int
}

func (r *Reconciler) Run(ctx context.Context) (*ReconcileReport, error) {
	accounts, err := r.Store.ReconcileInventory(ctx)
	if err != nil {
		return nil, err
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	workers := max(r.Workers, 1)
	report := &ReconcileReport{}
	for _, account := range accounts {
		item := ReconcileAccountReport{AccountID: account.Provider.AccountID}
		type target struct {
			index   int
			speaker string
		}
		var targets []target
		for i, speaker := range account.Speakers {
			if r.Only == nil || r.Only(account.Provider.AccountID, speaker) {
				targets = append(targets, target{i, speaker})
			}
		}
		item.Speakers = len(targets)
		if r.Only != nil && len(targets) == 0 {
			continue
		}
		type outcome struct {
			line        string
			unconfirmed bool
			activated   bool
			exhausted   bool
			recordErr   bool
		}
		outcomes := make([]outcome, len(targets))
		gate := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for n, t := range targets {
			wg.Add(1)
			gate <- struct{}{}
			go func() {
				defer func() { <-gate; wg.Done() }()
				call, cancel := context.WithTimeout(ctx, timeout)
				result := r.Supplier.Query(call, account.Provider, uuid.NewString(), t.speaker)
				cancel()
				label := "speaker#" + strconv.Itoa(t.index+1)
				// A count is only trusted when the supplier answered with one; transport
				// doubt and rejections leave the speaker unverified and unchanged.
				if result.Remaining == nil {
					outcomes[n] = outcome{line: label + " unconfirmed", unconfirmed: true}
					return
				}
				o := outcome{line: label + " remaining=" + strconv.Itoa(*result.Remaining) + " activated=" + strconv.FormatBool(result.Activated)}
				if result.Activated {
					o.activated = true
				} else if *result.Remaining == 0 {
					o.exhausted = true
				}
				if r.Execute {
					if err := r.Store.RecordSupplierFacts(ctx, account.Provider.AccountID, t.speaker, SupplierFacts{Remaining: *result.Remaining, Activated: result.Activated}); err != nil {
						o.recordErr = true
						o.line += " record_failed"
					}
				}
				outcomes[n] = o
			}()
		}
		wg.Wait()
		for _, o := range outcomes {
			item.Lines = append(item.Lines, o.line)
			switch {
			case o.unconfirmed:
				item.Unconfirmed++
				continue
			default:
				item.Verified++
			}
			if o.activated {
				item.Activated++
			}
			if o.exhausted {
				item.Exhausted++
			}
			if o.recordErr {
				item.Err++
			}
		}
		report.Accounts = append(report.Accounts, item)
	}
	return report, nil
}
