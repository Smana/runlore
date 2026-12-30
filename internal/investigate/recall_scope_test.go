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

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
)

func scopedReq(environment, cluster string) Request {
	r := okReq()
	r.Environment = environment
	r.Cluster = cluster
	return r
}

// TestRecallSkipsOutOfScopeEntry verifies that an entry whose environments or
// clusters filter does not match the incident is filtered before the recall gate,
// so a sole out-of-scope candidate falls through with no_resource_match.
func TestRecallSkipsOutOfScopeEntry(t *testing.T) {
	t.Run("environment mismatch rejects as no_resource_match", func(t *testing.T) {
		h, shutdown, err := telemetry.Setup(context.Background())
		if err != nil {
			t.Fatalf("telemetry setup: %v", err)
		}
		defer func() { _ = shutdown(context.Background()) }()
		t.Cleanup(func() { otel.SetMeterProvider(noop.NewMeterProvider()) })

		r := recallWith([]catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:        "Staging OOM",
					Path:         "staging.md",
					Resource:     "apps/web",
					Environments: []string{"staging"},
				},
				Score: 6.0,
			},
		})
		r.Metrics = telemetry.NewMetrics()

		if e, _ := r.lookup(context.Background(), scopedReq("production", "prod-eu")); e != nil {
			t.Fatalf("out-of-scope staging entry must not fire for production incident, got %q", e.Path)
		}
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `reason="no_resource_match"`) {
			t.Fatalf("out-of-scope sole candidate must reject as no_resource_match:\n%s", rec.Body.String())
		}
	})

	t.Run("cluster mismatch skips entry", func(t *testing.T) {
		r := recallWith([]catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:    "US OOM",
					Path:     "us.md",
					Resource: "apps/web",
					Clusters: []string{"prod-us"},
				},
				Score: 6.0,
			},
		})
		if e, _ := r.lookup(context.Background(), scopedReq("production", "prod-eu")); e != nil {
			t.Fatalf("out-of-scope cluster entry must not fire, got %q", e.Path)
		}
	})

	t.Run("in-scope entry fires", func(t *testing.T) {
		r := recallWith([]catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:        "Prod EU OOM",
					Path:         "prod-eu.md",
					Resource:     "apps/web",
					Environments: []string{"production"},
					Clusters:     []string{"prod-eu"},
				},
				Score: 6.0,
			},
		})
		e, _ := r.lookup(context.Background(), scopedReq("production", "prod-eu"))
		if e == nil || e.Path != "prod-eu.md" {
			t.Fatalf("in-scope entry must fire, got %+v", e)
		}
	})
}

// TestRecallFallbackRunnerUpIsInScope verifies that when a higher-scoring entry
// is out of scope, filtering drops it so an in-scope runner-up can fire cleanly,
// and that outcome-decay fallback also never resurfaces an out-of-scope runner-up.
func TestRecallFallbackRunnerUpIsInScope(t *testing.T) {
	t.Run("in-scope runner-up fires after out-of-scope top hit is filtered", func(t *testing.T) {
		r := recallWith([]catalog.ScoredEntry{
			{
				Entry: catalog.Entry{
					Title:        "Staging OOM",
					Path:         "staging.md",
					Resource:     "apps/web",
					Environments: []string{"staging"},
				},
				Score: 9.0,
			},
			{
				Entry: catalog.Entry{
					Title:        "Prod OOM",
					Path:         "prod.md",
					Resource:     "apps/web",
					Environments: []string{"production"},
				},
				Score: 6.0,
			},
		})
		e, _ := r.lookup(context.Background(), scopedReq("production", "prod-eu"))
		if e == nil {
			t.Fatal("in-scope runner-up must fire once out-of-scope top hit is filtered")
		}
		if e.Path != "prod.md" {
			t.Fatalf("fired %q, want prod.md", e.Path)
		}
	})

	t.Run("outcome fallback skips out-of-scope candidate and fires healthy in-scope runner-up", func(t *testing.T) {
		r := &Recall{
			Catalog: fakeScored{hits: []catalog.ScoredEntry{
				{
					Entry: catalog.Entry{
						Path:         "stale-prod.md",
						Resource:     "apps/web",
						Environments: []string{"production"},
					},
					Score: 9.0,
				},
				{
					Entry: catalog.Entry{
						Path:         "staging.md",
						Resource:     "apps/web",
						Environments: []string{"staging"},
					},
					Score: 8.0,
				},
				{
					Entry: catalog.Entry{
						Path:         "healthy-prod.md",
						Resource:     "apps/web",
						Environments: []string{"production"},
					},
					Score: 6.0,
				},
			}},
			MinScore: 1.5, SoloFloor: 4.0, MarginGap: 1.0,
			Outcome: fakeOutcome{counts: map[string]outcome.Aggregate{
				"stale-prod.md": {Recalls: 4, Resolved: 0}, // factor 1/6 < 0.5 → rejected winner
			}},
			OutcomePrior: 2.0, OutcomeFloor: 0.5,
		}
		e, _, rejected := r.lookupWithUsage(context.Background(), scopedReq("production", "prod-eu"), nil)
		if e == nil {
			t.Fatal("healthy in-scope runner-up must fire after decayed winner is rejected")
		}
		if e.Path != "healthy-prod.md" {
			t.Fatalf("fired %q, want healthy-prod.md", e.Path)
		}
		if len(rejected) != 1 || rejected[0] != "stale-prod.md" {
			t.Fatalf("rejected = %v, want [stale-prod.md]", rejected)
		}
	})
}

