// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
)

func TestResolveCLIClusterExcludesKubeContext(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{Name: "prod-a", Environment: "prod", Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
			},
		},
	}

	_, err := resolveCLICluster(cfg, "prod-a", "x")
	if err == nil {
		t.Fatal("resolveCLICluster() = nil error, want conflict error")
	}
	const want = "--cluster and --kube-context cannot be combined"
	if err.Error() != want {
		t.Fatalf("resolveCLICluster() error = %q, want %q", err.Error(), want)
	}
}

func TestResolveCLIClusterUnknownListsNames(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{Name: "prod-a", Environment: "prod", Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
				{Name: "prod-b", Environment: "prod", Auth: config.ClusterAuth{Type: config.ClusterAuthKubeconfig}},
			},
		},
	}

	_, err := resolveCLICluster(cfg, "zzz", "")
	if err == nil {
		t.Fatal("resolveCLICluster() = nil error, want unknown cluster error")
	}
	const want = `cluster "zzz" is not in clusters.registry (registered: prod-a, prod-b)`
	if err.Error() != want {
		t.Fatalf("resolveCLICluster() error = %q, want %q", err.Error(), want)
	}
}

func TestResolveCLIClusterWithoutRegistry(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		cfg  *config.Config
	}{
		{name: "nil config", cfg: nil},
		{name: "empty registry", cfg: &config.Config{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := resolveCLICluster(tc.cfg, "prod-a", "")
			if err == nil {
				t.Fatal("resolveCLICluster() = nil error, want missing registry error")
			}
			const want = "--cluster needs a clusters.registry in the config"
			if err.Error() != want {
				t.Fatalf("resolveCLICluster() error = %q, want %q", err.Error(), want)
			}
		})
	}
}

func TestResolveCLIClusterFound(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Clusters: config.Clusters{
			Registry: []config.ClusterEntry{
				{Name: "prod-a", Environment: "production", Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
				{Name: "staging", Environment: "staging", Auth: config.ClusterAuth{Type: config.ClusterAuthKubeconfig}},
			},
		},
	}

	got, err := resolveCLICluster(cfg, "staging", "")
	if err != nil {
		t.Fatalf("resolveCLICluster() unexpected error: %v", err)
	}
	if got.Name != "staging" || got.Environment != "staging" {
		t.Fatalf("resolveCLICluster() = %+v, want staging", got)
	}
}

