package mediatasks

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"
)

const (
	// ReconcileAge is how long an audio task may stay unresolved before it is
	// considered lost. The task row is the only evidence, so the margin is wide.
	ReconcileAge = 24 * time.Hour
	// ReconcileBatchLimit bounds one sweep; the next sweep continues from the oldest left.
	ReconcileBatchLimit = 200
	// ReconcileSampleLimit bounds the task ids carried in a report.
	ReconcileSampleLimit = 20
)

// ReconcileConfig: the sweep always reports; it settles only when Execute is set.
type ReconcileConfig struct {
	Execute bool
}

func ReconcileConfigFromEnv() ReconcileConfig {
	return ReconcileConfig{Execute: os.Getenv("WXM_MEDIA_RECONCILE_EXECUTE") == "true"}
}

// ReconcileReport describes the audio tasks that are unresolved for longer than
// the cutoff and carry no output, whether or not they were settled.
type ReconcileReport struct {
	Candidates    int64            `json:"candidates"`
	Units         int64            `json:"units"`
	OldestSince   *time.Time       `json:"oldest_since,omitempty"`
	ByErrorCode   map[string]int64 `json:"by_error_code"`
	SampleTaskIDs []string         `json:"sample_task_ids"`
	Executed      bool             `json:"executed"`
	Reconciled    int64            `json:"reconciled"`
	ReleasedUnits int64            `json:"released_units"`
	// Skipped counts candidates that changed (resolved, gained output) between
	// the scan and the settlement; they are left untouched.
	Skipped int64 `json:"skipped"`
}

// ReconcileStore is implemented by the task store.
type ReconcileStore interface {
	// ReconcileUnresolvedAudio reports tasks with kind audio, status indeterminate,
	// no output and no change since cutoff. With execute set it marks each one
	// failed, settles it zero, and writes an audit row, one transaction per task.
	ReconcileUnresolvedAudio(ctx context.Context, cutoff time.Time, limit int, execute bool) (ReconcileReport, error)
}

type Reconciler struct {
	Store  ReconcileStore
	Config ReconcileConfig
	Now    func() time.Time
}

func (r *Reconciler) Run(ctx context.Context) (ReconcileReport, error) {
	if r.Store == nil {
		return ReconcileReport{}, ErrUnavailable
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	return r.Store.ReconcileUnresolvedAudio(ctx, now().UTC().Add(-ReconcileAge), ReconcileBatchLimit, r.Config.Execute)
}

func (r *Reconciler) sweep(ctx context.Context) error {
	report, err := r.Run(ctx)
	if err != nil {
		return err
	}
	if report.Candidates == 0 {
		return nil
	}
	codes := make([]string, 0, len(report.ByErrorCode))
	for code, n := range report.ByErrorCode {
		codes = append(codes, fmt.Sprintf("%s=%d", code, n))
	}
	sort.Strings(codes)
	oldest := ""
	if report.OldestSince != nil {
		oldest = report.OldestSince.UTC().Format(time.RFC3339)
	}
	log.Printf("media_reconcile execute=%t candidates=%d units=%d oldest_since=%s by_error_code=%s reconciled=%d released_units=%d skipped=%d sample=%s",
		report.Executed, report.Candidates, report.Units, oldest, strings.Join(codes, ","), report.Reconciled, report.ReleasedUnits, report.Skipped, strings.Join(report.SampleTaskIDs, ","))
	return nil
}

// Start returns an idempotent stop function. The first sweep waits a minute so a
// restart loop never settles anything before the service is healthy.
func (r *Reconciler) Start() func() {
	if r == nil || r.Store == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			call, stop := context.WithTimeout(ctx, 5*time.Minute)
			err := r.sweep(call)
			stop()
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("media_reconcile sweep failed: %v", err)
			}
			timer.Reset(time.Hour)
		}
	}()
	return func() { cancel(); <-done }
}