// TestNearMissSkipsOutOfScopeEntry verifies that nearMissExcluding never returns
// an out-of-scope entry as an unverified lead, and falls through to the next
// in-scope agreeing entry when one exists.
func TestNearMissSkipsOutOfScopeEntry(t *testing.T) {
	req := Request{
		Title:       "pod crashloop",
		Environment: "production",
		Cluster:     "prod-eu",
		Workload:    providers.Workload{Namespace: "apps", Name: "web"},
	}

	t.Run("sole out-of-scope entry returns nil", func(t *testing.T) {
		r := &Recall{
			MinScore: 4.0, MarginGap: 2.0, SoloFloor: 4.0,
			Catalog: fakeScored{hits: []catalog.ScoredEntry{
				{
					Entry: catalog.Entry{
						Title:        "Staging OOM",
						Path:         "staging.md",
						Resource:     "apps/web",
						Environments: []string{"staging"},
					},
					Score: 6.0,
				},
			}},
		}
		if nm := r.nearMiss(context.Background(), req); nm != nil {
			t.Fatalf("out-of-scope entry must not be offered as a near-miss lead, got %q", nm.Path)
		}
	})

	t.Run("skips out-of-scope hit and returns in-scope hit", func(t *testing.T) {
		r := &Recall{
			MinScore: 4.0, MarginGap: 2.0, SoloFloor: 4.0,
			Catalog: fakeScored{hits: []catalog.ScoredEntry{
				{
					Entry: catalog.Entry{
						Title:    "US OOM",
						Path:     "us.md",
						Resource: "apps/web",
						Clusters: []string{"prod-us"},
					},
					Score: 8.0,
				},
				{
					Entry: catalog.Entry{
						Title:    "Generic OOM",
						Path:     "generic.md",
						Resource: "apps/web",
					},
					Score: 5.0,
				},
			}},
		}
		nm := r.nearMiss(context.Background(), req)
		if nm == nil {
			t.Fatal("expected in-scope near-miss lead, got nil")
		}
		if nm.Path != "generic.md" {
			t.Fatalf("nearMiss = %q, want generic.md", nm.Path)
		}
	})
}

// TestLoopDerivesEnvironmentFromClusterScope verifies that Investigate populates
// req.Environment from the resolved ClusterScope.Environment so recall and the
// delivered investigation use the registry environment even when a caller sets
// only req.Cluster (or passes a different environment).
func TestLoopDerivesEnvironmentFromClusterScope(t *testing.T) {
	cat := fakeScored{hits: []catalog.ScoredEntry{
		{
			Entry: catalog.Entry{
				Title:        "Staging OOM",
				Path:         "staging.md",
				Resource:     "apps/web",
				Environments: []string{"staging"},
				Body:         "## Cause\nstaging\n## Resolution\nfix staging",
			},
			Score: 9.0,
		},
		{
			Entry: catalog.Entry{
				Title:        "Prod OOM",
				Path:         "prod.md",
				Resource:     "apps/web",
				Environments: []string{"production"},
				Body:         "## Cause\nprod\n## Resolution\nfix prod",
			},
			Score: 6.0,
		},
	}}

	for _, tc := range []struct {
		name   string
		reqEnv string
	}{
		{name: "caller leaves Environment empty", reqEnv: ""},
		{name: "registry Environment overrides caller Environment", reqEnv: "staging"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scriptModel{}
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
					"prod-eu": {Name: "prod-eu", Environment: "production"},
				},
				Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnComplete: func(inv providers.Investigation) { delivered = &inv },
			}
			req := Request{
				Cluster:     "prod-eu",
				Environment: tc.reqEnv,
				Title:       "pod OOMKilled",
				Workload:    providers.Workload{Namespace: "apps", Name: "web"},
			}
			if err := li.Investigate(context.Background(), req); err != nil {
				t.Fatalf("Investigate: %v", err)
			}
			if len(model.reqs) != 0 {
				t.Fatalf("expected instant recall short-circuit (0 model calls), got %d", len(model.reqs))
			}
			if delivered == nil || !delivered.Recalled {
				t.Fatalf("expected recalled delivery, got %+v", delivered)
			}
			if delivered.RecalledEntry != "prod.md" {
				t.Errorf("RecalledEntry = %q, want prod.md", delivered.RecalledEntry)
			}
			if delivered.Environment != "production" {
				t.Errorf("delivered.Environment = %q, want production", delivered.Environment)
			}
		})
	}
}
