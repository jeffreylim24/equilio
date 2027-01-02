package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/jeffreylim24/equilio/backend/db"
)

// reconcileInterval is how often the running server checks its ledger.
const reconcileInterval = time.Hour

// Report lists every place where the ledger does not add up. A clean ledger has no
// unbalanced transfers, no balance mismatches, no transfers without entries and a total of 0.
type Report struct {
	UnbalancedTransfers     []db.ListUnbalancedTransfersRow `json:"unbalanced_transfers"`
	BalanceMismatches       []db.ListBalanceMismatchesRow   `json:"balance_mismatches"`
	TransfersWithoutEntries []int64                         `json:"transfers_without_entries"`
	LedgerTotal             int64                           `json:"ledger_total"`
}

// Clean reports whether every check passed.
func (r Report) Clean() bool {
	return len(r.UnbalancedTransfers) == 0 &&
		len(r.BalanceMismatches) == 0 &&
		len(r.TransfersWithoutEntries) == 0 &&
		r.LedgerTotal == 0
}

// reconcile runs the ledger checks and returns what each one found. An error means a
// check could not run, not that the ledger is wrong.
//
// The checks run as separate statements, so each sees its own snapshot. That is safe because
// each check is self-contained and no result is compared with another's.
func reconcile(ctx context.Context, q *db.Queries) (Report, error) {
	var r Report
	var err error

	r.UnbalancedTransfers, err = q.ListUnbalancedTransfers(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("list unbalanced transfers: %w", err)
	}
	r.BalanceMismatches, err = q.ListBalanceMismatches(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("list balance mismatches: %w", err)
	}
	// A transfer with no entries moved no money, so the checks above can't see it; it is still
	// a receipt for a movement that never happened.
	r.TransfersWithoutEntries, err = q.ListTransfersWithoutEntries(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("list transfers without entries: %w", err)
	}
	r.LedgerTotal, err = q.GetLedgerTotal(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("get ledger total: %w", err)
	}
	return r, nil
}

// logReconciliation checks the ledger and logs the result: clean, what is wrong, or that it could
// not be checked.
func logReconciliation(ctx context.Context, q *db.Queries) {
	report, err := reconcile(ctx, q)
	if err != nil {
		log.Printf("ledger not checked: %v", err)
		return
	}
	if report.Clean() {
		log.Print("ledger clean")
		return
	}
	details, err := json.Marshal(report)
	if err != nil {
		log.Printf("LEDGER PROBLEM: encode report: %v", err)
		return
	}
	log.Printf("LEDGER PROBLEM: %s", details)
}
