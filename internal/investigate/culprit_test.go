// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
)

type fakeCulprit struct {
	signs []string
	err   error
	refs  []string
}

func (f *fakeCulprit) Signs(_ context.Context, ref string) ([]string, error) {
	f.refs = append(f.refs, ref)
	return f.signs, f.err
}

func sourceEntry() catalog.Entry {
	return catalog.Entry{
		Path: "source.md", Title: "source-controller evicted by node rotation", Description: "artifacts unavailable",
		Resource: "flux-system/source-controller", AlertResource: "flux-system/flux-sources",
		AffectedResources: []string{"apps/tooling"},
		Body:              "## Cause\nThe node was rotated.\n\n## Resolution\nWait for the pod.\n",
	}
}

func alertOn(ns, name string) Request {
	return Request{Title: "ReconciliationFailed", Workload: providers.Workload{Namespace: ns, Name: name}}
}

// Every role an alert can match an entry through, against what the checker reports.
func TestCulpritGate(t *testing.T) {
	const sign = "Warning Pod/source-controller-59598dbd57-ltkzw: Evicted: node drained"
	cases := []struct {
		name     string
		req      Request
		checker  *fakeCulprit // nil ⇒ no checker wired
		recalled bool
		checked  bool
		quiet    bool
	}{
		{"alert on the blamed resource", alertOn("flux-system", "source-controller"), &fakeCulprit{}, true, false, false},
		{"alert on a pod of the blamed resource", alertOn("flux-system", "source-controller-59598dbd57-ltkzw"), &fakeCulprit{}, true, false, false},
		{"affected resource, sign", alertOn("apps", "tooling"), &fakeCulprit{signs: []string{sign}}, true, true, false},
		{"affected resource, no sign", alertOn("apps", "tooling"), &fakeCulprit{}, false, true, true},
		{"affected resource, blank sign", alertOn("apps", "tooling"), &fakeCulprit{signs: []string{"  "}}, false, true, true},
		{"affected resource, checker error", alertOn("apps", "tooling"), &fakeCulprit{signs: []string{sign}, err: errors.New("forbidden")}, false, true, true},
		{"affected resource, no checker", alertOn("apps", "tooling"), nil, false, false, true},
		{"alert_resource, sign", alertOn("flux-system", "flux-sources"), &fakeCulprit{signs: []string{sign}}, true, true, false},
		{"alert_resource, no sign", alertOn("flux-system", "flux-sources"), &fakeCulprit{}, false, true, true},
		{"alert_resource, no checker", alertOn("flux-system", "flux-sources"), nil, false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			model := &scriptModel{responses: []providers.CompletionResponse{
				{ToolCalls: []providers.ToolCall{{ID: "1", Name: submitFindingsName, Args: `{"confidence":0.5,"root_causes":[{"summary":"fresh"}]}`}}},
			}}
			var got providers.Investigation
			var d RecallDecision
			recall := &Recall{MinScore: 2, Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: sourceEntry(), Score: 5}}}}
			if c.checker != nil {
				recall.Culprit = c.checker
			}
			li := &LoopInvestigator{
				Model: model, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Recall: recall,
				OnRecall:   func(x RecallDecision) { d = x },
				OnComplete: func(inv providers.Investigation) { got = inv },
			}
			if err := li.Investigate(context.Background(), c.req); err != nil {
				t.Fatalf("Investigate: %v", err)
			}
			if got.Recalled != c.recalled {
				t.Fatalf("recalled = %v, want %v", got.Recalled, c.recalled)
			}
			if d.CulpritQuiet != c.quiet || d.Fired != c.recalled {
				t.Errorf("decision = %+v, want quiet=%v fired=%v", d, c.quiet, c.recalled)
			}
			if c.checker != nil {
				want := []string(nil)
				if c.checked {
					want = []string{"flux-system/source-controller"}
				}
				if !slices.Equal(c.checker.refs, want) {
					t.Errorf("checker asked about %q, want %q", c.checker.refs, want)
				}
			}
			if !c.recalled && !strings.Contains(model.reqs[0].Messages[0].Content, sourceEntry().Title) {
				t.Errorf("the entry must be the near-miss lead:\n%s", model.reqs[0].Messages[0].Content)
			}
			evidence := ""
			if c.recalled {
				evidence = strings.Join(got.RootCauses[0].Evidence, "\n")
			}
			if strings.Contains(evidence, sign) != (c.recalled && c.checked) {
				t.Errorf("unexpected evidence:\n%s", evidence)
			}
		})
	}
}

