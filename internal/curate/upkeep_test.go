// SPDX-License-Identifier: Apache-2.0

package curate

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

// The shared upkeep PR edits merged entries: no pass closes, rebuilds or labels it.
func TestPassesLeaveTheUpkeepPRAlone(t *testing.T) {
	upkeep := providers.CuratedIssue{Number: 7, Title: "KB upkeep: affected resources",
		Labels: []string{"runlore", "runlore-upkeep"}, UpdatedAt: time.Now().Add(-1000 * time.Hour)}
	ctx := context.Background()

	t.Run("stale sweep and dedup", func(t *testing.T) {
		twin := upkeep
		twin.Number = 8
		f := &fakeForge{prs: []providers.CuratedIssue{upkeep, twin}}
		if err := (Lifecycle{Forge: f, StaleAfter: time.Hour, Log: discardLog()}).Run(ctx); err != nil {
			t.Fatal(err)
		}
		if err := (Dedup{Forge: f, Log: slog.Default()}).Run(ctx); err != nil {
			t.Fatal(err)
		}
		if len(f.closed) != 0 {
			t.Fatalf("closed %v", f.closed)
		}
	})

	t.Run("refresh", func(t *testing.T) {
		st := rfState(func(st *providers.EntryPRState) { st.Branch = "runlore/kb-upkeep" })
		f := &fakeRefresh{open: []providers.CuratedIssue{upkeep}, states: map[int]providers.EntryPRState{7: st}}
		r := RefreshEntries{Forge: f, Evidence: rfHeld, Log: discardLog()}
		if res, err := r.Once(ctx); err != nil || len(f.calls) != 0 || len(res.Refused) != 0 {
			t.Fatalf("%+v %v %q", res, err, f.calls)
		}
		r.Only = 7
		if err := r.Run(ctx); err == nil || len(f.calls) != 0 {
			t.Fatalf("--pr must refuse it: %v %q", err, f.calls)
		}
	})

	// A human's labels must not put it in the merge automation's shape either.
	t.Run("queue on resolution", func(t *testing.T) {
		pr := upkeep
		pr.Labels = []string{"runlore", "runlore-upkeep", "solved", "accepted"}
		f := &recordingForge{prs: []providers.CuratedIssue{pr}}
		q := Queue{Forge: f, Checker: LedgerResolutionChecker{Ledger: fakeLedger{}}, Log: discardLog()}
		if err := q.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if len(f.relabel) != 0 {
			t.Fatalf("relabelled %v", f.relabel)
		}
	})
}
