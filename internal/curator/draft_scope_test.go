// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

// scopedCatalog is a test catalog implementing ScoredSearcher, fingerprintFinder,
// and entryLister with explicit scoped entries.
type scopedCatalog struct {
	hits    []catalog.ScoredEntry
	entries []catalog.Entry
}

func (s scopedCatalog) SearchScored(string, int) ([]catalog.ScoredEntry, error) {
	return s.hits, nil
}

func (s scopedCatalog) Entries() []catalog.Entry {
	return s.entries
}

func (s scopedCatalog) FindFingerprint(fp string) (catalog.Entry, bool) {
	for _, e := range s.entries {
		if fp != "" && e.Fingerprint == fp {
			return e, true
		}
	}
	return catalog.Entry{}, false
}

func dedupScoreHistogram(t *testing.T, reader *sdkmetric.ManualReader) (count uint64, sum float64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name == "runlore_curation_dedup_score" {
				for _, dp := range md.Data.(metricdata.Histogram[float64]).DataPoints {
					count += dp.Count
					sum += dp.Sum
				}
			}
		}
	}
	return count, sum
}

func TestDraftScopesEnvironmentInMultiClusterMode(t *testing.T) {
	inv := goodFinding()
	inv.Environment = "production"
	inv.Cluster = "prod-eu-west"

	f := &fakeForge{}
	c := newCurator(f, fakeScored{})
	c.ScopeEnvironments = true

	ref, err := c.Curate(context.Background(), inv)
	if err != nil {
		t.Fatalf("Curate: %v", err)
	}
	if ref.URL == "" || f.openedPR == nil {
		t.Fatalf("expected PR to be opened, got ref=%q pr=%+v", ref.URL, f.openedPR)
	}
	if !slices.Equal(f.openedPR.Environments, []string{"production"}) {
		t.Errorf("Environments = %v, want [production]", f.openedPR.Environments)
	}
	if f.openedPR.Clusters != nil {
		t.Errorf("Clusters = %v, want nil (never auto-populated)", f.openedPR.Clusters)
	}
}

