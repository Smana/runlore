// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

func TestScore(t *testing.T) {
	seen := Facts{FailureSeen: true, LinkSeen: true, Cited: 5, Traced: 5}
	with := func(edit func(*Facts)) Facts { f := seen; edit(&f); return f }
	for _, tc := range []struct {
		name  string
		facts Facts
		want  float64
	}{
		{"failure and link", seen, 0.90},
		{"link only", with(func(f *Facts) { f.FailureSeen = false }), 0.60},
		{"failure only", with(func(f *Facts) { f.LinkSeen = false }), 0.50},
		{"neither", Facts{}, 0.30},
		{"no evidence cited", Facts{FailureSeen: true, LinkSeen: true}, 0.90},
		{"blamed change never read", with(func(f *Facts) { f.BlamesChange = true }), 0.50},
		{"blamed change read", with(func(f *Facts) { f.BlamesChange, f.ChangeRead = true, true }), 0.90},
		{"unread change never raises", Facts{BlamesChange: true}, 0.30},
		{"one citation missing", with(func(f *Facts) { f.Traced = 4 }), 0.80},
		{"under half missing", with(func(f *Facts) { f.Traced = 3 }), 0.80},
		{"half missing", with(func(f *Facts) { f.Cited, f.Traced = 4, 2 }), 0.50},
		{"all missing", with(func(f *Facts) { f.Traced = 0 }), 0.50},
		{"depends on a gap", with(func(f *Facts) { f.DependsOnGap = true }), 0.70},
		{"one missing and a gap", with(func(f *Facts) { f.Traced, f.DependsOnGap = 4, true }), 0.60},
		{"link only and one missing", with(func(f *Facts) { f.FailureSeen, f.Traced = false, 4 }), 0.50},
		{"half missing and a gap", with(func(f *Facts) { f.Traced, f.DependsOnGap = 0, true }), 0.30},
		{"floor", Facts{Cited: 2, DependsOnGap: true}, 0.10},
	} {
		if got := tc.facts.Score(); got != tc.want {
			t.Errorf("%s: Score() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// reviewed scripts the loop's turns and, apart from them, the review's answers: each
// entry of reviews is the submit_verdicts arguments, or "" for a failed call.
type reviewed struct {
	turns   []providers.CompletionResponse
	reviews []string
	usage   providers.Usage // billed by every review call

	calls int
	asked []string // the user message of every review call
}

func (m *reviewed) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	if req.System != verifyPrompt {
		r := m.turns[0]
		m.turns = m.turns[1:]
		return r, nil
	}
	i := m.calls
	m.calls++
	m.asked = append(m.asked, req.Messages[0].Content)
	if i >= len(m.reviews) || m.reviews[i] == "" {
		return providers.CompletionResponse{Usage: m.usage}, errors.New("reviewer down")
	}
	return providers.CompletionResponse{Usage: m.usage, ToolCalls: []providers.ToolCall{
		{Name: submitVerdictsName, Args: m.reviews[i]}}}, nil
}

const theDiff = "flux Kustomization/apps (sync): aaa111..bbb222\n  diffstat:\n    values.yaml (+1/-1)\n" +
	"  --- apps/values.yaml\n-tag: 1\n+tag: 2\n"

func static(name, out string) funcTool {
	return funcTool{name: name, call: func(context.Context, string) (string, error) { return out, nil }}
}

func submits(findings string) providers.CompletionResponse {
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{call(submitFindingsName, findings)}}
}

// oneCause is a finding the model gives 0.55, blaming a change.
const oneCause = `{"confidence":0.55,"verdict":"action_required","root_causes":[{"summary":"bad tag",
	"confidence":0.55,"change_ref":"bbb222","suggested_action":"roll the tag back","evidence":["tag 2","pull failed"]}],
	"actions":[{"description":"reconcile","op":"reconcile","cause":0,
	"target":{"kind":"Kustomization","namespace":"apps","name":"apps"}}]}`

const allSeen = `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.55,"failure_seen":true,"link_seen":true}]}`

// reviewedRun runs one investigation that reads the change and then submits findings.
func reviewedRun(t *testing.T, li *LoopInvestigator, m *reviewed, findings string) providers.Investigation {
	t.Helper()
	m.turns = []providers.CompletionResponse{
		{ToolCalls: []providers.ToolCall{call("what_changed", `{"namespace":"apps"}`)}},
		submits(findings),
	}
	if li.Tools == nil {
		li.Tools = []Tool{static("what_changed", theDiff)}
	}
	return runReviewed(t, li, m)
}

func runReviewed(t *testing.T, li *LoopInvestigator, m *reviewed) providers.Investigation {
	t.Helper()
	var got *providers.Investigation
	li.Model, li.Verify = m, true
	if li.Log == nil {
		li.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	li.OnComplete = func(inv providers.Investigation) { got = &inv }
	if err := li.Investigate(context.Background(), Request{Title: "x"}); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if got == nil {
		t.Fatal("nothing delivered")
	}
	return *got
}

func TestReviewRetriedOnce(t *testing.T) {
	m := &reviewed{reviews: []string{"", allSeen}, usage: providers.Usage{InputTokens: 1000}}
	got := reviewedRun(t, &LoopInvestigator{}, m, oneCause)
	if m.calls != 2 || !got.Reviewed || got.NotReviewed() || !got.Verified {
		t.Fatalf("calls=%d reviewed=%v notReviewed=%v", m.calls, got.Reviewed, got.NotReviewed())
	}
	if got.Usage.InputTokens != 2000 {
		t.Errorf("both calls are billed: input tokens = %d, want 2000", got.Usage.InputTokens)
	}

	// An answer with no usable verdict is retried too, and only once.
	m = &reviewed{reviews: []string{`{"verdicts":[]}`, `{"verdicts":[{"index":7,"verdict":"keep"}]}`, allSeen}}
	got = reviewedRun(t, &LoopInvestigator{}, m, oneCause)
	if m.calls != 2 || got.Reviewed || !got.NotReviewed() {
		t.Fatalf("calls=%d reviewed=%v notReviewed=%v", m.calls, got.Reviewed, got.NotReviewed())
	}
}

func TestReviewRetryRespectsBudget(t *testing.T) {
	m := &reviewed{reviews: []string{"", allSeen}, usage: providers.Usage{InputTokens: 200_000}}
	got := reviewedRun(t, &LoopInvestigator{MaxTokensPerInvestigation: 200_000}, m, oneCause)
	if m.calls != 1 || !got.NotReviewed() {
		t.Fatalf("calls=%d notReviewed=%v, want one call and no review", m.calls, got.NotReviewed())
	}
}

func TestNotReviewedKeepsTheFindingAndActsOnNothing(t *testing.T) {
	li := &LoopInvestigator{Actions: action.New(config.ActionPolicy{Mode: config.ActionAuto,
		Allow: config.ActionAllow{Namespaces: []string{"apps"}}})}
	got := reviewedRun(t, li, &reviewed{}, oneCause)
	if !got.NotReviewed() || got.Verified || got.ActionConfidence != 0 {
		t.Fatalf("notReviewed=%v verified=%v actionConfidence=%v", got.NotReviewed(), got.Verified, got.ActionConfidence)
	}
	if len(got.RootCauses) != 1 || got.RootCauses[0].Summary != "bad tag" || len(got.Actions) != 1 {
		t.Fatalf("the findings were lost: %+v", got)
	}
	// Even a minimum of zero does not let it run.
	exec := &countingExec{}
	runAuto(exec, 0, got)
	if exec.n != 0 {
		t.Errorf("an unreviewed finding executed %d actions", exec.n)
	}
	comment := reinvestComment(got)
	if !strings.Contains(comment, "not reviewed") || strings.Contains(comment, "%") {
		t.Errorf("re-investigation comment:\n%s", comment)
	}
}

type countingExec struct{ n int }

func (e *countingExec) Execute(context.Context, providers.Action) error { e.n++; return nil }

func runAuto(exec action.Executor, minimum float64, inv providers.Investigation) {
	a := action.NewAuto(exec, config.AutoPolicy{MinConfidence: minimum}, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.Resume()
	// The loop's own guards are not under test here: hand the gate an action it may run.
	inv.Actions = []providers.Action{{Op: "suspend", Reversible: true,
		Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}}
	a.Run(context.Background(), inv)
}

func twoFindings() string {
	return `{"confidence":0.9,"root_causes":[{"summary":"first","confidence":0.9},{"summary":"second","confidence":0.5}],
		"actions":[{"description":"for first","cause":0},{"description":"for second","cause":1}]}`
}

func TestUnmentionedCauseDoesNotLead(t *testing.T) {
	for _, rules := range []bool{false, true} {
		m := &reviewed{reviews: []string{`{"verdicts":[{"index":1,"verdict":"keep","failure_seen":true}]}`}}
		got := reviewedRun(t, &LoopInvestigator{RulesConfidence: rules}, m, twoFindings())
		if got.RootCauses[0].Summary != "second" || got.RootCauses[0].Unreviewed || !got.RootCauses[1].Unreviewed {
			t.Fatalf("rules=%v: causes = %+v", rules, got.RootCauses)
		}
		if got.NotReviewed() || got.Confidence != 0.5 || got.ActionConfidence != 0.5 {
			t.Errorf("rules=%v: confidence=%v action=%v, want the reviewed cause's 0.5", rules,
				got.Confidence, got.ActionConfidence)
		}
	}

	// Every reviewed cause rejected: what is left was never reviewed.
	m := &reviewed{reviews: []string{`{"verdicts":[{"index":0,"verdict":"reject"}]}`}}
	got := reviewedRun(t, &LoopInvestigator{}, m, twoFindings())
	if !got.NotReviewed() || got.Verified || got.ActionConfidence != 0 {
		t.Errorf("notReviewed=%v verified=%v action=%v", got.NotReviewed(), got.Verified, got.ActionConfidence)
	}
}

func TestModelModeUnchanged(t *testing.T) {
	var logs strings.Builder
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	got := reviewedRun(t, li, &reviewed{reviews: []string{allSeen}}, oneCause)
	if got.Confidence != 0.55 || got.RootCauses[0].Confidence != 0.55 || got.ConfidenceFacts != "" {
		t.Fatalf("delivered %v / %v (%q), want today's 0.55", got.Confidence, got.RootCauses[0].Confidence, got.ConfidenceFacts)
	}
	if got.RootCauses[0].RuleConfidence != 0.90 || got.ActionConfidence != 0.55 || got.ModelConfidence != 0.55 {
		t.Errorf("rules=%v action=%v model=%v", got.RootCauses[0].RuleConfidence, got.ActionConfidence, got.ModelConfidence)
	}
	want := `msg=confidence title=x model=0.55 rules=0.9 facts="failure seen, link seen, 2 of 2 citations found"`
	if !strings.Contains(logs.String(), want) || strings.Count(logs.String(), "msg=confidence") != 1 {
		t.Errorf("want one line %q in:\n%s", want, logs.String())
	}
}

func TestRulesModeDrafts(t *testing.T) {
	got := reviewedRun(t, &LoopInvestigator{RulesConfidence: true}, &reviewed{reviews: []string{allSeen}}, oneCause)
	if got.Confidence != 0.90 || got.RootCauses[0].Confidence != 0.90 || !got.Verified {
		t.Fatalf("confidence=%v cause=%v verified=%v, want 0.90 verified", got.Confidence,
			got.RootCauses[0].Confidence, got.Verified)
	}
	if got.ActionConfidence != 0.55 {
		t.Errorf("action confidence = %v, want the model's lower 0.55", got.ActionConfidence)
	}
	if got.ConfidenceFacts != "failure seen, link seen, 2 of 2 citations found" {
		t.Errorf("facts = %q", got.ConfidenceFacts)
	}
}

func TestAutoUsesTheLower(t *testing.T) {
	for _, tc := range []struct {
		model, verdict string
		rules          bool
		runs           int
	}{
		{"0.55", allSeen, false, 0},
		{"0.55", allSeen, true, 0},
		{"0.95", `{"verdicts":[{"index":0,"verdict":"keep","failure_seen":true}]}`, false, 0},
		{"0.95", `{"verdicts":[{"index":0,"verdict":"keep","failure_seen":true}]}`, true, 0},
		{"0.95", allSeenNoConfidence, false, 1},
		{"0.95", allSeenNoConfidence, true, 1},
	} {
		findings := strings.ReplaceAll(oneCause, "0.55", tc.model)
		got := reviewedRun(t, &LoopInvestigator{RulesConfidence: tc.rules, Actions: action.New(config.ActionPolicy{
			Mode: config.ActionAuto, Allow: config.ActionAllow{Namespaces: []string{"apps"}}})},
			&reviewed{reviews: []string{tc.verdict}}, findings)
		exec := &countingExec{}
		runAuto(exec, 0.8, got)
		if exec.n != tc.runs {
			t.Errorf("model %s rules=%v action=%v: ran %d, want %d", tc.model, tc.rules, got.ActionConfidence, exec.n, tc.runs)
		}
	}
}

const allSeenNoConfidence = `{"verdicts":[{"index":0,"verdict":"keep","failure_seen":true,"link_seen":true}]}`

const cloudEvent = "2026-08-03T17:31:26Z aws AWS::SecretsManager::Secret/cnpg/roles/image-gallery-app\n  DeleteSecret by smana\n" +
	"2026-08-03T17:40:00Z aws AWS::EC2::Instance/i-0abc\n  RunInstances by karpenter in eu-west-3\n"

func TestChangeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		tool, out, ref string
		want           float64
	}{
		"diff shown":            {"what_changed", theDiff, "bbb222", 0.90},
		"named by its range":    {"what_changed", theDiff, "Kustomization/apps aaa111..bbb222", 0.90},
		"named by its file":     {"what_changed", theDiff, "apps/values.yaml tag bump", 0.90},
		"a recorded diff":       {"what_changed", "flux Kustomization/apps  aaa111..bbb222\n--- apps/values.yaml\n-a\n+b\n", "bbb222", 0.90},
		"source diff commit":    {"source_diff", "source diff v1..v2 — 1 commits\ncommits (newest first):\n  abc1234 2026-01-02 fix\nhunks (largest changes first):\n--- main.go\n+x\n", "abc1234def", 0.90},
		"named by its object":   {"what_changed", theDiff, "flux Kustomization/apps: tag 1 -> 2", 0.90},
		"a longer object name":  {"what_changed", theDiff, "Kustomization/apps-infra", 0.50},
		"no diff in the answer": {"what_changed", "flux Kustomization/apps (sync): aaa111..bbb222\n  (diff error: clone failed)\n", "bbb222", 0.50},
		"another change's diff": {"what_changed", theDiff + "flux Kustomization/infra (sync): ccc333..ddd444\n", "ddd444", 0.50},
		"another tool":          {"pod_status", theDiff, "bbb222", 0.50},
		"never looked":          {"what_changed", "no GitOps object matched", "bbb222", 0.50},
		"no change blamed":      {"pod_status", "Running", "", 0.90},

		// The ways a real model named changes in a real knowledge base.
		"says there is none":       {"what_changed", "no GitOps object matched", "No GitOps change; EKS nodegroup rotation at 2026-09-08T12:17:04Z", 0.90},
		"says none was detected":   {"pod_status", "Running", "No GitOps change detected: a data issue in the archive", 0.90},
		"says n/a":                 {"pod_status", "Running", "N/A", 0.90},
		"kind and name apart":      {"what_changed", theDiff, "Kustomization apps installed with the wrong tag", 0.90},
		"another object's kind":    {"what_changed", theDiff, "Kustomization crds, not the apps team", 0.50},
		"named by its version":     {"what_changed", "flux HelmRelease/harbor (sync): aaa111..bbb222\n  --- values.yaml\n-  tag: 1.14.2\n+  tag: 1.15.0\n", "chart 1.14.2 → 1.15.0", 0.90},
		"a version not changed":    {"what_changed", "flux HelmRelease/harbor (sync): aaa111..bbb222\n  --- values.yaml\n   base: 1.15.0\n+  tag: 2.0.1\n", "chart 1.15.0", 0.50},
		"only the date matches":    {"what_changed", "flux HelmRelease/harbor (sync): aaa111..bbb222\n  --- values.yaml\n+  built: 2026-08-03\n", "edited on 2026-08-03", 0.50},
		"a cloud call":             {"cloud_what_changed", cloudEvent, "CloudTrail DeleteSecret by smana at 2026-08-03T17:31:26Z", 0.90},
		"a cloud resource":         {"cloud_what_changed", cloudEvent, "roles/image-gallery-app removed by hand", 0.90},
		"another cloud call":       {"cloud_what_changed", cloudEvent, "CloudTrail RevokeSecurityGroupIngress in eu-west-3", 0.50},
		"only the cloud kind":      {"cloud_what_changed", cloudEvent, "an AWS::SecretsManager::Secret edit", 0.50},
		"a cloud call never read":  {"cloud_what_changed", "no cloud changes in the window", "CloudTrail DeleteSecret by smana", 0.50},
		"a cloud call seen in Git": {"what_changed", theDiff, "CloudTrail DeleteSecret by smana", 0.50},
	} {
		m := &reviewed{reviews: []string{allSeen}, turns: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{call(tc.tool, `{}`)}},
			submits(strings.ReplaceAll(oneCause, `"bbb222"`, `"`+tc.ref+`"`)),
		}}
		got := runReviewed(t, &LoopInvestigator{Tools: []Tool{static(tc.tool, tc.out)}}, m)
		if s := got.RootCauses[0].RuleConfidence; s != tc.want {
			t.Errorf("%s: rules score = %v, want %v (%s)", name, s, tc.want, got.RootCauses[0].Facts)
		}
	}
}

