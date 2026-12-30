// SPDX-License-Identifier: Apache-2.0

package source

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

func testClusters() config.Clusters {
	return config.Clusters{
		ClusterLabels: []string{"target_cluster", "cluster"},
		Registry: []config.ClusterEntry{
			{Name: "prod-a", Environment: "prod"},
			{Name: "prod-b", Environment: "prod"},
			{Name: "staging-a", Environment: "staging"},
		},
	}
}

func meteredSourceMetrics(t *testing.T) (*telemetry.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(noop.NewMeterProvider()) })
	return telemetry.NewMetrics(), reader
}

func unroutedCounter(t *testing.T, reader *sdkmetric.ManualReader, reason string, reported bool) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	want := attribute.NewSet(
		attribute.String("reason", reason),
		attribute.Bool("reported", reported),
	)
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name != "runlore_alerts_unrouted_total" {
				continue
			}
			for _, dp := range md.Data.(metricdata.Sum[int64]).DataPoints {
				if dp.Attributes.Equals(&want) {
					total += dp.Value
				}
			}
		}
	}
	return total
}

func TestPipelineRoutesAndOverridesEnvironment(t *testing.T) {
	enq := &capEnq{}
	cfg := matchAllCfg()
	// Require environment=prod so admission only succeeds if registry env wins
	// over the alert's "staging" env label BEFORE admit runs.
	cfg.Triggers.Incidents.Match.Environment = []string{"prod"}

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	p := NewPipeline(cfg, enq, nil, log).WithClusters(testClusters())
	p.Ingest(context.Background(), MatchGated, DecodeResult{
		Requests: []investigate.Request{{
			Source:      investigate.SourceAlert,
			Title:       "HighMem",
			Severity:    "critical",
			Environment: "staging",
			Workload:    providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
			Labels:      map[string]string{"cluster": "prod-a", "environment": "staging"},
			Fingerprint: "fp-env-override",
		}},
	})

	if len(enq.reqs) != 1 {
		t.Fatalf("want 1 enqueued request, got %d", len(enq.reqs))
	}
	got := enq.reqs[0]
	if got.Cluster != "prod-a" {
		t.Errorf("Cluster = %q, want %q", got.Cluster, "prod-a")
	}
	if got.Environment != "prod" {
		t.Errorf("Environment = %q, want %q (registry env must win)", got.Environment, "prod")
	}
	if got.Labels["environment"] != "staging" {
		t.Errorf("Labels[environment] = %q, want %q (raw alert label must be preserved)", got.Labels["environment"], "staging")
	}
	if !strings.Contains(logBuf.String(), "overriding alert environment") {
		t.Errorf("expected debug log for environment override, got %q", logBuf.String())
	}
}

func TestPipelineKeysTwoClustersApart(t *testing.T) {
	enq := &capEnq{}
	cfg := matchAllCfg()
	p := NewPipeline(cfg, enq, nil, nil).WithClusters(testClusters())

	// Centrally evaluated Prometheus stamps cluster=central on both alerts and
	// identifies the real cluster via target_cluster (first in ClusterLabels).
	// Omit Fingerprint to also exercise cluster-qualified dedupKey separation.
	p.Ingest(context.Background(), MatchGated, DecodeResult{
		Requests: []investigate.Request{
			{
				Source:   investigate.SourceAlert,
				Title:    "HighMem",
				Severity: "critical",
				Workload: providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
				Labels:   map[string]string{"cluster": "central", "target_cluster": "prod-a"},
			},
			{
				Source:   investigate.SourceAlert,
				Title:    "HighMem",
				Severity: "critical",
				Workload: providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
				Labels:   map[string]string{"cluster": "central", "target_cluster": "prod-b"},
			},
		},
	})

	if len(enq.reqs) != 2 {
		t.Fatalf("want 2 enqueued requests (prod-a and prod-b kept apart), got %d", len(enq.reqs))
	}
	a, b := enq.reqs[0], enq.reqs[1]
	if a.Cluster != "prod-a" || b.Cluster != "prod-b" {
		t.Fatalf("clusters = (%q, %q), want (prod-a, prod-b)", a.Cluster, b.Cluster)
	}
	if a.TriggerKey == b.TriggerKey {
		t.Errorf("TriggerKeys collided across clusters: both %q", a.TriggerKey)
	}
	if a.TriggerKey != "highmem|apps|deployment|web|prod-a" {
		t.Errorf("prod-a TriggerKey = %q, want %q", a.TriggerKey, "highmem|apps|deployment|web|prod-a")
	}
	if b.TriggerKey != "highmem|apps|deployment|web|prod-b" {
		t.Errorf("prod-b TriggerKey = %q, want %q", b.TriggerKey, "highmem|apps|deployment|web|prod-b")
	}
	if a.KnowledgeKey != b.KnowledgeKey {
		t.Errorf("KnowledgeKeys should match in same env: %q vs %q", a.KnowledgeKey, b.KnowledgeKey)
	}
	if a.KnowledgeKey != "highmem|apps|deployment|web|prod" {
		t.Errorf("KnowledgeKey = %q, want %q", a.KnowledgeKey, "highmem|apps|deployment|web|prod")
	}
}

