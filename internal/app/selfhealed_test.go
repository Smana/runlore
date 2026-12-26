// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

type healedCurator struct{ got *bool }

func (c healedCurator) Curate(_ context.Context, inv providers.Investigation) (providers.Ref, error) {
	*c.got = inv.SelfHealed
	return providers.Ref{}, nil
}

func TestOnCompleteSelfHealedWhenEveryAlertResolved(t *testing.T) {
	start := time.Now().Add(-10 * time.Minute)
	during := start.Add(time.Minute)
	for _, tc := range []struct {
		name     string
		resolved map[string]time.Time
		refired  string
		already  bool
		want     bool
	}{
		{name: "all resolved", resolved: map[string]time.Time{"a": during, "b": during}, want: true},
		{name: "only some", resolved: map[string]time.Time{"a": during}},
		{name: "one resolved before the investigation", resolved: map[string]time.Time{"a": during, "b": start.Add(-time.Minute)}},
		{name: "one fired again", resolved: map[string]time.Time{"a": during, "b": during}, refired: "b"},
		{name: "a transient cause stays self-healed", already: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			for fp, at := range tc.resolved {
				if _, _, err := ledger.Resolve(fp, at); err != nil {
					t.Fatal(err)
				}
			}
			if tc.refired != "" {
				ledger.Firing(tc.refired)
			}
			var got bool
			found := providers.Investigation{Title: "t", Fingerprint: "a", Fingerprints: []string{"a", "b"},
				InvestigationStartedAt: start, SelfHealed: tc.already}
			onInvestigationComplete(context.Background(), found, ledger, nil, healedCurator{&got},
				notify.NewMulti(discardLog()), nil, nil, nil, discardLog())
			if got != tc.want {
				t.Fatalf("SelfHealed = %v, want %v", got, tc.want)
			}
		})
	}
}