func TestNothingReadNothingSeen(t *testing.T) {
	m := &reviewed{reviews: []string{allSeen}, turns: []providers.CompletionResponse{submits(oneCause)}}
	got := runReviewed(t, &LoopInvestigator{}, m)
	if s := got.RootCauses[0].RuleConfidence; s != 0.20 {
		t.Fatalf("with no tool result nothing can have been seen: score = %v (%s)", s, got.RootCauses[0].Facts)
	}
}

func TestMalformedAnswersReadAsNo(t *testing.T) {
	m := &reviewed{reviews: []string{`{"verdicts":[{"index":0,"verdict":"keep","failure_seen":"yes",` +
		`"link_seen":1,"depends_on_gaps":"all"}]}`}}
	got := reviewedRun(t, &LoopInvestigator{}, m, oneCause)
	if !got.Reviewed || len(got.RootCauses) != 1 {
		t.Fatalf("the review was lost: %+v", got)
	}
	if s := got.RootCauses[0].RuleConfidence; s != 0.30 {
		t.Errorf("score = %v, want 0.30 (%s)", s, got.RootCauses[0].Facts)
	}
}

// gapRun has two tools fail, so the review is handed gaps 0 (events) and 1 (status).
func gapRun(t *testing.T, depends string) (providers.Investigation, *reviewed) {
	t.Helper()
	m := &reviewed{
		reviews: []string{`{"verdicts":[{"index":0,"verdict":"keep","failure_seen":true,"link_seen":true` + depends + `}]}`},
		turns: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{call("what_changed", `{}`), call("kube_events", `{}`), call("pod_status", `{}`)}},
			submits(oneCause),
		},
	}
	li := &LoopInvestigator{RulesConfidence: true, Tools: []Tool{static("what_changed", theDiff),
		failing("kube_events", "denied"), failing("pod_status", "forbidden")}}
	return runReviewed(t, li, m), m
}