func TestPipelineReportsUnroutableThatWouldMatch(t *testing.T) {
	metrics, reader := meteredSourceMetrics(t)
	enq := &capEnq{}
	cfg := matchAllCfg()
	cfg.Triggers.Incidents.Match.Severity = []string{"critical"}

	type unroutedCall struct {
		req investigate.Request
		why investigate.GiveUp
	}
	var calls []unroutedCall
	p := NewPipeline(cfg, enq, nil, nil).
		WithMetrics(metrics).
		WithClusters(testClusters()).
		WithUnrouted(func(r investigate.Request, why investigate.GiveUp) {
			calls = append(calls, unroutedCall{req: r, why: why})
		})

	req := investigate.Request{
		Source:      investigate.SourceAlert,
		Title:       "PodCrash",
		Severity:    "critical",
		Labels:      map[string]string{"cluster": "unknown-cluster"},
		Fingerprint: "fp-unknown-1",
	}

	// Ingest twice with the same fingerprint: repeat must still reach unrouted
	// and MUST NOT be swallowed by dedup.
	p.Ingest(context.Background(), MatchGated, DecodeResult{Requests: []investigate.Request{req}})
	p.Ingest(context.Background(), MatchGated, DecodeResult{Requests: []investigate.Request{req}})

	if len(enq.reqs) != 0 {
		t.Fatalf("unroutable alert must never enqueue, got %d", len(enq.reqs))
	}
	if len(calls) != 2 {
		t.Fatalf("want 2 unrouted calls (not swallowed by dedup), got %d", len(calls))
	}
	for i, c := range calls {
		if c.why != investigate.GaveUpClusterNotConfigured {
			t.Errorf("call[%d] why = %q, want %q", i, c.why, investigate.GaveUpClusterNotConfigured)
		}
		if c.req.Title != "PodCrash" {
			t.Errorf("call[%d] title = %q, want %q", i, c.req.Title, "PodCrash")
		}
	}
	if got := unroutedCounter(t, reader, "not_configured", true); got != 2 {
		t.Errorf("runlore_alerts_unrouted_total{reason=not_configured,reported=true} = %d, want 2", got)
	}
	if got := unroutedCounter(t, reader, "not_configured", false); got != 0 {
		t.Errorf("runlore_alerts_unrouted_total{reason=not_configured,reported=false} = %d, want 0", got)
	}
}

func TestPipelineDropsUnroutableThatWouldNot(t *testing.T) {
	metrics, reader := meteredSourceMetrics(t)
	enq := &capEnq{}
	cfg := matchAllCfg()
	cfg.Triggers.Incidents.Match.Severity = []string{"critical"}
	cfg.Triggers.Incidents.Ignore.AlertNames = []string{"NoisyAlert"}

	unroutedCalled := 0
	p := NewPipeline(cfg, enq, nil, nil).
		WithMetrics(metrics).
		WithClusters(testClusters()).
		WithUnrouted(func(_ investigate.Request, _ investigate.GiveUp) {
			unroutedCalled++
		})

	p.Ingest(context.Background(), MatchGated, DecodeResult{
		Requests: []investigate.Request{
			{
				Source:      investigate.SourceAlert,
				Title:       "DiskWarn",
				Severity:    "warning", // does not match severity=critical
				Labels:      map[string]string{"cluster": "unknown-cluster"},
				Fingerprint: "fp-warn",
			},
			{
				Source:      investigate.SourceAlert,
				Title:       "NoisyAlert", // ignored by policy
				Severity:    "critical",
				Labels:      map[string]string{"cluster": "unknown-cluster"},
				Fingerprint: "fp-ignored",
			},
		},
	})

	if len(enq.reqs) != 0 {
		t.Fatalf("unroutable alerts must never enqueue, got %d", len(enq.reqs))
	}
	if unroutedCalled != 0 {
		t.Fatalf("unrouted callback must not fire when policy skips, got %d calls", unroutedCalled)
	}
	if got := unroutedCounter(t, reader, "not_configured", false); got != 2 {
		t.Errorf("runlore_alerts_unrouted_total{reason=not_configured,reported=false} = %d, want 2", got)
	}
	if got := unroutedCounter(t, reader, "not_configured", true); got != 0 {
		t.Errorf("runlore_alerts_unrouted_total{reason=not_configured,reported=true} = %d, want 0", got)
	}
}