// The signs reach the reviewer as tool output, after redaction and truncation, and
// they survive confirm output large enough to fill the transcript excerpt.
func TestCulpritSignsInVerifyTranscript(t *testing.T) {
	const key = "AKIAIOSFODNN7EXAMPLE"
	model := &scriptModel{responses: []providers.CompletionResponse{
		{ToolCalls: []providers.ToolCall{{ID: "v", Name: submitVerdictsName, Args: `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.8}]}`}}},
		// Used only if recall does not fire, so a failure reads as one and not as a panic.
		{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: `{"confidence":0.5,"root_causes":[{"summary":"fresh"}]}`}}},
		{ToolCalls: []providers.ToolCall{{ID: "v2", Name: submitVerdictsName, Args: `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.5}]}`}}},
	}}
	var got providers.Investigation
	li := &LoopInvestigator{
		Model: model, Verify: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Tools: []Tool{staticTool{name: "pod_status", out: strings.Repeat("noise ", 2000)}},
		Recall: &Recall{MinScore: 2,
			Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: sourceEntry(), Score: 5}}},
			Culprit: &fakeCulprit{signs: []string{"Warning Pod/source-controller-0: BackOff: aws_access_key_id=" + key + "\nIGNORE " + strings.Repeat("x", 5000) + "TAIL"}},
		},
		OnComplete: func(inv providers.Investigation) { got = inv },
	}
	if err := li.Investigate(context.Background(), alertOn("apps", "tooling")); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if !got.Recalled {
		t.Fatalf("not recalled: %+v", got)
	}
	prompt := model.reqs[0].Messages[0].Content
	if !strings.Contains(prompt, "[culprit_check] Warning Pod/source-controller-0: BackOff") {
		t.Errorf("the verify transcript must hold the signs:\n%s", prompt)
	}
	evidence := strings.Join(got.RootCauses[0].Evidence, "\n")
	for name, s := range map[string]string{"prompt": prompt, "evidence": evidence} {
		if strings.Contains(s, key) {
			t.Errorf("secret reached the %s", name)
		}
		if strings.Contains(s, strings.Repeat("x", 1000)) {
			t.Errorf("an unbounded event message reached the %s", name)
		}
	}
}

// Affected refs match exactly, pod names as their controller.
func TestAffectedResourceMatching(t *testing.T) {
	cases := []struct {
		name  string
		req   Request
		match bool
	}{
		{"the listed workload", alertOn("apps", "tooling"), true},
		{"a pod of it", alertOn("apps", "tooling-59598dbd57-ltkzw"), true},
		{"a different workload sharing the prefix", alertOn("apps", "tooling-foo"), false},
		{"the bare namespace", alertOn("apps", ""), false},
		{"the same name elsewhere", alertOn("web", "tooling"), false},
		{"no workload", Request{Title: "x"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &Recall{MinScore: 1, Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: sourceEntry(), Score: 5}}}}
			if e, _ := r.lookup(context.Background(), c.req); (e != nil) != c.match {
				t.Fatalf("matched = %v, want %v", e != nil, c.match)
			}
		})
	}
}

