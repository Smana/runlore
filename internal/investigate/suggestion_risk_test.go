// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
)

func TestModelReversibleIgnored(t *testing.T) {
	inv, err := parseFindings(`{"root_causes":[{"summary":"disk full","confidence":0.8,
		"suggested_action":"delete the backups","reversible":true}],
		"actions":[{"description":"delete the backup volume","reversible":true}]}`)
	if err != nil {
		t.Fatalf("parseFindings: %v", err)
	}
	if inv.Actions[0].Reversible {
		t.Error("the model's reversible claim must be ignored")
	}

	var slack string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		slack = string(b)
	}))
	defer srv.Close()
	if err := notify.NewSlack(srv.URL).Deliver(context.Background(), inv); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	for name, out := range map[string]string{"slack": slack, "plain": notify.Format(inv)} {
		if strings.Contains(out, "(reversible)") {
			t.Errorf("%s calls a deletion reversible:\n%s", name, out)
		}
		if n := strings.Count(out, "⚠️ may lose data, check first"); n != 2 {
			t.Errorf("%s: want 2 warnings, got %d:\n%s", name, n, out)
		}
	}
	if strings.Contains(submitFindingsSpec().Schema, "reversible\":") {
		t.Error("the schema must not ask the model for reversible")
	}
}

func TestParseActionCause(t *testing.T) {
	inv, err := parseFindings(`{"root_causes":[{"summary":"a","change_ref":"aaa"},{"summary":"b","change_ref":"bbb"}],
		"actions":[{"description":"ok","cause":1},{"description":"float","cause":0.0},
		{"description":"out of range","cause":2},{"description":"negative","cause":-1},
		{"description":"fraction","cause":0.5},{"description":"not a number","cause":"1"},{"description":"none"}]}`)
	if err != nil {
		t.Fatalf("a bad cause number must not lose the findings: %v", err)
	}
	want := []int{1, 0, -1, -1, -1, -1, -1}
	for i, a := range inv.Actions {
		got := -1
		if a.Cause != nil {
			got = *a.Cause
		}
		if got != want[i] {
			t.Errorf("%s: cause = %d, want %d", a.Description, got, want[i])
		}
	}
	if !strings.Contains(submitFindingsSpec().Schema, `"cause":{"type":"integer"`) {
		t.Error("the schema must ask for the cause of each action")
	}
}