func TestPipelineNoLabel(t *testing.T) {
	metrics, reader := meteredSourceMetrics(t)
	enq := &capEnq{}
	cfg := matchAllCfg()
	cfg.Triggers.Incidents.Match.Severity = []string{"critical"}

	var gotWhy []investigate.GiveUp
	p := NewPipeline(cfg, enq, nil, nil).
		WithMetrics(metrics).
		WithClusters(testClusters()).
		WithUnrouted(func(_ investigate.Request, why investigate.GiveUp) {
			gotWhy = append(gotWhy, why)
		})

	p.Ingest(context.Background(), MatchGated, DecodeResult{
		Requests: []investigate.Request{
			{
				Source:      investigate.SourceAlert,
				Title:       "NoClusterCrit",
				Severity:    "critical",
				Labels:      map[string]string{"namespace": "apps"},
				Fingerprint: "fp-nolbl-crit",
			},
			{
				Source:      investigate.SourceAlert,
				Title:       "BlankClusterWarn",
				Severity:    "warning",
				Labels:      map[string]string{"cluster": "   "},
				Fingerprint: "fp-nolbl-warn",
			},
		},
	})

	if len(enq.reqs) != 0 {
		t.Fatalf("alerts with no cluster label must never enqueue, got %d", len(enq.reqs))
	}
	if len(gotWhy) != 1 || gotWhy[0] != investigate.GaveUpNoClusterLabel {
		t.Fatalf("unrouted reasons = %v, want [%q]", gotWhy, investigate.GaveUpNoClusterLabel)
	}
	if got := unroutedCounter(t, reader, "no_label", true); got != 1 {
		t.Errorf("runlore_alerts_unrouted_total{reason=no_label,reported=true} = %d, want 1", got)
	}
	if got := unroutedCounter(t, reader, "no_label", false); got != 1 {
		t.Errorf("runlore_alerts_unrouted_total{reason=no_label,reported=false} = %d, want 1", got)
	}
}

func TestPipelineSingleClusterUnchanged(t *testing.T) {
	enq := &capEnq{}
	unroutedCalled := 0
	p := NewPipeline(matchAllCfg(), enq, nil, nil).
		WithClusters(config.Clusters{}).
		WithUnrouted(func(_ investigate.Request, _ investigate.GiveUp) {
			unroutedCalled++
		})

	req := investigate.Request{
		Source:      investigate.SourceAlert,
		Title:       "HighMem",
		Severity:    "critical",
		Environment: "prod",
		Workload:    providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
		TriggerKey:  "highmem|apps|deployment|web|",
		Fingerprint: "fp-single",
	}
	p.Ingest(context.Background(), MatchGated, DecodeResult{Requests: []investigate.Request{req}})

	if unroutedCalled != 0 {
		t.Fatalf("single-cluster mode must never call unrouted, got %d", unroutedCalled)
	}
	if len(enq.reqs) != 1 {
		t.Fatalf("want 1 enqueued request, got %d", len(enq.reqs))
	}
	got := enq.reqs[0]
	if got.Cluster != "" {
		t.Errorf("Cluster = %q, want empty in single-cluster mode", got.Cluster)
	}
	if got.TriggerKey != "highmem|apps|deployment|web|" {
		t.Errorf("TriggerKey = %q, want unchanged", got.TriggerKey)
	}
	if got.KnowledgeKey != got.TriggerKey {
		t.Errorf("KnowledgeKey = %q, want equal to TriggerKey %q", got.KnowledgeKey, got.TriggerKey)
	}

	// dedupKey without fingerprint stays byte-identical when Cluster is empty,
	// and prefixes Cluster+"/" when Cluster is set.
	noFP := investigate.Request{
		Source:      investigate.SourceAlert,
		Environment: "prod",
		Workload:    providers.Workload{Namespace: "apps", Name: "web"},
		Title:       "HighMem",
	}
	if gotKey, wantKey := dedupKey(noFP), "alert/prod/apps/web/HighMem"; gotKey != wantKey {
		t.Errorf("dedupKey(single) = %q, want %q", gotKey, wantKey)
	}
	noFP.Cluster = "prod-a"
	if gotKey, wantKey := dedupKey(noFP), "prod-a/alert/prod/apps/web/HighMem"; gotKey != wantKey {
		t.Errorf("dedupKey(multi) = %q, want %q", gotKey, wantKey)
	}
}