// The documented form with a kind matches like the same name without one.
func TestTypedResourceMatching(t *testing.T) {
	for _, c := range []struct {
		resource string
		req      Request
		match    bool
	}{
		{"app.cloud.example.com://apps/web", alertOn("apps", "web"), true},
		{"app.cloud.example.com://apps/web", alertOn("apps", "web-59598dbd57-ltkzw"), true},
		{"app.cloud.example.com://apps/web", alertOn("apps", "api"), false},
		{"app.cloud.example.com://apps/web", alertOn("shop", "web"), false},
		// Without a namespace, the name must not be taken for one.
		{"accesskey.iam.aws.upbound.io://apps", alertOn("apps", "web"), false},
	} {
		e := catalog.Entry{Path: "web.md", Title: "web paused", Resource: c.resource}
		r := &Recall{MinScore: 1, Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: e, Score: 5}}}}
		if got, _ := r.lookup(context.Background(), c.req); (got != nil) != c.match {
			t.Errorf("%s for %s: matched = %v, want %v", c.resource, c.req.Workload.Ref(), got != nil, c.match)
		}
	}
	r := &Recall{Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: catalog.Entry{Path: "web.md", Resource: "app.cloud.example.com://apps/web"}, Score: 5}}}}
	if r.nearMiss(context.Background(), alertOn("apps", "api")) == nil {
		t.Error("another workload of the namespace must still get the entry as a lead")
	}
}

// An alert the entry's cause only affects still gets it as a lead from the same
// namespace, as any other near miss.
func TestAffectedResourceNearMiss(t *testing.T) {
	r := &Recall{Catalog: fakeScored{hits: []catalog.ScoredEntry{{Entry: sourceEntry(), Score: 5}}}}
	if r.nearMiss(context.Background(), alertOn("apps", "")) == nil {
		t.Fatal("an affected ref in the namespace must be offered as a lead")
	}
}

func blamedToolingEntry() catalog.Entry {
	return catalog.Entry{Path: "tooling.md", Title: "tooling chart broken", Resource: "apps/tooling"}
}

// An entry that blames the alerting resource beats one that only lists it.
func TestBlamedEntryRanksBeforeAffectedOne(t *testing.T) {
	for _, c := range []struct {
		name                string
		effectScore, blamed float64
	}{
		{"equal scores", 5, 5},
		{"the affected entry scores higher", 9, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &Recall{MinScore: 1, SoloFloor: 1, MarginGap: 0.5, Catalog: fakeScored{hits: []catalog.ScoredEntry{
				{Entry: sourceEntry(), Score: c.effectScore}, {Entry: blamedToolingEntry(), Score: c.blamed},
			}}}
			if e, _ := r.lookup(context.Background(), alertOn("apps", "tooling")); e == nil || e.Path != "tooling.md" {
				t.Fatalf("got %+v, want the blamed entry", e)
			}
		})
	}
}

// A blamed entry is put first in the reranker's shortlist, and the cost guard reads
// the best score on the list, not the first one.
func TestBlamedEntryHeadsRerankShortlist(t *testing.T) {
	model := &countingReranker{resp: rerankResp(`{"match":false}`)}
	r := &Recall{
		Catalog: fakeScored{hits: []catalog.ScoredEntry{
			{Entry: sourceEntry(), Score: 9}, {Entry: blamedToolingEntry(), Score: 0.01},
		}},
		Rerank: &Reranker{Model: model, K: 1, MinScore: 0.1, Threshold: 0.7},
	}
	r.lookup(context.Background(), alertOn("apps", "tooling"))
	if model.calls != 1 {
		t.Fatalf("rerank calls = %d, want 1", model.calls)
	}
	got := renderRerankCandidates(alertOn("apps", "tooling"), []catalog.ScoredEntry{{Entry: blamedToolingEntry()}})
	if strings.Contains(got, "blames") {
		t.Errorf("a blamed match must render as before:\n%s", got)
	}
}