func TestGapUnderTheCause(t *testing.T) {
	got, m := gapRun(t, `,"depends_on_gaps":[1]`)
	for _, want := range []string{"[0] kube_events (denied)", "[1] pod_status (forbidden)"} {
		if !strings.Contains(m.asked[0], want) {
			t.Errorf("the review was not given %q:\n%s", want, m.asked[0])
		}
	}
	if got.Confidence != 0.70 {
		t.Errorf("confidence = %v, want 0.70", got.Confidence)
	}
	if want := []string{"pod_status (forbidden)", "kube_events (denied)"}; !slices.Equal(got.Unchecked, want) {
		t.Errorf("Unchecked = %q, want %q", got.Unchecked, want)
	}
}

func TestGapElsewhere(t *testing.T) {
	got, _ := gapRun(t, "")
	if got.Confidence != 0.90 {
		t.Errorf("confidence = %v, want 0.90", got.Confidence)
	}
	if want := []string{"kube_events (denied)", "pod_status (forbidden)"}; !slices.Equal(got.Unchecked, want) {
		t.Errorf("Unchecked = %q, want %q", got.Unchecked, want)
	}
}

func TestInvalidGapNumberIgnored(t *testing.T) {
	got, _ := gapRun(t, `,"depends_on_gaps":[7,-1,1.5,"0"]`)
	if got.Confidence != 0.90 {
		t.Errorf("confidence = %v, want 0.90", got.Confidence)
	}
}

