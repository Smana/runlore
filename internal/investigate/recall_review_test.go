// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
)

// reviewScript answers the review with fixed verdicts and keeps what it was shown.
type reviewScript struct {
	args string
	seen string
}

func (m *reviewScript) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	m.seen = req.System + "\n" + req.Messages[0].Content
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "1", Name: submitVerdictsName, Args: m.args}}}, nil
}

// reviewedRecall answers one alert from an entry that lists several causes.
func reviewedRecall(t *testing.T, verdict string, tools []Tool, log io.Writer) (providers.Investigation, *reviewScript) {
	t.Helper()
	m := &reviewScript{args: `{"verdicts":[` + verdict + `]}`}
	var got providers.Investigation
	li := &LoopInvestigator{
		Tools: tools, Verify: true, Model: m,
		OnComplete: func(inv providers.Investigation) { got = inv },
		Log:        slog.New(slog.NewTextHandler(log, nil)),
		Recall: &Recall{MinScore: 2.0, Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: catalog.Entry{
			Title: "web has no replica", Description: "scaled to 0, paused, or suspended", Path: "known.md", Resource: "apps/web"}, Score: 5.0}}}},
	}
	req := Request{Title: "web down", Workload: providers.Workload{Namespace: "apps", Name: "web"}}
	if err := li.Investigate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(got.RootCauses) != 1 {
		t.Fatalf("want the recalled cause, got %+v", got.RootCauses)
	}
	return got, m
}

func paused() []Tool {
	return []Tool{&fakeConfirmTool{name: "pod_status", out: "no pods; App apps/web is paused"}}
}

// The line saying which entry matched traces to no tool result, so a reviewer asked to
// trace it could only call it unproven, on every recall. Seen live on 0.24.0.
func TestRecallMatchIsNotReviewedAsEvidence(t *testing.T) {
	got, m := reviewedRecall(t, `{"index":0,"verdict":"keep","confidence":0.9,"ungrounded_evidence":[]}`, paused(), io.Discard)
	if strings.Contains(m.seen, "matched knowledge-base entry") {
		t.Errorf("the reviewer is asked to trace the match itself:\n%s", m.seen)
	}
	rc := got.RootCauses[0]
	if last := rc.Evidence[len(rc.Evidence)-1]; !strings.Contains(last, `matched knowledge-base entry "known.md"`) {
		t.Errorf("the finding no longer says which entry it came from: %q", rc.Evidence)
	}
	if g := rc.Grounding; g == nil || g.Traced != 1 || g.Total != 1 {
		t.Errorf("grounding must count the reviewed evidence only, got %+v", g)
	}
}

func TestRecallSaysWhichListedCauseApplies(t *testing.T) {
	const v = `{"index":0,"verdict":"keep","confidence":0.9,"applies":" App apps/web is paused. "}`
	got, m := reviewedRecall(t, v, paused(), io.Discard)
	if !strings.Contains(m.seen, "applies") {
		t.Error("the reviewer is not asked which listed cause applies")
	}
	if rc := got.RootCauses[0]; rc.Applies != "App apps/web is paused." || rc.Shown() != rc.Applies {
		t.Errorf("applies = %q, shown = %q", rc.Applies, rc.Shown())
	}
	if s := got.RootCauses[0].Summary; !strings.HasPrefix(s, "web has no replica") {
		t.Errorf("the summary identifies the entry and must not change: %q", s)
	}

	// Nothing was read: the reviewer has nothing to pick a cause from.
	got, _ = reviewedRecall(t, v, nil, io.Discard)
	if rc := got.RootCauses[0]; rc.Applies != "" || rc.Shown() != rc.Summary {
		t.Errorf("a cause was picked without any current state: %q", rc.Applies)
	}
}

// Only a recalled entry lists alternatives; a fresh finding already names its cause.
func TestAppliesIgnoredOnAFreshFinding(t *testing.T) {
	inv := providers.Investigation{Confidence: 0.9, RootCauses: []providers.Hypothesis{{Summary: "bad tag", Confidence: 0.9}}}
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	got := applyVerdicts(li, Request{}, inv, []verdict{{Verdict: "keep", Applies: "something else"}}, true, reviewContext{})
	if got.RootCauses[0].Shown() != "bad tag" {
		t.Errorf("shown = %q", got.RootCauses[0].Shown())
	}
	if strings.Contains(renderForReview(Request{}, inv, nil, nil), "applies") {
		t.Error("a fresh finding's reviewer is asked which listed cause applies")
	}
}

func TestReviewReasonKeptOnADowngrade(t *testing.T) {
	const secret = "password=hunter2hunter2" // pragma: allowlist secret
	for name, tc := range map[string]struct {
		v          verdict
		conf, from float64
		reason     string
	}{
		"downgrade":            {verdict{Verdict: "downgrade", Confidence: 0.5, Reason: " cause not isolated "}, 0.5, 0.9, "cause not isolated"},
		"downgrade, no number": {verdict{Verdict: "downgrade", Reason: "weak"}, 0.45, 0.9, "weak"},
		// The reason of a keep says why the cause is right: shown as why it was lowered, it confuses.
		"keep with less": {verdict{Verdict: "keep", Confidence: 0.85, Reason: "all seen"}, 0.85, 0, ""},
		"keep":           {verdict{Verdict: "keep", Confidence: 0.95, Reason: "all seen"}, 0.9, 0, ""},
		"secret":         {verdict{Verdict: "downgrade", Confidence: 0.5, Reason: "saw " + secret}, 0.5, 0.9, "saw " + secret},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(&log, nil))}
			inv := providers.Investigation{Confidence: 0.9, RootCauses: []providers.Hypothesis{{Summary: "x", Confidence: 0.9}}}
			rc := applyVerdicts(li, Request{Title: "t"}, inv, []verdict{tc.v}, true, reviewContext{}).RootCauses[0]
			if rc.Confidence != tc.conf || rc.LoweredFrom != tc.from || rc.ReviewReason != tc.reason {
				t.Errorf("confidence %v, from %v, reason %q", rc.Confidence, rc.LoweredFrom, rc.ReviewReason)
			}
			if logged := strings.Contains(log.String(), "verify: lowered confidence"); logged != (tc.conf < 0.9) {
				t.Errorf("logged = %v: %s", logged, log.String())
			}
			if strings.Contains(log.String(), "hunter2") {
				t.Errorf("a secret reached the log: %s", log.String())
			}
		})
	}
}
