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

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
)

func TestClusterScopesFor(t *testing.T) {
	sc := ClusterScope{Name: "", Environment: "prod", Tools: []Tool{echoTool{name: "t1"}}}
	single := SingleScope(sc)

	got, ok := single.For("")
	if !ok {
		t.Fatal("SingleScope(sc).For(\"\") returned ok=false, want true")
	}
	if got.Environment != "prod" || len(got.Tools) != 1 || got.Tools[0].Name() != "t1" {
		t.Fatalf("SingleScope(sc).For(\"\") = %+v, want %+v", got, sc)
	}
	if _, ok := single.For("x"); ok {
		t.Fatal("SingleScope(sc).For(\"x\") returned ok=true, want false")
	}
	if _, ok := ClusterScopes(nil).For(""); ok {
		t.Fatal("nil ClusterScopes.For(\"\") returned ok=true, want false")
	}

	multi := ClusterScopes{
		"a": {Name: "a", Environment: "staging"},
		"b": {Name: "b", Environment: "prod"},
	}
	if got, ok := multi.For("b"); !ok || got.Name != "b" || got.Environment != "prod" {
		t.Fatalf("multi.For(\"b\") = (%+v, %v), want (b/prod, true)", got, ok)
	}
	if _, ok := multi.For(""); ok {
		t.Fatal("multi.For(\"\") returned ok=true, want false")
	}
}

