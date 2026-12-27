// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"context"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestConfidenceReport(t *testing.T) {
	run := func(name string, right bool, model, rules float64) ConfidenceRun {
		return ConfidenceRun{Case: name, Right: right, Scored: true, Model: model, Rules: rules,
			ModelDraft: model >= 0.75, RulesDraft: rules >= 0.75}
	}
	var runs []ConfidenceRun
	// a: always right. b: right three times, wrong twice. c: always wrong.
	for i, m := range []float64{0.55, 0.70, 0.60, 0.80, 0.65} {
		runs = append(runs, run("a", true, m, 0.90))
		runs = append(runs, run("b", i < 3, m, []float64{0.90, 0.80, 0.90, 0.50, 0.60}[i]))
		runs = append(runs, run("c", false, m, 0.50))
	}
	rep := NewConfidenceReport(runs, 0.75)
	for name, got := range map[string][2]float64{
		"lowest right":  {rep.Model.LowestRight, rep.Rules.LowestRight},
		"highest wrong": {rep.Model.HighestWrong, rep.Rules.HighestWrong},
		"median spread": {rep.Model.MedianSpread, rep.Rules.MedianSpread},
	} {
		want := map[string][2]float64{"lowest right": {0.55, 0.80}, "highest wrong": {0.80, 0.60}, "median spread": {0.25, 0}}[name]
		if !close2(got[0], want[0]) || !close2(got[1], want[1]) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	// Model: a 1 of 5 drafts, b 0 right + 1 wrong, c 1 wrong. Rules: a 5, b 3, c 0.
	if rep.Model.Drafts != 3 || rep.Rules.Drafts != 8 {
		t.Errorf("drafts = %d / %d, want 3 / 8", rep.Model.Drafts, rep.Rules.Drafts)
	}
	if rep.Model.RightAtBar != 1 || rep.Rules.RightAtBar != 8 || rep.Model.WrongAtBar != 2 || rep.Rules.WrongAtBar != 0 {
		t.Errorf("at the bar: right %d/%d wrong %d/%d", rep.Model.RightAtBar, rep.Rules.RightAtBar,
			rep.Model.WrongAtBar, rep.Rules.WrongAtBar)
	}
	if !rep.NoWrongAtBar() || !rep.AsManyRight() || !rep.SmallerSpread() {
		t.Error("all three conditions hold")
	}
	out := rep.String()
	for _, want := range []string{"| a |", "| b |", "| c |", "PASS", "3 incidents", "needs 17"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

// An unreviewed or broken run has no score, and must be said rather than counted.
func TestConfidenceReportLeavesOutUnscoredRuns(t *testing.T) {
	rep := NewConfidenceReport([]ConfidenceRun{
		{Case: "a", Scored: true, Right: true, Model: 0.6, Rules: 0.9},
		{Case: "a", Note: "not reviewed", Model: 0.99},
		{Case: "b", Note: "investigation error: boom"},
	}, 0.75)
	if rep.Unscored != 2 || !math.IsNaN(rep.Model.HighestWrong) {
		t.Fatalf("unscored=%d highest wrong=%v", rep.Unscored, rep.Model.HighestWrong)
	}
	out := rep.String()
	if !strings.Contains(out, "not reviewed") || !strings.Contains(out, "investigation error: boom") {
		t.Errorf("report does not name them:\n%s", out)
	}
	// With nothing scored, no condition may pass.
	empty := NewConfidenceReport(nil, 0.75)
	if empty.NoWrongAtBar() || empty.AsManyRight() || empty.SmallerSpread() {
		t.Error("an empty report must not pass")
	}
}

func close2(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

// proofModel answers any recorded case: it reads every tool, blames nothing real, and the
// review says it saw everything.
type proofModel struct{}

func (proofModel) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	call := func(name, args string) (providers.CompletionResponse, error) {
		return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: name, Name: name, Args: args}}}, nil
	}
	if req.Tools[0].Name == "submit_verdicts" {
		return call("submit_verdicts", `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.6,"failure_seen":true,"link_seen":true}]}`)
	}
	for _, m := range req.Messages {
		if m.Role == "tool" {
			return call("submit_findings", `{"confidence":0.6,"root_causes":[{"summary":"guess","confidence":0.6,"evidence":["x"]}]}`)
		}
	}
	var all providers.CompletionResponse
	for _, t := range req.Tools {
		if t.Name != "submit_findings" {
			all.ToolCalls = append(all.ToolCalls, providers.ToolCall{ID: t.Name, Name: t.Name, Args: `{}`})
		}
	}
	return all, nil
}

// Every recorded incident of the repository is reviewed and scored both ways, the ones
// without a catalog included.
func TestConfidenceRunsCoverTheRecordedCases(t *testing.T) {
	cases, err := Load("../../examples/eval")
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Model: proofModel{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	runs := r.ConfidenceRuns(context.Background(), cases, 2, 0.75)
	if len(cases) != 17 || len(runs) != 34 {
		t.Fatalf("%d cases, %d runs, want 17 and 34", len(cases), len(runs))
	}
	for _, run := range runs {
		if !run.Scored {
			t.Errorf("%s: not scored (%s)", run.Case, run.Note)
		}
		if !run.Recalled && (run.Model != 0.6 || run.Rules != 0.9) {
			t.Errorf("%s: model=%v rules=%v (%s)", run.Case, run.Model, run.Rules, run.Facts)
		}
	}
}