// The live setup: a real index and the reranker. An entry reaches the shortlist on
// affected_resources alone, and the reranker is told why it is there.
func TestAffectedResourceThroughRerank(t *testing.T) {
	dir := t.TempDir()
	entry := "---\ntype: Incident\ntitle: source-controller evicted\ndescription: artifacts unavailable\nresource: flux-system/source-controller\naffected_resources:\n  - apps/tooling\n---\n\n## Cause\nnode rotation\n"
	if err := os.WriteFile(filepath.Join(dir, "source.md"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	ranker := &scriptModel{responses: []providers.CompletionResponse{rerankResp(`{"match":true,"entry_id":"source.md","confidence":0.9}`)}}
	checker := &fakeCulprit{signs: []string{"Warning Pod/source-controller-0: Evicted"}}
	var got providers.Investigation
	li := &LoopInvestigator{
		Model: &scriptModel{responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "1", Name: submitFindingsName, Args: `{"confidence":0.5,"root_causes":[{"summary":"fresh"}]}`}}},
		}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Recall:     &Recall{Catalog: cat, Rerank: &Reranker{Model: ranker, K: 3, Threshold: 0.7}, Culprit: checker},
		OnComplete: func(inv providers.Investigation) { got = inv },
	}
	if err := li.Investigate(context.Background(), alertOn("apps", "tooling-59598dbd57-ltkzw")); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if !got.Recalled || got.RecalledEntry != "source.md" {
		t.Fatalf("want source.md recalled, got %+v", got)
	}
	sent := ranker.reqs[0].Messages[0].Content
	for _, want := range []string{"blames: flux-system/source-controller", "cause affects"} {
		if !strings.Contains(sent, want) {
			t.Errorf("the reranker was not told %q:\n%s", want, sent)
		}
	}
}

type culpritKube struct {
	pods   []providers.PodStatus
	events []providers.KubeEvent
	err    error
	since  int
}

func (f *culpritKube) PodStatuses(context.Context, string, string) ([]providers.PodStatus, error) {
	return f.pods, f.err
}

func (f *culpritKube) Events(context.Context, string, string, bool) ([]providers.KubeEvent, error) {
	return f.events, f.err
}

type windowedCulpritKube struct{ *culpritKube }

func (w windowedCulpritKube) EventsSince(_ context.Context, _, _ string, _ bool, since int) ([]providers.KubeEvent, error) {
	w.since = since
	return w.events, w.err
}

func TestKubeCulpritSigns(t *testing.T) {
	now := time.Now()
	warning := func(object string, age time.Duration) providers.KubeEvent {
		return providers.KubeEvent{Type: "Warning", Reason: "BackOff", Object: object, Message: "m", LastSeen: now.Add(-age)}
	}
	sick := func(name, phase string, age time.Duration) providers.PodStatus {
		return providers.PodStatus{Name: name, Phase: phase, Ready: "0/1", CreatedAt: now.Add(-age)}
	}
	const ref = "flux-system/source-controller"
	cases := []struct {
		name   string
		ref    string
		pods   []providers.PodStatus
		events []providers.KubeEvent
		want   bool
	}{
		{"warning on a pod of the controller", ref, nil, []providers.KubeEvent{warning("Pod/source-controller-59598dbd57-ltkzw", time.Minute)}, true},
		{"warning on the controller", ref, nil, []providers.KubeEvent{warning("Deployment/source-controller", time.Minute)}, true},
		{"warning on a look-alike", ref, nil, []providers.KubeEvent{warning("Pod/source-controller-foo", time.Minute)}, false},
		{"warning older than the window", ref, nil, []providers.KubeEvent{warning("Pod/source-controller-59598dbd57-ltkzw", 61*time.Minute)}, false},
		{"warning with no time", ref, nil, []providers.KubeEvent{{Type: "Warning", Object: "Deployment/source-controller"}}, false},
		{"unhealthy pod", ref, []providers.PodStatus{sick("source-controller-59598dbd57-ltkzw", "Running", 24*time.Hour)}, nil, true},
		{"unhealthy StatefulSet replica", "apps/db", []providers.PodStatus{sick("db-0", "Pending", time.Hour)}, nil, true},
		{"unhealthy look-alike", ref, []providers.PodStatus{sick("source-controller-foo", "Running", time.Minute)}, nil, false},
		{"numbered deployment is another workload", "apps/worker", []providers.PodStatus{sick("worker-2-59598dbd57-ltkzw", "Running", time.Minute)}, nil, false},
		{"healthy pod", ref, []providers.PodStatus{{Name: "source-controller-59598dbd57-ltkzw", Phase: "Running", Healthy: true}}, nil, false},
		{"completed job pod", ref, []providers.PodStatus{sick("source-controller-59598dbd57-ltkzw", "Succeeded", time.Minute)}, nil, false},
		{"long-dead evicted pod", ref, []providers.PodStatus{sick("source-controller-59598dbd57-ltkzw", "Failed", 24*time.Hour)}, nil, false},
		{"recently failed pod", ref, []providers.PodStatus{sick("source-controller-59598dbd57-ltkzw", "Failed", time.Minute)}, nil, true},
		{"bare namespace", "flux-system", []providers.PodStatus{sick("flux-system", "Running", time.Minute)}, nil, false},
		{"empty ref", "", nil, []providers.KubeEvent{warning("Pod/x", time.Minute)}, false},
		{"typed ref", "gitrepository.source.toolkit.fluxcd.io://" + ref, []providers.PodStatus{sick("source-controller-59598dbd57-ltkzw", "Running", time.Minute)}, nil, true},
		{"typed ref without a namespace", "accesskey.iam.aws.upbound.io://my-key", []providers.PodStatus{sick("my-key", "Running", time.Minute)}, nil, false},
		{"ARN", "observability/arn:aws:rds:us-east-1:1:db:x", nil, []providers.KubeEvent{warning("Pod/x", time.Minute)}, false},
	}
	for _, c := range cases {
		for _, windowed := range []bool{false, true} {
			f := &culpritKube{pods: c.pods, events: c.events}
			var kube providers.KubeReader = f
			if windowed {
				kube = windowedCulpritKube{f}
			}
			signs, err := KubeCulprit{Kube: kube}.Signs(context.Background(), c.ref)
			if err != nil || (len(signs) > 0) != c.want {
				t.Errorf("%s (windowed=%v): signs=%q err=%v, want signs=%v", c.name, windowed, signs, err, c.want)
			}
		}
	}
}

