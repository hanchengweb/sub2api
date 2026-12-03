// Command voice-slot-reconcile asks the speech supplier how many trainings each
// prepaid clone speaker has left and records the answer. It only reads from the
// supplier: it never trains a voice and never spends a training. It is a dry run
// unless --execute is given, and it prints counts only, never a speaker ID or key.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/voiceassets"
)

func main() {
	execute := flag.Bool("execute", false, "record the supplier's counts (default is a dry run that writes nothing)")
	timeout := flag.Duration("timeout", 30*time.Second, "time allowed for each supplier query")
	flag.Parse()

	cfg, err := config.LoadForBootstrap()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	client, db, err := repository.InitEnt(cfg)
	if err != nil {
		log.Fatalf("initialize database: %v", err)
	}
	defer func() { _ = client.Close() }()

	store, ok := repository.NewOrganizationVoiceAssetRepository(db).(voiceassets.ReconcileStore)
	if !ok {
		log.Fatal("voice repository cannot reconcile")
	}
	reconciler := &voiceassets.Reconciler{Store: store, Supplier: voiceassets.NewOfficialSupplier(), Execute: *execute, Timeout: *timeout}
	report, err := reconciler.Run(context.Background())
	if err != nil {
		log.Fatalf("reconcile failed: %v", err)
	}
	mode := "dry-run"
	if *execute {
		mode = "execute"
	}
	failed := 0
	fmt.Printf("mode=%s accounts=%d\n", mode, len(report.Accounts))
	for _, a := range report.Accounts {
		fmt.Printf("account=%d speakers=%d verified=%d unconfirmed=%d activated=%d exhausted=%d record_errors=%d\n",
			a.AccountID, a.Speakers, a.Verified, a.Unconfirmed, a.Activated, a.Exhausted, a.Err)
		for _, line := range a.Lines {
			fmt.Printf("  %s\n", line)
		}
		failed += a.Unconfirmed + a.Err
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "%d speaker(s) were not verified; rerun before relying on the inventory\n", failed)
		os.Exit(1)
	}
}