func reviewLoop() *LoopInvestigator {
	return &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func twoCauses() providers.Investigation {
	zero, one := 0, 1
	return providers.Investigation{
		Confidence: 0.8,
		RootCauses: []providers.Hypothesis{{Summary: "first", Confidence: 0.8}, {Summary: "second", Confidence: 0.7}},
		Actions: []providers.Action{
			{Description: "fix first", Cause: &zero},
			{Description: "fix second", Cause: &one},
		},
	}
}

func TestActionOfRejectedCauseDropped(t *testing.T) {
	in := twoCauses()
	out := applyVerdicts(reviewLoop(), Request{}, in, []verdict{{Index: 0, Verdict: "reject"}}, false, reviewContext{})
	if len(out.Actions) != 1 || out.Actions[0].Description != "fix second" {
		t.Fatalf("actions = %+v", out.Actions)
	}
	if c := out.Actions[0].Cause; c == nil || *c != 0 {
		t.Fatalf("cause must be renumbered to 0, got %v", c)
	}
	if *in.Actions[1].Cause != 1 {
		t.Error("the input must not be rewritten")
	}
}

func TestUnnumberedActionDroppedAfterReject(t *testing.T) {
	in := twoCauses()
	in.Actions = []providers.Action{{Description: "restart"}}
	out := applyVerdicts(reviewLoop(), Request{}, in, []verdict{{Index: 0, Verdict: "reject"}}, false, reviewContext{})
	if len(out.Actions) != 0 {
		t.Fatalf("an unnumbered action must go when a cause is rejected: %+v", out.Actions)
	}
	out = applyVerdicts(reviewLoop(), Request{}, in, []verdict{{Index: 0, Verdict: "keep"}}, false, reviewContext{})
	if len(out.Actions) != 1 {
		t.Fatalf("an unnumbered action stays when nothing is rejected: %+v", out.Actions)
	}
}

func TestCausesSortedAfterReview(t *testing.T) {
	out := applyVerdicts(reviewLoop(), Request{}, twoCauses(),
		[]verdict{{Index: 0, Verdict: "downgrade", Confidence: 0.2}, {Index: 1, Verdict: "keep"}}, false, reviewContext{})
	if out.RootCauses[0].Summary != "second" || out.RootCauses[1].Summary != "first" {
		t.Fatalf("order = %+v", out.RootCauses)
	}
	for _, a := range out.Actions {
		if want := "fix " + out.RootCauses[*a.Cause].Summary; a.Description != want {
			t.Errorf("action %q follows %q", a.Description, out.RootCauses[*a.Cause].Summary)
		}
	}
	if out.Confidence != 0.7 {
		t.Errorf("overall = %v, want 0.7", out.Confidence)
	}
}

// A revert with no change_ref borrows its cause's: the review's sort must not hand it
// another cause's commit.
func TestRevertKeepsItsCauseAfterSort(t *testing.T) {
	shaA, shaB := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for name, cause := range map[string]string{"numbered": `,"cause":0`, "unnumbered": ""} {
		t.Run(name, func(t *testing.T) {
			inv, err := parseFindings(`{"root_causes":[
				{"summary":"first","confidence":0.8,"change_ref":"` + shaA + `"},
				{"summary":"second","confidence":0.7,"change_ref":"` + shaB + `"}],
				"actions":[{"description":"revert it","op":"revert_pr"` + cause + `}]}`)
			if err != nil {
				t.Fatalf("parseFindings: %v", err)
			}
			out := applyVerdicts(reviewLoop(), Request{}, inv,
				[]verdict{{Index: 0, Verdict: "downgrade", Confidence: 0.2}, {Index: 1, Verdict: "keep"}}, false, reviewContext{})
			obs := &observedChanges{}
			for _, sha := range []string{shaA, shaB} {
				obs.changes = append(obs.changes, observedChange{IsGitOps: true, Single: true, ToRev: sha,
					RepoURL: "https://github.com/o/r", Files: []observedFile{{Path: "apps/web.yaml"}}})
			}
			resolveRevertTargets(&out, obs, nil, nil)
			got := out.Actions[0].Revert
			if got == nil || got.CommitSHA != shaA || got.IncidentSummary != "first" {
				t.Fatalf("revert target = %+v, want the first cause's commit", got)
			}
		})
	}
}

// The automatic ladder reads the registry, never a claim or the wording.
func TestAutoModeSafetyComesFromTheRegistry(t *testing.T) {
	p := action.New(config.ActionPolicy{Mode: config.ActionAuto, Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}}})
	target := providers.Workload{Kind: "Kustomization", Name: "web", Namespace: "apps"}
	kept, _ := p.Review([]providers.Action{
		{Description: "suspend web", Op: "suspend", Target: target},
		{Description: "delete web", Op: "delete", Reversible: true, Target: target},
	})
	if len(kept) != 1 || kept[0].Op != "suspend" || !kept[0].Reversible {
		t.Fatalf("kept = %+v", kept)
	}
}

// reversible_only must keep surfacing a harmless suggestion now that the model no longer
// says anything about it, and must withhold one that can lose data.
func TestReversibleOnlySuggestions(t *testing.T) {
	p := action.New(config.ActionPolicy{Mode: config.ActionSuggest, Allow: config.ActionAllow{ReversibleOnly: true}})
	kept, _ := p.Review([]providers.Action{
		{Description: "increase the memory limit"},
		{Description: "delete the PVC", Reversible: true},
	})
	if len(kept) != 1 || kept[0].Description != "increase the memory limit" {
		t.Fatalf("kept = %+v", kept)
	}
}