func TestRenderClustersTable(t *testing.T) {
	t.Parallel()

	entries := []config.ClusterEntry{
		{Name: "prod-a", Environment: "production", Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
		{Name: "prod-b", Environment: "production", Auth: config.ClusterAuth{Type: config.ClusterAuthEKS}},
		{Name: "staging", Environment: "staging", Auth: config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile}},
	}
	rows := []clusters.ProbeResult{
		{
			Cluster:   "prod-a",
			Reachable: true,
			Version:   "v1.35.0",
		},
		{
			Cluster:   "prod-b",
			Reachable: true,
			Version:   "v1.35.0",
			Missing: []clusters.Permission{
				{Verb: "get", Resource: "pods", Subresource: "log", Namespace: "flux-system"},
			},
		},
		{
			Cluster:   "staging",
			Reachable: false,
			Err:       errors.New("dial tcp 10.0.0.1:6443: i/o timeout"),
		},
	}

	var buf bytes.Buffer
	if err := renderClusters(&buf, rows, entries, false); err != nil {
		t.Fatalf("renderClusters(table): %v", err)
	}

	got := buf.String()
	want := strings.Join([]string{
		"CLUSTER  ENVIRONMENT  AUTH               REACHABLE                                 MISSING",
		"prod-a   production   in_cluster         yes                                       -",
		"prod-b   production   eks                yes                                       get pods/log in flux-system",
		"staging  staging      bearer_token_file  no (dial tcp 10.0.0.1:6443: i/o timeout)  -",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("table output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderClustersJSON(t *testing.T) {
	t.Parallel()

	entries := []config.ClusterEntry{
		{Name: "prod-a", Environment: "production", Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
		{Name: "prod-b", Environment: "production", Auth: config.ClusterAuth{Type: config.ClusterAuthEKS}},
		{Name: "staging", Environment: "staging", Auth: config.ClusterAuth{Type: config.ClusterAuthKubeconfig}},
	}
	rows := []clusters.ProbeResult{
		{
			Cluster:   "prod-a",
			Reachable: true,
			Version:   "v1.35.0",
		},
		{
			Cluster:   "prod-b",
			Reachable: true,
			Version:   "v1.34.2",
			Missing: []clusters.Permission{
				{Verb: "get", Resource: "pods", Subresource: "log", Namespace: "flux-system"},
			},
		},
		{
			Cluster:   "staging",
			Reachable: false,
			Err:       errors.New("unauthorized"),
		},
	}

	var buf bytes.Buffer
	if err := renderClusters(&buf, rows, entries, true); err != nil {
		t.Fatalf("renderClusters(json): %v", err)
	}

	var raw []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}
	if len(raw) != 3 {
		t.Fatalf("len(raw) = %d, want 3", len(raw))
	}

	// Row 0: reachable, no missing permissions, error omitted.
	if raw[0]["cluster"] != "prod-a" || raw[0]["environment"] != "production" || raw[0]["auth"] != "in_cluster" || raw[0]["reachable"] != true || raw[0]["version"] != "v1.35.0" {
		t.Errorf("row[0] = %#v", raw[0])
	}
	if _, hasErr := raw[0]["error"]; hasErr {
		t.Errorf("row[0] should omit error when nil, got %#v", raw[0]["error"])
	}
	missing0, ok := raw[0]["missing"].([]any)
	if !ok || len(missing0) != 0 {
		t.Errorf("row[0].missing = %#v, want empty JSON array", raw[0]["missing"])
	}

	// Row 1: reachable, missing one permission, error omitted.
	if raw[1]["cluster"] != "prod-b" || raw[1]["auth"] != "eks" || raw[1]["reachable"] != true || raw[1]["version"] != "v1.34.2" {
		t.Errorf("row[1] = %#v", raw[1])
	}
	missing1, ok := raw[1]["missing"].([]any)
	if !ok || len(missing1) != 1 || missing1[0] != "get pods/log in flux-system" {
		t.Errorf("row[1].missing = %#v, want [get pods/log in flux-system]", raw[1]["missing"])
	}

	// Row 2: unreachable, error populated.
	if raw[2]["cluster"] != "staging" || raw[2]["reachable"] != false || raw[2]["error"] != "unauthorized" {
		t.Errorf("row[2] = %#v", raw[2])
	}
}

func TestClustersExitError(t *testing.T) {
	t.Parallel()

	healthy := []clusters.ProbeResult{{Cluster: "a", Reachable: true}}
	missing := []clusters.ProbeResult{{
		Cluster:   "a",
		Reachable: true,
		Missing:   []clusters.Permission{{Verb: "list", Resource: "pods"}},
	}}
	unreachable := []clusters.ProbeResult{{Cluster: "a", Reachable: false, Err: errors.New("boom")}}

	if err := clustersExitError(healthy, true); err != nil {
		t.Errorf("healthy with --exit-code = %v, want nil", err)
	}
	if err := clustersExitError(missing, false); err != nil {
		t.Errorf("missing without --exit-code = %v, want nil", err)
	}
	if err := clustersExitError(missing, true); !errors.Is(err, ErrClustersUnhealthy) {
		t.Errorf("missing with --exit-code = %v, want ErrClustersUnhealthy", err)
	}
	if err := clustersExitError(unreachable, true); !errors.Is(err, ErrClustersUnhealthy) {
		t.Errorf("unreachable with --exit-code = %v, want ErrClustersUnhealthy", err)
	}
}

func TestNewRoleCacheIfNeededSkipsWhenNoAWSRoleNeeded(t *testing.T) {
	t.Parallel()

	entries := []config.ClusterEntry{
		{Name: "local", Environment: "prod", Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
		{Name: "remote", Environment: "staging", Auth: config.ClusterAuth{Type: config.ClusterAuthKubeconfig}},
	}
	rc, err := newRoleCacheIfNeeded(context.Background(), entries, config.Cloud{})
	if err != nil {
		t.Fatalf("newRoleCacheIfNeeded() unexpected error: %v", err)
	}
	if rc != nil {
		t.Fatalf("newRoleCacheIfNeeded() = %v, want nil when no entry needs AWS role assumption", rc)
	}
}

func TestStatusSuggestionsIncludeClusterFlag(t *testing.T) {
	t.Parallel()

	report := StatusReport{
		GitOpsFailures: []StatusGitOps{
			{Engine: "flux", Kind: "Kustomization", Namespace: "flux-system", Name: "checkout"},
		},
		UnhealthyPods: []StatusPod{
			{Namespace: "apps", Name: "checkout-api-1"},
		},
	}

	gotClusterOnly := buildStatusSuggestions(report, "prod-eu", "")
	wantClusterOnly := []string{
		"lore investigate Kustomization/flux-system/checkout --cluster prod-eu",
		"lore investigate Pod/apps/checkout-api-1 --cluster prod-eu",
	}
	if strings.Join(gotClusterOnly, "\n") != strings.Join(wantClusterOnly, "\n") {
		t.Errorf("cluster-only suggestions:\ngot:  %v\nwant: %v", gotClusterOnly, wantClusterOnly)
	}

	gotClusterAndConfig := buildStatusSuggestions(report, "prod-eu", "/etc/runlore/prod.yaml")
	wantClusterAndConfig := []string{
		"lore investigate Kustomization/flux-system/checkout --cluster prod-eu --config /etc/runlore/prod.yaml",
		"lore investigate Pod/apps/checkout-api-1 --cluster prod-eu --config /etc/runlore/prod.yaml",
	}
	if strings.Join(gotClusterAndConfig, "\n") != strings.Join(wantClusterAndConfig, "\n") {
		t.Errorf("cluster+config suggestions:\ngot:  %v\nwant: %v", gotClusterAndConfig, wantClusterAndConfig)
	}
}

func TestRunStatusClusterValidation(t *testing.T) {
	t.Parallel()

	t.Run("cluster and kube-context conflict", func(t *testing.T) {
		t.Parallel()
		err := RunStatus([]string{"--cluster", "prod-a", "--kube-context", "ctx"})
		if err == nil {
			t.Fatal("RunStatus() = nil error, want conflict error")
		}
		if err.Error() != "--cluster and --kube-context cannot be combined" {
			t.Fatalf("RunStatus() error = %q", err.Error())
		}
	})

	t.Run("explicit missing config errors", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")
		err := RunStatus([]string{"--config", missing})
		if err == nil {
			t.Fatal("RunStatus(--config missing) = nil error, want error")
		}
	})
}

func TestParseInvestigateArgsClusterFlag(t *testing.T) {
	t.Parallel()

	opts, err := parseInvestigateArgs([]string{"apps/checkout-api", "--cluster", "prod-eu"})
	if err != nil {
		t.Fatalf("parseInvestigateArgs: %v", err)
	}
	if opts.cluster != "prod-eu" {
		t.Errorf("opts.cluster = %q, want %q", opts.cluster, "prod-eu")
	}
}