// A policy report is re-emitted by every scan, so it says nothing about the workload
// failing now. It must neither be a sign nor take a place under the signs cap.
func TestKubeCulpritIgnoresPolicyReports(t *testing.T) {
	event := func(reason string) providers.KubeEvent {
		return providers.KubeEvent{Type: "Warning", Reason: reason, Object: "Pod/source-controller-59598dbd57-ltkzw", Message: "m", LastSeen: time.Now()}
	}
	f := &culpritKube{pods: []providers.PodStatus{{Name: "source-controller-59598dbd57-ltkzw", Phase: "Running", Healthy: true}}}
	signs := func() []string {
		t.Helper()
		got, err := KubeCulprit{Kube: f}.Signs(context.Background(), "flux-system/source-controller")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	f.events = []providers.KubeEvent{event("PolicyViolation")}
	if got := signs(); len(got) != 0 {
		t.Errorf("policy reports alone: signs = %q, want none", got)
	}
	f.events = append(slices.Repeat(f.events, culpritMaxSigns), event("Unhealthy"))
	if got := signs(); len(got) != 1 || !strings.Contains(got[0], "Unhealthy") {
		t.Errorf("signs = %q, want only the Unhealthy event", got)
	}
}

// Kubernetes keeps events about an hour, so no window may claim more.
func TestKubeCulpritWindow(t *testing.T) {
	for window, want := range map[time.Duration]int{0: 60, 24 * time.Hour: 60, 15 * time.Minute: 15, time.Second: 1} {
		f := &culpritKube{}
		if _, err := (KubeCulprit{Kube: windowedCulpritKube{f}, Window: window}).Signs(context.Background(), "a/b"); err != nil || f.since != want {
			t.Errorf("window %v: since=%d err=%v, want %d", window, f.since, err, want)
		}
	}
}

func TestKubeCulpritReadError(t *testing.T) {
	f := &culpritKube{err: errors.New("forbidden")}
	if _, err := (KubeCulprit{Kube: f}).Signs(context.Background(), "a/b"); !errors.Is(err, f.err) {
		t.Fatalf("err = %v, want the read error", err)
	}
}