func TestDraftLeavesSingleClusterEntriesUnscoped(t *testing.T) {
	meta := okf.Meta{Timestamp: "2026-12-30T00:00:00Z"}

	invWithEnv := goodFinding()
	invWithEnv.Environment = "production"
	invWithEnv.Cluster = "prod-eu-west"

	fScoped := &fakeForge{}
	c := newCurator(fScoped, fakeScored{})
	c.ScopeEnvironments = false
	if _, err := c.Curate(context.Background(), invWithEnv); err != nil {
		t.Fatalf("Curate (single-cluster with env): %v", err)
	}
	if fScoped.openedPR == nil {
		t.Fatal("expected PR to be opened")
	}
	if fScoped.openedPR.Environments != nil {
		t.Errorf("Environments = %v, want nil", fScoped.openedPR.Environments)
	}
	if fScoped.openedPR.Clusters != nil {
		t.Errorf("Clusters = %v, want nil", fScoped.openedPR.Clusters)
	}

	invBare := goodFinding()
	fBare := &fakeForge{}
	if _, err := newCurator(fBare, fakeScored{}).Curate(context.Background(), invBare); err != nil {
		t.Fatalf("Curate (bare): %v", err)
	}
	if fBare.openedPR == nil {
		t.Fatal("expected bare PR to be opened")
	}

	got := okf.Render(*fScoped.openedPR, meta)
	want := okf.Render(*fBare.openedPR, meta)
	if got != want {
		t.Errorf("rendered markdown differs in single-cluster mode:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestDraftUnknownEnvironmentStaysUnscoped(t *testing.T) {
	inv := goodFinding()
	inv.Environment = ""
	inv.Cluster = "prod-eu-west"

	f := &fakeForge{}
	c := newCurator(f, fakeScored{})
	c.ScopeEnvironments = true

	if _, err := c.Curate(context.Background(), inv); err != nil {
		t.Fatalf("Curate: %v", err)
	}
	if f.openedPR == nil {
		t.Fatal("expected PR to be opened")
	}
	if f.openedPR.Environments != nil {
		t.Errorf("Environments = %v, want nil", f.openedPR.Environments)
	}
	if f.openedPR.Clusters != nil {
		t.Errorf("Clusters = %v, want nil", f.openedPR.Clusters)
	}
}

func TestCuratorDedupIgnoresOutOfScopeEntries(t *testing.T) {
	t.Run("bm25 ignores staging entry for production finding", func(t *testing.T) {
		m, reader := meteredInstruments(t)
		inv := goodFinding()
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"

		cat := scopedCatalog{
			hits: []catalog.ScoredEntry{{
				Entry: catalog.Entry{
					Path:         "incidents/staging-harbor.md",
					Title:        "HarborRegistryDown",
					Environments: []string{"staging"},
				},
				Score: 9.0,
			}},
		}
		f := &fakeForge{}
		c := newCurator(f, cat)
		c.Metrics = m
		c.ScopeEnvironments = true

		ref, err := c.Curate(context.Background(), inv)
		if err != nil {
			t.Fatalf("Curate: %v", err)
		}
		if ref.URL == "" || f.openedPR == nil {
			t.Fatalf("out-of-scope staging entry must not suppress production PR, got ref=%q pr=%+v", ref.URL, f.openedPR)
		}
		if !slices.Equal(f.openedPR.Environments, []string{"production"}) {
			t.Errorf("Environments = %v, want [production]", f.openedPR.Environments)
		}
		if count, _ := dedupScoreHistogram(t, reader); count != 0 {
			t.Errorf("CurationDedupScore recorded %d samples for out-of-scope hits, want 0", count)
		}
	})

	t.Run("bm25 evaluates highest in-scope hit and records its score", func(t *testing.T) {
		m, reader := meteredInstruments(t)
		inv := goodFinding()
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"

		cat := scopedCatalog{
			hits: []catalog.ScoredEntry{
				{
					Entry: catalog.Entry{
						Path:         "incidents/staging-harbor.md",
						Title:        "HarborRegistryDown (staging)",
						Environments: []string{"staging"},
					},
					Score: 9.0,
				},
				{
					Entry: catalog.Entry{
						Path:         "incidents/prod-other.md",
						Title:        "Unrelated prod incident",
						Environments: []string{"production"},
					},
					Score: 2.0,
				},
			},
		}
		f := &fakeForge{}
		c := newCurator(f, cat)
		c.Metrics = m
		c.ScopeEnvironments = true

		ref, err := c.Curate(context.Background(), inv)
		if err != nil {
			t.Fatalf("Curate: %v", err)
		}
		if ref.URL == "" || f.openedPR == nil {
			t.Fatalf("expected production PR when in-scope hit is below DupScore, got ref=%q pr=%+v", ref.URL, f.openedPR)
		}
		if count, sum := dedupScoreHistogram(t, reader); count != 1 || sum != 2.0 {
			t.Errorf("CurationDedupScore = (count=%d, sum=%v), want (1, 2.0)", count, sum)
		}
	})

	t.Run("bm25 deduplicates in-scope production entry", func(t *testing.T) {
		inv := goodFinding()
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"

		cat := scopedCatalog{
			hits: []catalog.ScoredEntry{{
				Entry: catalog.Entry{
					Path:         "incidents/prod-harbor.md",
					Title:        "HarborRegistryDown",
					Environments: []string{"production"},
				},
				Score: 9.0,
			}},
		}
		f := &fakeForge{}
		c := newCurator(f, cat)
		c.ScopeEnvironments = true

		ref, err := c.Curate(context.Background(), inv)
		if err != nil {
			t.Fatalf("Curate: %v", err)
		}
		if ref.URL != "" || f.openedPR != nil {
			t.Fatalf("in-scope production entry must suppress duplicate, got ref=%q pr=%+v", ref.URL, f.openedPR)
		}
	})

	t.Run("fingerprint dedup ignores staging entry for production finding", func(t *testing.T) {
		inv := goodFinding()
		inv.Resource = providers.Workload{Namespace: "apps", Name: "web"}
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"

		cat := scopedCatalog{
			entries: []catalog.Entry{{
				Path:         "incidents/staging-web.md",
				Title:        "HarborRegistryDown",
				Fingerprint:  DupFingerprint(inv),
				Environments: []string{"staging"},
			}},
		}
		f := &fakeForge{}
		conf := &recordingSink{}
		c := newCurator(f, cat)
		c.Confirmations = conf
		c.ScopeEnvironments = true

		ref, err := c.Curate(context.Background(), inv)
		if err != nil {
			t.Fatalf("Curate: %v", err)
		}
		if ref.URL == "" || f.openedPR == nil {
			t.Fatalf("out-of-scope fingerprint match must not suppress production PR, got ref=%q pr=%+v", ref.URL, f.openedPR)
		}
		if len(conf.calls) != 0 {
			t.Errorf("out-of-scope fingerprint match must not confirm staging entry, got %v", conf.calls)
		}
	})

	t.Run("fingerprint dedup finds production entry even when staging entry sorts first", func(t *testing.T) {
		inv := goodFinding()
		inv.Resource = providers.Workload{Namespace: "apps", Name: "web"}
		inv.TriggerKey = "trig-prod"
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"
		fp := DupFingerprint(inv)

		dir := t.TempDir()
		stagingMD := "---\ntype: Incident\ntitle: Staging Harbor\ndescription: staging desc\nresource: apps/web\nenvironments: [staging]\nfingerprint: " + fp + "\n---\n## Symptom\ns\n## Cause\nc\n## Resolution\nr\n"
		prodMD := "---\ntype: Incident\ntitle: Prod Harbor\ndescription: prod desc\nresource: apps/web\nenvironments: [production]\nfingerprint: " + fp + "\n---\n## Symptom\ns\n## Cause\nc\n## Resolution\nr\n"
		if err := os.WriteFile(filepath.Join(dir, "a-staging.md"), []byte(stagingMD), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "z-prod.md"), []byte(prodMD), 0o600); err != nil {
			t.Fatal(err)
		}
		realCat, err := catalog.New(dir)
		if err != nil {
			t.Fatalf("catalog.New: %v", err)
		}

		// Also verify the entryLister fallback path (without FindFingerprintInScope).
		listerCat := scopedCatalog{
			entries: []catalog.Entry{
				{
					Path:         "a-staging.md",
					Title:        "Staging Harbor",
					Fingerprint:  fp,
					Environments: []string{"staging"},
				},
				{
					Path:         "z-prod.md",
					Title:        "Prod Harbor",
					Fingerprint:  fp,
					Environments: []string{"production"},
				},
			},
		}

		for _, tc := range []struct {
			name string
			cat  catalog.ScoredSearcher
		}{
			{name: "real catalog (FindFingerprintInScope)", cat: realCat},
			{name: "entryLister fallback", cat: listerCat},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := &fakeForge{}
				conf := &recordingSink{}
				c := newCurator(f, tc.cat)
				c.Confirmations = conf
				c.ScopeEnvironments = true

				ref, err := c.Curate(context.Background(), inv)
				if err != nil {
					t.Fatalf("Curate: %v", err)
				}
				if ref.URL != "" || f.openedPR != nil {
					t.Fatalf("expected production fingerprint match to suppress PR, got ref=%q pr=%+v", ref.URL, f.openedPR)
				}
				if len(conf.calls) != 1 || !strings.HasPrefix(conf.calls[0], "z-prod.md|") {
					t.Fatalf("confirm calls = %v, want confirmation of z-prod.md", conf.calls)
				}
			})
		}
	})

	t.Run("by-cause mergedRecords ignores staging entry for production finding", func(t *testing.T) {
		inv := rotation()
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"

		stagingEntry := merged("incidents/staging-rotation.md")
		stagingEntry.Environments = []string{"staging"}
		stagingEntry.Fingerprint = DupFingerprint(inv)

		cmp := &fakeComparer{match: samecause.Match{ID: stagingEntry.Path, Confidence: 0.95}}
		f := &fakeForge{}
		c := newCurator(f, entryCatalog{stagingEntry})
		c.Comparer = cmp
		c.DedupSkipAbove = 0.85
		c.DedupAnnotateAbove = 0.5
		c.ScopeEnvironments = true

		ref, err := c.Curate(context.Background(), inv)
		if err != nil {
			t.Fatalf("Curate: %v", err)
		}
		if cmp.calls != 0 {
			t.Errorf("comparer was called %d times with out-of-scope candidates %+v, want 0", cmp.calls, cmp.cands)
		}
		if ref.URL == "" || f.openedPR == nil {
			t.Fatalf("staging merged entry must not suppress production PR, got ref=%q pr=%+v", ref.URL, f.openedPR)
		}
		if !slices.Equal(f.openedPR.Environments, []string{"production"}) {
			t.Errorf("Environments = %v, want [production]", f.openedPR.Environments)
		}
	})

	t.Run("by-cause mergedRecords offers only in-scope entries to comparer", func(t *testing.T) {
		inv := rotation()
		inv.Environment = "production"
		inv.Cluster = "prod-eu-west"

		stagingEntry := merged("incidents/staging-rotation.md")
		stagingEntry.Environments = []string{"staging"}

		prodEntry := merged("incidents/prod-rotation.md")
		prodEntry.Environments = []string{"production"}

		unscopedEntry := merged("incidents/global-rotation.md")

		cmp := &fakeComparer{match: samecause.Match{ID: prodEntry.Path, Confidence: 0.95}}
		f := &fakeForge{}
		c := newCurator(f, entryCatalog{stagingEntry, prodEntry, unscopedEntry})
		c.Comparer = cmp
		c.DedupSkipAbove = 0.85
		c.DedupAnnotateAbove = 0.5
		c.ScopeEnvironments = true

		ref, err := c.Curate(context.Background(), inv)
		if err != nil {
			t.Fatalf("Curate: %v", err)
		}
		if cmp.calls != 1 {
			t.Fatalf("comparer calls = %d, want 1", cmp.calls)
		}
		var gotIDs []string
		for _, cand := range cmp.cands {
			gotIDs = append(gotIDs, cand.ID)
		}
		if slices.Contains(gotIDs, stagingEntry.Path) {
			t.Errorf("staging entry leaked into comparer candidates: %v", gotIDs)
		}
		if !slices.Contains(gotIDs, prodEntry.Path) || !slices.Contains(gotIDs, unscopedEntry.Path) {
			t.Errorf("in-scope entries missing from comparer candidates: %v", gotIDs)
		}
		if ref.URL != "" || f.openedPR != nil {
			t.Fatalf("in-scope match must suppress PR, got ref=%q pr=%+v", ref.URL, f.openedPR)
		}
	})
}