func TestReviewOffKeepsTodaysScore(t *testing.T) {
	var got providers.Investigation
	li := &LoopInvestigator{RulesConfidence: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Model:      &reviewed{turns: []providers.CompletionResponse{submits(oneCause)}},
		OnComplete: func(inv providers.Investigation) { got = inv }}
	if err := li.Investigate(context.Background(), Request{Title: "x"}); err != nil {
		t.Fatal(err)
	}
	if got.Confidence != 0.55 || got.ActionConfidence != 0.55 || got.NotReviewed() {
		t.Fatalf("confidence=%v action=%v notReviewed=%v", got.Confidence, got.ActionConfidence, got.NotReviewed())
	}
}

func TestRecalledKeepsTodaysScore(t *testing.T) {
	li := &LoopInvestigator{RulesConfidence: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Model: &reviewed{reviews: []string{allSeenNoConfidence}}}
	rec := providers.Investigation{Recalled: true, Confidence: 0.82,
		RootCauses: []providers.Hypothesis{{Summary: "known", Confidence: 0.82}}}
	got, ok := li.verifyFindings(context.Background(), Request{Title: "x"}, rec, nil, nil, reviewContext{})
	if !ok || got.Confidence != 0.82 || got.RootCauses[0].Confidence != 0.82 || got.ActionConfidence != 0.82 {
		t.Fatalf("a recalled finding changed: ok=%v %+v", ok, got)
	}
}
