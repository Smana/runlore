// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"io"
	"log/slog"
	"testing"
)

func TestBuildInvestigationSelfHealed(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
		want bool
	}{
		{"top transient, second change", `{"root_causes":[{"summary":"a","category":"transient"},{"summary":"b","category":"change"}]}`, true},
		{"spelled loosely", `{"root_causes":[{"summary":"a","category":" Transient "}]}`, true},
		{"top change, second transient", `{"root_causes":[{"summary":"a","category":"change"},{"summary":"b","category":"transient"}]}`, false},
		{"no root cause", `{"root_causes":[]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := parseFindings(tc.json)
			if err != nil {
				t.Fatal(err)
			}
			if inv.SelfHealed != tc.want {
				t.Fatalf("SelfHealed = %v, want %v", inv.SelfHealed, tc.want)
			}
		})
	}
}

// The review can drop the top cause: what matters is the one that is left.
func TestVerdictsSelfHealedFollowsTheSurvivingCause(t *testing.T) {
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range []struct {
		name, args string
		drop       int
		want       bool
	}{
		{"the transient cause is dropped", `{"root_causes":[{"summary":"a","category":"transient"},{"summary":"b","category":"change"}]}`, 0, false},
		{"a transient cause is left", `{"root_causes":[{"summary":"a","category":"change"},{"summary":"b","category":"transient"}]}`, 0, true},
		{"every cause is dropped", `{"root_causes":[{"summary":"a","category":"transient"}]}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := parseFindings(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			out := applyVerdicts(li, Request{}, inv, []verdict{{Index: tc.drop, Verdict: "reject"}}, false, reviewContext{})
			if out.SelfHealed != tc.want {
				t.Fatalf("SelfHealed = %v, want %v", out.SelfHealed, tc.want)
			}
		})
	}
}
