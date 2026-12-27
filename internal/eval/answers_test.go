// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/providers"
)

// record counts answers on the counter internal/telemetry names, as the callers do.
func record(t *testing.T, c *AnswerCounter, call, result string, times int) {
	t.Helper()
	ctr, err := c.provider.Meter("test").Int64Counter("runlore_model_answers_total")
	if err != nil {
		t.Fatal(err)
	}
	ctr.Add(context.Background(), int64(times),
		metric.WithAttributes(attribute.String("call", call), attribute.String("result", result)))
}

// proofRunsOf makes a complete campaign: 17 incidents, per runs each, of which the
// first noFindings ended without any.
func proofRunsOf(per, noFindings int) []ConfidenceRun {
	var runs []ConfidenceRun
	for i := range 17 * per {
		r := ConfidenceRun{Case: string(rune('a' + i/per)), Scored: true, Right: true, Model: 0.6, Rules: 0.9}
		if i < noFindings {
			r.NoFindings = "refused"
		}
		runs = append(runs, r)
	}
	return runs
}

func wantLines(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(out, line) {
			t.Errorf("report lacks %q:\n%s", line, out)
		}
	}
}

func TestConfidenceReportCountsAnswers(t *testing.T) {
	c := NewAnswerCounter()
	record(t, c, "findings", "tool", 80)
	record(t, c, "findings", "json", 3)
	record(t, c, "findings", "second_ask", 1)
	record(t, c, "findings", "none", 1)
	record(t, c, "review", "tool", 70)
	record(t, c, "review", "second_ask", 10)
	record(t, c, "review", "none", 5)

	rep := NewConfidenceReport(proofRunsOf(5, 1), 0.75)
	rep.Answers, _ = c.read()
	wantLines(t, rep.String(),
		"| call | tool | json | second_ask | none | answered |",
		"| findings | 80 | 3 | 1 | 1 | 98.8% |",
		"| review | 70 | 0 | 10 | 5 | 94.1% |",
		"| Findings submitted | 84 of 85 runs (98.8%) | at least 98% | PASS |",
		"| Reviews answered | 80 of 85 (94.1%) | at least 95% | FAIL |",
		"| Second requests | 11 of 170 (6.5%) | at most 20% | PASS |",
		"Answers fail: forcing comes back only for models where it is known to work, and the owner decides again.",
	)
}

func TestConfidenceReportThresholds(t *testing.T) {
	tests := []struct {
		name                      string
		noFindings                int // of 100 runs
		reviewTool, reviewNone    int
		tool, secondAsk           int // of the findings call
		findings, reviews, second string
	}{
		{"at the limits", 2, 95, 5, 60, 40, "PASS", "PASS", "PASS"},
		{"past the limits", 3, 94, 6, 59, 41, "FAIL", "FAIL", "FAIL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewAnswerCounter()
			record(t, c, "review", "tool", tt.reviewTool)
			record(t, c, "review", "none", tt.reviewNone)
			record(t, c, "findings", "tool", tt.tool)
			record(t, c, "findings", "second_ask", tt.secondAsk)
			rep := NewConfidenceReport(proofRunsOf(6, tt.noFindings)[:100], 0.75)
			rep.Answers, _ = c.read()
			got := rep.thresholds()
			for i, want := range []string{tt.findings, tt.reviews, tt.second} {
				if got[i].Verdict != want {
					t.Errorf("%s: %s = %s (%d of %d), want %s", tt.name, got[i].Name, got[i].Verdict, got[i].Got, got[i].Of, want)
				}
			}
		})
	}
}

// A review whose request failed counts no answer at all: the runs still show it.
func TestConfidenceReportUnreviewedRunsAreUnanswered(t *testing.T) {
	c := NewAnswerCounter()
	record(t, c, "review", "tool", 9)
	runs := proofRunsOf(1, 0)[:9]
	runs = append(runs, ConfidenceRun{Case: "z", Note: noteNotReviewed})
	rep := NewConfidenceReport(runs, 0.75)
	rep.Answers, _ = c.read()
	wantLines(t, rep.String(), "| Reviews answered | 9 of 10 (90.0%) | at least 95% | FAIL |")
}

func TestConfidenceReportNoData(t *testing.T) {
	rep := NewConfidenceReport(nil, 0.75)
	wantLines(t, rep.String(),
		"| Findings submitted | — | at least 98% | not measured |",
		"| Reviews answered | — | at least 95% | not measured |",
		"| Second requests | — | at most 20% | not measured |",
		"No decision",
	)
	if rep.answersVerdict() == verdictPass {
		t.Error("no data must not pass")
	}
}

func TestConfidenceReportDecision(t *testing.T) {
	answered := []AnswerCount{{Call: "findings", Tool: 85}, {Call: "review", Tool: 85}}
	rulesPass := proofRunsOf(5, 0)
	for i := 0; i < len(rulesPass); i += 5 {
		rulesPass[i].Model = 0.5 // the model's score spreads, the rules' does not
	}
	rulesFail := proofRunsOf(5, 0)
	rulesFail[0].Right, rulesFail[0].Rules = false, 0.9
	tests := []struct {
		name    string
		runs    []ConfidenceRun
		answers []AnswerCount
		missing int
		want    string
	}{
		{"both pass", rulesPass, answered, 0, "Answers pass and rules pass: `investigation.confidence: rules` can become the default."},
		{"rules fail", rulesFail, answered, 0, "Answers pass, rules fail: `investigation.confidence` stays `model`."},
		{"runs missing", proofRunsOf(5, 0), answered, 1, "No decision yet: this is not the full proof."},
		{"too few runs", proofRunsOf(4, 0), answered, 0, "No decision yet: this is not the full proof."},
		{"reviews not measured", proofRunsOf(5, 0), answered[:1], 0, "No decision: the answers were not all measured."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := NewConfidenceReport(tt.runs, 0.75)
			rep.Answers, rep.Missing = tt.answers, tt.missing
			if out := strings.TrimSpace(rep.String()); !strings.HasSuffix(out, tt.want) {
				t.Errorf("report does not end with %q:\n%s", tt.want, out)
			}
		})
	}
}

