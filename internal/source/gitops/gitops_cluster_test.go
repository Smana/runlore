// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/source"
)

func collectOne(t *testing.T, src *Source, fe providers.FailureEvent) investigate.Request {
	t.Helper()
	ch := src.gp.(*fakeGP).ch
	out, err := src.Watch(context.Background())
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	ch <- fe
	close(ch)
	var got []investigate.Request
	for r := range out {
		got = append(got, r)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 request, got %d", len(got))
	}
	return got[0]
}

func TestGitOpsSourceStampsCluster(t *testing.T) {
	fe := providers.FailureEvent{
		Workload: providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
		Reason:   "SyncFailed",
		Message:  "apply failed",
		When:     time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC),
	}

	rA := collectOne(t, New(&fakeGP{ch: make(chan providers.FailureEvent, 1)}, "prod-a", "prod"), fe)
	rB := collectOne(t, New(&fakeGP{ch: make(chan providers.FailureEvent, 1)}, "prod-b", "prod"), fe)

	if rA.Cluster != "prod-a" || rA.Environment != "prod" {
		t.Errorf("rA cluster/env = (%q, %q), want (prod-a, prod)", rA.Cluster, rA.Environment)
	}
	if rB.Cluster != "prod-b" || rB.Environment != "prod" {
		t.Errorf("rB cluster/env = (%q, %q), want (prod-b, prod)", rB.Cluster, rB.Environment)
	}
	if rA.TriggerKey != "prod-a/apps/web:SyncFailed" {
		t.Errorf("rA TriggerKey = %q, want %q", rA.TriggerKey, "prod-a/apps/web:SyncFailed")
	}
	if rB.TriggerKey != "prod-b/apps/web:SyncFailed" {
		t.Errorf("rB TriggerKey = %q, want %q", rB.TriggerKey, "prod-b/apps/web:SyncFailed")
	}
	if rA.KnowledgeKey != "prod/apps/web:SyncFailed" || rB.KnowledgeKey != rA.KnowledgeKey {
		t.Errorf("KnowledgeKeys = (%q, %q), want both %q", rA.KnowledgeKey, rB.KnowledgeKey, "prod/apps/web:SyncFailed")
	}

	// H2: cluster-qualified synthetic fingerprints must be distinct across clusters.
	wantFPA := outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, rA.TriggerKey)
	wantFPB := outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, rB.TriggerKey)
	if rA.Fingerprint != wantFPA || len(rA.Fingerprints) != 1 || rA.Fingerprints[0] != wantFPA {
		t.Errorf("rA Fingerprint = %q (%v), want %q", rA.Fingerprint, rA.Fingerprints, wantFPA)
	}
	if rB.Fingerprint != wantFPB || len(rB.Fingerprints) != 1 || rB.Fingerprints[0] != wantFPB {
		t.Errorf("rB Fingerprint = %q (%v), want %q", rB.Fingerprint, rB.Fingerprints, wantFPB)
	}
	if rA.Fingerprint == rB.Fingerprint {
		t.Fatalf("prod-a and prod-b must not share GitOps Fingerprint %q", rA.Fingerprint)
	}

	// M11: empty workload ref must fall back to Cluster+"/"+Title, never "prod-a/:Reason".
	emptyRef := providers.FailureEvent{Reason: "ReconciliationFailed"}
	rEmpty := collectOne(t, New(&fakeGP{ch: make(chan providers.FailureEvent, 1)}, "prod-a", "prod"), emptyRef)
	wantTitle := "/ ReconciliationFailed"
	if rEmpty.TriggerKey != "prod-a/"+wantTitle {
		t.Errorf("empty-ref TriggerKey = %q, want %q", rEmpty.TriggerKey, "prod-a/"+wantTitle)
	}
	if rEmpty.KnowledgeKey != "prod/"+wantTitle {
		t.Errorf("empty-ref KnowledgeKey = %q, want %q", rEmpty.KnowledgeKey, "prod/"+wantTitle)
	}

	// Verify registered Build threads Deps.Cluster and Deps.Environment into New.
	var raw map[string]yaml.Node
	if err := yaml.Unmarshal([]byte("gitops:\n  enabled: true\n"), &raw); err != nil {
		t.Fatal(err)
	}
	var desc source.Descriptor
	for _, d := range source.Registered() {
		if d.Name == "gitops" {
			desc = d
			break
		}
	}
	if desc.Build == nil {
		t.Fatal("gitops source descriptor not registered")
	}
	built, err := desc.Build(source.Deps{
		GitOps:      &fakeGP{ch: make(chan providers.FailureEvent, 1)},
		Raw:         raw,
		Cluster:     "prod-a",
		Environment: "prod",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	rBuilt := collectOne(t, built.(*Source), fe)
	if rBuilt.Cluster != "prod-a" || rBuilt.Environment != "prod" || rBuilt.TriggerKey != rA.TriggerKey {
		t.Errorf("Build source emitted (%q, %q, %q), want (prod-a, prod, %q)",
			rBuilt.Cluster, rBuilt.Environment, rBuilt.TriggerKey, rA.TriggerKey)
	}
}

func TestGitOpsSourceSingleClusterUnchanged(t *testing.T) {
	fe := providers.FailureEvent{
		Workload: providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
		Reason:   "SyncFailed",
		Message:  "apply failed",
		When:     time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC),
	}

	got := collectOne(t, New(&fakeGP{ch: make(chan providers.FailureEvent, 1)}, "", ""), fe)
	want := investigate.FromFailureEvent(fe)

	if got.Cluster != "" || got.Environment != "" {
		t.Errorf("single-cluster mode stamped cluster/env = (%q, %q), want empty", got.Cluster, got.Environment)
	}
	if got.TriggerKey != want.TriggerKey {
		t.Errorf("TriggerKey = %q, want %q", got.TriggerKey, want.TriggerKey)
	}
	if got.KnowledgeKey != want.KnowledgeKey {
		t.Errorf("KnowledgeKey = %q, want %q", got.KnowledgeKey, want.KnowledgeKey)
	}
	if got.Fingerprint != want.Fingerprint {
		t.Errorf("Fingerprint = %q, want %q", got.Fingerprint, want.Fingerprint)
	}
	if len(got.Fingerprints) != 1 || got.Fingerprints[0] != want.Fingerprint {
		t.Errorf("Fingerprints = %v, want [%q]", got.Fingerprints, want.Fingerprint)
	}
}