func TestLoopUsesTheRequestsScope(t *testing.T) {
	submit := providers.CompletionResponse{
		ToolCalls: []providers.ToolCall{{
			ID:   "1",
			Name: submitFindingsName,
			Args: `{"confidence":0.9,"verdict":"action_suggested","root_causes":[{"summary":"x","confidence":0.9,"evidence":["ok"],"suggested_action":"fix"}]}`,
		}},
	}
	model := &scriptModel{responses: []providers.CompletionResponse{submit, submit}}

	li := &LoopInvestigator{
		Model: model,
		Tools: []Tool{echoTool{name: "s"}},
		Scopes: ClusterScopes{
			"a": {
				Name: "a",
				Tools: []Tool{
					echoTool{name: "ta"},
					GitOpsStatusTool{Engine: "flux"},
				},
			},
			"b": {
				Name: "b",
				Tools: []Tool{
					echoTool{name: "tb"},
					GitOpsStatusTool{Engine: "argocd"},
				},
			},
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// Request targeting cluster "b": offered s, tb, argocd gitops_resource_status; never ta;
	// system prompt reflects Argo CD (not Flux); no duplicate tool names.
	if err := li.Investigate(context.Background(), Request{Cluster: "b", Title: "pod failing"}); err != nil {
		t.Fatalf("Investigate(b): %v", err)
	}
	if len(model.reqs) != 1 {
		t.Fatalf("got %d model requests, want 1", len(model.reqs))
	}
	reqB := model.reqs[0]
	namesB := make([]string, len(reqB.Tools))
	seen := map[string]bool{}
	for i, sp := range reqB.Tools {
		if seen[sp.Name] {
			t.Fatalf("duplicate tool name %q offered to model: %v", sp.Name, reqB.Tools)
		}
		seen[sp.Name] = true
		namesB[i] = sp.Name
	}
	if !slices.Contains(namesB, "s") || !slices.Contains(namesB, "tb") {
		t.Fatalf("cluster b tools = %v, want s and tb", namesB)
	}
	if slices.Contains(namesB, "ta") {
		t.Fatalf("cluster b tools must never include ta, got %v", namesB)
	}
	if !strings.Contains(reqB.System, "Argo CD") {
		t.Errorf("cluster b system prompt must reflect Argo CD from scope tools, got:\n%s", reqB.System)
	}

	// Request targeting cluster "a": offered s, ta, flux gitops_resource_status; never tb;
	// system prompt reflects Flux.
	if err := li.Investigate(context.Background(), Request{Cluster: "a", Title: "pod failing"}); err != nil {
		t.Fatalf("Investigate(a): %v", err)
	}
	if len(model.reqs) != 2 {
		t.Fatalf("got %d model requests, want 2", len(model.reqs))
	}
	reqA := model.reqs[1]
	namesA := make([]string, len(reqA.Tools))
	for i, sp := range reqA.Tools {
		namesA[i] = sp.Name
	}
	if !slices.Contains(namesA, "s") || !slices.Contains(namesA, "ta") {
		t.Fatalf("cluster a tools = %v, want s and ta", namesA)
	}
	if slices.Contains(namesA, "tb") {
		t.Fatalf("cluster a tools must never include tb, got %v", namesA)
	}
	if !strings.Contains(reqA.System, "Flux") {
		t.Errorf("cluster a system prompt must reflect Flux from scope tools, got:\n%s", reqA.System)
	}
}

func TestLoopRecallUsesScopeConfirmAndCulprit(t *testing.T) {
	cat := fakeScored{hits: []catalog.ScoredEntry{{Entry: sourceEntry(), Score: 10}}}
	culpritA := &fakeCulprit{signs: []string{"cluster-a sign"}}
	culpritB := &fakeCulprit{signs: []string{"Warning Pod/source-controller-0: Evicted"}}
	podA := &fakeConfirmTool{name: "pod_status", out: "cluster-a pods"}
	podB := &fakeConfirmTool{name: "pod_status", out: "source-controller-0 Pending"}

	model := &scriptModel{} // recall short-circuits; main model must not be called
	var delivered *providers.Investigation
	li := &LoopInvestigator{
		Model: model,
		Recall: &Recall{
			Catalog:   cat,
			MinScore:  1.0,
			SoloFloor: 4.0,
			MarginGap: 1.0,
		},
		Scopes: ClusterScopes{
			"a": {Name: "a", Tools: []Tool{podA}, Culprit: culpritA},
			"b": {Name: "b", Tools: []Tool{podB}, Culprit: culpritB},
		},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnComplete: func(inv providers.Investigation) { delivered = &inv },
	}

	req := Request{
		Cluster:  "b",
		Title:    "ReconciliationFailed",
		Workload: providers.Workload{Namespace: "apps", Name: "tooling"},
	}
	if err := li.Investigate(context.Background(), req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if len(model.reqs) != 0 {
		t.Fatalf("expected instant recall short-circuit (0 model calls), got %d", len(model.reqs))
	}
	if len(culpritA.refs) != 0 {
		t.Errorf("cluster a culprit checker must not be called, got refs %v", culpritA.refs)
	}
	if len(culpritB.refs) != 1 {
		t.Fatalf("cluster b culprit checker calls = %d, want 1", len(culpritB.refs))
	}
	if podA.gotArgs != "" {
		t.Errorf("cluster a pod_status must not be called, got args %q", podA.gotArgs)
	}
	if podB.gotArgs == "" {
		t.Fatal("cluster b pod_status was not called by confirmRecall")
	}
	if delivered == nil || !delivered.Recalled {
		t.Fatalf("expected recalled delivery, got %+v", delivered)
	}
	if delivered.Cluster != "b" {
		t.Errorf("delivered.Cluster = %q, want %q", delivered.Cluster, "b")
	}
	ev := strings.Join(delivered.RootCauses[0].Evidence, "\n")
	if !strings.Contains(ev, "source-controller-0 Pending") {
		t.Errorf("confirm evidence missing cluster b pod_status output:\n%s", ev)
	}
}

func TestLoopGivesUpOnAnUnknownScope(t *testing.T) {
	cat := fakeScored{hits: []catalog.ScoredEntry{{Entry: sourceEntry(), Score: 10}}}

	for _, tc := range []struct {
		name   string
		scopes ClusterScopes
	}{
		{"configured scopes", ClusterScopes{"a": {Name: "a"}}},
		{"no scopes configured", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scriptModel{}
			recallFired := false
			li := &LoopInvestigator{
				Model:    model,
				Scopes:   tc.scopes,
				Recall:   &Recall{Catalog: cat, MinScore: 1.0, SoloFloor: 4.0, MarginGap: 1.0},
				OnRecall: func(RecallDecision) { recallFired = true },
				Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			}

			err := li.Investigate(context.Background(), Request{
				Cluster:  "zzz",
				Title:    "ReconciliationFailed",
				Workload: providers.Workload{Namespace: "flux-system", Name: "source-controller"},
			})
			if !errors.Is(err, ErrClusterNotConfigured) {
				t.Fatalf("Investigate(zzz) err = %v, want ErrClusterNotConfigured", err)
			}
			if len(model.reqs) != 0 {
				t.Errorf("expected 0 model calls on unknown scope, got %d", len(model.reqs))
			}
			if recallFired {
				t.Error("recall must not be consulted for an unknown cluster scope")
			}
		})
	}
}

func TestStampRequestFactsPrefersResolvedCluster(t *testing.T) {
	var inv providers.Investigation
	stampRequestFacts(&inv, Request{
		Cluster: "prod-a",
		Labels:  map[string]string{"cluster": "central"},
	})
	if inv.Cluster != "prod-a" {
		t.Errorf("inv.Cluster = %q, want %q", inv.Cluster, "prod-a")
	}

	var invFallback providers.Investigation
	stampRequestFacts(&invFallback, Request{
		Labels: map[string]string{"cluster": "central"},
	})
	if invFallback.Cluster != "central" {
		t.Errorf("invFallback.Cluster = %q, want %q", invFallback.Cluster, "central")
	}
}