// answeringModel is proofModel, without reading ToolChoice, and it counts its answers.
type answeringModel struct {
	t       *testing.T
	counter *AnswerCounter
	calls   *int
	refuse  string // the incident title it declines
	onCall  func(n int)
}

func (m answeringModel) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	*m.calls++
	if m.onCall != nil {
		m.onCall(*m.calls)
	}
	if err := ctx.Err(); err != nil {
		return providers.CompletionResponse{}, err
	}
	call := func(name, args string) (providers.CompletionResponse, error) {
		return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: name, Name: name, Args: args}}}, nil
	}
	if len(req.Tools) == 1 && req.Tools[0].Name == "submit_verdicts" {
		return call("submit_verdicts", `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.6,"failure_seen":true,"link_seen":true}]}`)
	}
	if m.refuse != "" && strings.Contains(req.Messages[0].Content, m.refuse) {
		return providers.CompletionResponse{StopReason: "refusal"}, nil
	}
	// A call no replay makes, so that the count is the model's own.
	record(m.t, m.counter, "rerank", "json", 1)
	return call("submit_findings", `{"confidence":0.6,"root_causes":[{"summary":"guess","confidence":0.6,"evidence":["x"]}]}`)
}

func twoCases() []Case {
	return []Case{
		{Name: "one", AlertTitle: "FirstAlert", Prompt: "p"},
		{Name: "two", AlertTitle: "SecondAlert", Prompt: "p"},
	}
}

func TestConfidenceCampaignReportsTheRealPath(t *testing.T) {
	c := NewAnswerCounter()
	model := answeringModel{t: t, counter: c, calls: new(int), refuse: "SecondAlert"}
	r := &Runner{Model: model, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Answers: c}

	rep := r.ConfidenceCampaign(context.Background(), twoCases(), 2, 0.75)

	wantLines(t, rep.String(),
		"| rerank | 0 | 2 | 0 | 0 | 100.0% |",
		// A refusal delivers a result, and is still not findings.
		"| Findings submitted | 2 of 4 runs (50.0%) | at least 98% | FAIL |",
		"no findings submitted (refused)",
	)
	// The loop got the Metrics: it counted its own requests there.
	if _, ends := c.read(); ends["resolved"] != 2 || ends["refused"] != 2 {
		t.Errorf("investigations completed = %v", ends)
	}
}

func TestConfidenceCampaignInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewAnswerCounter()
	// Run one takes two calls (findings, review); the signal lands in run two.
	model := answeringModel{t: t, counter: c, calls: new(int), onCall: func(n int) {
		if n == 3 {
			cancel()
		}
	}}
	r := &Runner{Model: model, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Answers: c}

	rep := r.ConfidenceCampaign(ctx, twoCases(), 3, 0.75)

	if len(rep.runs) != 1 || rep.Missing != 5 || *model.calls != 3 {
		t.Fatalf("runs=%d missing=%d calls=%d, want 1, 5 and 3", len(rep.runs), rep.Missing, *model.calls)
	}
	// The run the signal cut short is missing, not failed: none of its counts stay.
	wantLines(t, rep.String(),
		"**Stopped early: 5 of 6 runs are missing.**",
		"| Findings submitted | 1 of 1 runs (100.0%) | at least 98% | PASS |",
		"| rerank | 0 | 1 | 0 | 0 | 100.0% |",
	)
	if b, err := rep.JSON(); err != nil || !strings.Contains(string(b), `"missing_runs": 5`) {
		t.Errorf("JSON: %v\n%s", err, b)
	}
}

type failingModel struct{}

func (failingModel) Complete(context.Context, providers.CompletionRequest) (providers.CompletionResponse, error) {
	return providers.CompletionResponse{}, errors.New("connection refused")
}

// A run that delivered nothing did not submit findings, with a counter or without one.
func TestConfidenceCampaignCountsFailedRuns(t *testing.T) {
	for _, counter := range []*AnswerCounter{nil, NewAnswerCounter()} {
		r := &Runner{Model: failingModel{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Answers: counter}
		rep := r.ConfidenceCampaign(context.Background(), twoCases(), 1, 0.75)
		wantLines(t, rep.String(), "| Findings submitted | 0 of 2 runs (0.0%) | at least 98% | FAIL |")
	}
}

func TestAnswerCounterLeavesTheGlobalMeter(t *testing.T) {
	before := otel.GetMeterProvider()
	c := NewAnswerCounter()
	if after := otel.GetMeterProvider(); after != before || after == otelProvider(c) {
		t.Fatalf("the global meter provider is %T, want the one from before", after)
	}
}

func otelProvider(c *AnswerCounter) metric.MeterProvider { return c.provider }