func TestResolvedTriggerKey(t *testing.T) {
	t.Run("single cluster returns TriggerKey unchanged", func(t *testing.T) {
		p := NewPipeline(matchAllCfg(), &capEnq{}, nil, nil)
		req := investigate.Request{
			Source:     investigate.SourceAlert,
			Title:      "HighMem",
			TriggerKey: "highmem|apps|deployment|web|c1",
		}
		if got := p.ResolvedTriggerKey(req); got != req.TriggerKey {
			t.Fatalf("ResolvedTriggerKey = %q, want %q", got, req.TriggerKey)
		}
	})

	t.Run("multi cluster resolves cluster-qualified TriggerKey", func(t *testing.T) {
		p := NewPipeline(matchAllCfg(), &capEnq{}, nil, nil).WithClusters(testClusters())
		req := investigate.Request{
			Source:     investigate.SourceAlert,
			Title:      "HighMem",
			Workload:   providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
			Labels:     map[string]string{"cluster": "central", "target_cluster": "prod-a"},
			TriggerKey: "highmem|apps|deployment|web|central",
			At:         time.Now(),
		}
		if got, want := p.ResolvedTriggerKey(req), "highmem|apps|deployment|web|prod-a"; got != want {
			t.Fatalf("ResolvedTriggerKey = %q, want %q", got, want)
		}
		// Must not mutate the caller's copy.
		if req.Cluster != "" || req.TriggerKey != "highmem|apps|deployment|web|central" {
			t.Fatalf("caller request was mutated: %+v", req)
		}
	})

	t.Run("multi cluster unroutable returns empty string", func(t *testing.T) {
		p := NewPipeline(matchAllCfg(), &capEnq{}, nil, nil).WithClusters(testClusters())
		cases := []struct {
			name   string
			labels map[string]string
		}{
			{"no label", map[string]string{"namespace": "apps"}},
			{"not configured", map[string]string{"cluster": "unknown"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := investigate.Request{
					Source:     investigate.SourceAlert,
					Title:      "HighMem",
					Labels:     tc.labels,
					TriggerKey: "stale",
				}
				if got := p.ResolvedTriggerKey(req); got != "" {
					t.Fatalf("ResolvedTriggerKey = %q, want empty", got)
				}
			})
		}
	})

	t.Run("RouteKeys handles GitOps with and without workload ref", func(t *testing.T) {
		withRef := investigate.Request{
			Source:      investigate.SourceGitOpsFailure,
			Title:       "Kustomization/web SyncFailed",
			Workload:    providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
			Reason:      "SyncFailed",
			Cluster:     "prod-a",
			Environment: "prod",
		}
		RouteKeys(&withRef)
		if withRef.TriggerKey != "prod-a/apps/web:SyncFailed" {
			t.Errorf("withRef TriggerKey = %q, want %q", withRef.TriggerKey, "prod-a/apps/web:SyncFailed")
		}
		if withRef.KnowledgeKey != "prod/apps/web:SyncFailed" {
			t.Errorf("withRef KnowledgeKey = %q, want %q", withRef.KnowledgeKey, "prod/apps/web:SyncFailed")
		}
		wantFP := outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, withRef.TriggerKey)
		if withRef.Fingerprint != wantFP || len(withRef.Fingerprints) != 1 || withRef.Fingerprints[0] != wantFP {
			t.Errorf("withRef Fingerprint = %q (%v), want %q", withRef.Fingerprint, withRef.Fingerprints, wantFP)
		}

		noRef := investigate.Request{
			Source:      investigate.SourceGitOpsFailure,
			Title:       "SyncFailed",
			Reason:      "SyncFailed",
			Cluster:     "prod-a",
			Environment: "prod",
		}
		RouteKeys(&noRef)
		if noRef.TriggerKey != "prod-a/SyncFailed" {
			t.Errorf("noRef TriggerKey = %q, want %q", noRef.TriggerKey, "prod-a/SyncFailed")
		}
		if noRef.KnowledgeKey != "prod/SyncFailed" {
			t.Errorf("noRef KnowledgeKey = %q, want %q", noRef.KnowledgeKey, "prod/SyncFailed")
		}
		wantNoRefFP := outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, noRef.TriggerKey)
		if noRef.Fingerprint != wantNoRefFP || len(noRef.Fingerprints) != 1 || noRef.Fingerprints[0] != wantNoRefFP {
			t.Errorf("noRef Fingerprint = %q (%v), want %q", noRef.Fingerprint, noRef.Fingerprints, wantNoRefFP)
		}
	})
}
