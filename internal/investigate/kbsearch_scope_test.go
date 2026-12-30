// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
)

// TestKBSearchLabelsOutOfScopeHits verifies that kb_search still returns
// out-of-scope entries to the model, with an explicit scope mismatch line
// directly under the heading, while unscoped and matching entries carry no
// scope line.
func TestKBSearchLabelsOutOfScopeHits(t *testing.T) {
	entries := []catalog.Entry{
		{
			Title:        "Staging OOM",
			Path:         "staging-oom.md",
			Description:  "staging memory limit",
			Body:         "## Cause\nstaging pod exceeded memory",
			Environments: []string{"staging"},
		},
		{
			Title:       "Generic OOM",
			Path:        "generic-oom.md",
			Description: "generic memory limit",
			Body:        "## Cause\ngeneric pod exceeded memory",
		},
		{
			Title:        "Prod OOM",
			Path:         "prod-oom.md",
			Description:  "prod memory limit",
			Body:         "## Cause\nprod pod exceeded memory",
			Environments: []string{"production"},
		},
	}

	checkOutput := func(t *testing.T, out string) {
		t.Helper()
		wantStagingBlock := "## Staging OOM  (staging-oom.md)\nscope: environments=staging; this incident: production (does not match)\nstaging memory limit\n"
		if !strings.Contains(out, wantStagingBlock) {
			t.Fatalf("expected scope note directly under out-of-scope heading:\nwant substring:\n%s\ngot:\n%s", wantStagingBlock, out)
		}
		wantGenericBlock := "## Generic OOM  (generic-oom.md)\ngeneric memory limit\n"
		if !strings.Contains(out, wantGenericBlock) {
			t.Fatalf("unscoped entry must not have a scope line:\nwant substring:\n%s\ngot:\n%s", wantGenericBlock, out)
		}
		wantProdBlock := "## Prod OOM  (prod-oom.md)\nprod memory limit\n"
		if !strings.Contains(out, wantProdBlock) {
			t.Fatalf("matching entry must not have a scope line:\nwant substring:\n%s\ngot:\n%s", wantProdBlock, out)
		}
		if strings.Count(out, "scope:") != 1 {
			t.Fatalf("expected exactly one scope: line in output, got %d:\n%s", strings.Count(out, "scope:"), out)
		}
	}

	t.Run("unscored catalog", func(t *testing.T) {
		tool := (KBSearchTool{Catalog: fakeCatalog{entries: entries}}).withScope("production", "prod-eu")
		out, err := tool.Call(context.Background(), `{"query":"oom"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		checkOutput(t, out)
	})

	t.Run("scored catalog", func(t *testing.T) {
		scored := make([]catalog.ScoredEntry, len(entries))
		for i, e := range entries {
			scored[i] = catalog.ScoredEntry{Entry: e, Score: float64(10 - i)}
		}
		tool := (KBSearchTool{Catalog: fakeScoredCatalog{hits: scored}}).withScope("production", "prod-eu")
		out, err := tool.Call(context.Background(), `{"query":"oom"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		checkOutput(t, out)
	})

	t.Run("loop wires request scope into kb_search", func(t *testing.T) {
		model := &scriptModel{responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "s1", Name: "kb_search", Args: `{"query":"oom"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "f1", Name: submitFindingsName, Args: `{"confidence":0.8,"root_causes":[{"summary":"oom"}]}`}}},
		}}
		li := &LoopInvestigator{
			Model:  model,
			Tools:  []Tool{KBSearchTool{Catalog: fakeCatalog{entries: entries}}},
			Scopes: ClusterScopes{"prod-eu": {}},
			Log:    discardLog,
		}
		err := li.Investigate(context.Background(), Request{
			Title:       "OOMKilled",
			Environment: "production",
			Cluster:     "prod-eu",
		})
		if err != nil {
			t.Fatalf("Investigate: %v", err)
		}
		if len(model.reqs) < 2 {
			t.Fatalf("expected at least 2 model turns, got %d", len(model.reqs))
		}
		var toolOutput string
		for _, m := range model.reqs[1].Messages {
			if m.Role == "tool" {
				toolOutput = m.Content
				break
			}
		}
		checkOutput(t, toolOutput)
	})
}

// TestKBSearchObserveTopHitSkipsOutOfScope verifies that observeTopHit ignores
// out-of-scope entries even when they out-score in-scope hits, so an
// out-of-scope runbook never becomes Investigation.MatchedKnowledge.
func TestKBSearchObserveTopHitSkipsOutOfScope(t *testing.T) {
	t.Run("skips out-of-scope top hit and records next in-scope hit above bar", func(t *testing.T) {
		tr := newKBHitTracker(4.0)
		cat := fakeScoredCatalog{hits: []catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:        "Staging OOM",
					Path:         "staging-oom.md",
					Environments: []string{"staging"},
				},
				Score: 9.0,
			},
			{
				Entry: catalog.Entry{
					Title:        "Prod OOM",
					Path:         "prod-oom.md",
					Environments: []string{"production"},
					Body:         "## Resolution\nRaise limit.",
				},
				Score: 6.0,
			},
		}}
		tool := (KBSearchTool{Catalog: cat}).withHitTracker(tr).withScope("production", "prod-eu")
		if _, err := tool.Call(context.Background(), `{"query":"oom"}`); err != nil {
			t.Fatalf("Call: %v", err)
		}
		top := tr.top()
		if top == nil {
			t.Fatal("expected in-scope runner-up to be recorded, got nil")
		}
		if top.Path != "prod-oom.md" || top.Score != 6.0 || top.SectionAnchor != "#resolution" {
			t.Fatalf("recorded unexpected hit: %+v", top)
		}
	})

	t.Run("records nothing when only out-of-scope hits clear the bar", func(t *testing.T) {
		tr := newKBHitTracker(4.0)
		cat := fakeScoredCatalog{hits: []catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:    "US OOM",
					Path:     "us-oom.md",
					Clusters: []string{"prod-us"},
				},
				Score: 9.0,
			},
			{
				Entry: catalog.Entry{
					Title:        "Weak Prod OOM",
					Path:         "weak-prod.md",
					Environments: []string{"production"},
				},
				Score: 2.0,
			},
		}}
		tool := (KBSearchTool{Catalog: cat}).withHitTracker(tr).withScope("production", "prod-eu")
		if _, err := tool.Call(context.Background(), `{"query":"oom"}`); err != nil {
			t.Fatalf("Call: %v", err)
		}
		if top := tr.top(); top != nil {
			t.Fatalf("must not record out-of-scope hit or below-bar hit, got %+v", top)
		}
	})

	t.Run("loop Investigation.MatchedKnowledge excludes out-of-scope top hit", func(t *testing.T) {
		cat := fakeScoredCatalog{hits: []catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:        "Staging OOM",
					Path:         "staging-oom.md",
					Environments: []string{"staging"},
				},
				Score: 9.0,
			},
		}}
		model := &scriptModel{responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "s1", Name: "kb_search", Args: `{"query":"oom"}`}}},
			{ToolCalls: []providers.ToolCall{{ID: "f1", Name: submitFindingsName, Args: `{"confidence":0.8,"root_causes":[{"summary":"oom"}]}`}}},
		}}
		var got providers.Investigation
		li := &LoopInvestigator{
			Model:      model,
			Tools:      []Tool{KBSearchTool{Catalog: cat}},
			Scopes:     ClusterScopes{"prod-eu": {}},
			Log:        discardLog,
			OnComplete: func(inv providers.Investigation) { got = inv },
		}
		err := li.Investigate(context.Background(), Request{
			Title:       "OOMKilled",
			Environment: "production",
			Cluster:     "prod-eu",
		})
		if err != nil {
			t.Fatalf("Investigate: %v", err)
		}
		if got.MatchedKnowledge != nil {
			t.Fatalf("out-of-scope kb_search hit must never become MatchedKnowledge, got %+v", got.MatchedKnowledge)
		}
	})
}
