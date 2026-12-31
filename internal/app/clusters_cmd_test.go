// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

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

func TestClusterProbeLogNamespaces(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		global []string
		entry  []string
		engine string
		want   []string
	}{
		{
			name:   "entry overrides global",
			global: []string{"flux-system"},
			entry:  []string{"payments", "orders"},
			engine: "flux",
			want:   []string{"payments", "orders"},
		},
		{
			name:   "entry explicit empty disables despite global",
			global: []string{"flux-system"},
			entry:  []string{},
			engine: "flux",
			want:   nil,
		},
		{
			name:   "entry nil inherits global populated",
			global: []string{"flux-system"},
			entry:  nil,
			engine: "flux",
			want:   []string{"flux-system"},
		},
		{
			name:   "entry nil inherits global explicit empty (flux)",
			global: []string{},
			entry:  nil,
			engine: "flux",
			want:   nil,
		},
		{
			name:   "entry nil inherits global explicit empty (argocd)",
			global: []string{},
			entry:  nil,
			engine: "argocd",
			want:   nil,
		},
		{
			name:   "entry nil and global nil falls back to flux default",
			global: nil,
			entry:  nil,
			engine: "flux",
			want:   []string{"flux-system"},
		},
		{
			name:   "entry nil and global nil falls back to argocd default",
			global: nil,
			entry:  nil,
			engine: "argocd",
			want:   []string{"argocd"},
		},
		{
			name:   "entry explicit empty disables even when global nil",
			global: nil,
			entry:  []string{},
			engine: "argocd",
			want:   nil,
		},
		{
			name:   "entry populated overrides global explicit empty",
			global: []string{},
			entry:  []string{"payments"},
			engine: "flux",
			want:   []string{"payments"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Investigation: config.Investigation{
					PodLogNamespaces: tc.global,
				},
			}
			entry := config.ClusterEntry{
				PodLogNamespaces: tc.entry,
			}
			got := clusterProbeLogNamespaces(cfg, entry, tc.engine)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("clusterProbeLogNamespaces(global=%#v, entry=%#v, engine=%q) = %#v, want %#v",
					tc.global, tc.entry, tc.engine, got, tc.want)
			}
			if tc.want == nil && got != nil {
				t.Fatalf("clusterProbeLogNamespaces() = %#v (non-nil), want nil", got)
			}
		})
	}
}

func TestRunClustersPerClusterPodLogProbing(t *testing.T) {
	t.Parallel()

	// Hub: allows pods/log ONLY in flux-system.
	hubSrv, hubProbed := newSSARTestServer(t, map[string]bool{"flux-system": true})
	// Spoke A: allows pods/log ONLY in payments (explicitly denies flux-system!).
	spokeASrv, spokeAProbed := newSSARTestServer(t, map[string]bool{"payments": true})
	// Spoke B: denies ALL pods/log requests.
	spokeBSrv, spokeBProbed := newSSARTestServer(t, map[string]bool{})

	tmpDir := t.TempDir()
	writeCA := func(name, pemData string) string {
		p := filepath.Join(tmpDir, name+"-ca.crt")
		if err := os.WriteFile(p, []byte(pemData), 0o600); err != nil {
			t.Fatalf("write ca %s: %v", name, err)
		}
		return p
	}
	spokeACA := writeCA("spoke-a", tlsServerCertPEM(spokeASrv))
	spokeBCA := writeCA("spoke-b", tlsServerCertPEM(spokeBSrv))
	spokeATok := writeTokenFile(t, "tok-a")
	spokeBTok := writeTokenFile(t, "tok-b")

	cfgYAML := fmt.Sprintf(`investigation:
  pod_log_namespaces:
    - flux-system
clusters:
  registry:
    - name: hub
      environment: production
      auth:
        type: in_cluster
    - name: spoke-a
      environment: production
      server: %q
      ca_file: %q
      auth:
        type: bearer_token_file
        token_file: %q
      pod_log_namespaces:
        - payments
    - name: spoke-b
      environment: staging
      server: %q
      ca_file: %q
      auth:
        type: bearer_token_file
        token_file: %q
      pod_log_namespaces: []
`, spokeASrv.URL, spokeACA, spokeATok, spokeBSrv.URL, spokeBCA, spokeBTok)

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	sources := clusters.Sources{
		InCluster: func() (*rest.Config, error) {
			return &rest.Config{
				Host:            hubSrv.URL,
				TLSClientConfig: rest.TLSClientConfig{CAData: []byte(tlsServerCertPEM(hubSrv))},
			}, nil
		},
	}

	var out bytes.Buffer
	err := runClustersWith([]string{"--config", cfgPath, "--json", "--exit-code"}, sources, &out)
	if err != nil {
		t.Fatalf("runClustersWith() unexpected error: %v\noutput:\n%s", err, out.String())
	}

	var rows []clusterProbeRowJSON
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
		t.Fatalf("unmarshal JSON output: %v\n%s", err, out.String())
	}
	if len(rows) != 3 {
		t.Fatalf("len(rows) = %d, want 3", len(rows))
	}
	for _, r := range rows {
		if !r.Reachable {
			t.Errorf("cluster %q: Reachable = false (err=%q), want true", r.Cluster, r.Error)
		}
		if len(r.Missing) != 0 {
			t.Errorf("cluster %q: Missing = %v, want empty", r.Cluster, r.Missing)
		}
	}

	if got := hubProbed(); !slices.Equal(got, []string{"flux-system"}) {
		t.Errorf("hub SSAR pods/log namespaces = %v, want [flux-system]", got)
	}
	if got := spokeAProbed(); !slices.Equal(got, []string{"payments"}) {
		t.Errorf("spoke-a SSAR pods/log namespaces = %v, want [payments]", got)
	}
	if got := spokeBProbed(); len(got) != 0 {
		t.Errorf("spoke-b SSAR pods/log namespaces = %v, want none", got)
	}
}
