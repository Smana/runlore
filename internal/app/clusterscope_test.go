// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

func writeLoopbackKubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	const raw = `apiVersion: v1
kind: Config
clusters:
- name: local
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: local
  context:
    cluster: local
    user: local
current-context: local
users:
- name: local
  user:
    token: test-token
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

// TestSingleClusterToolNamesUnchanged pins the exact tool list and registration order
// BuildModelAndTools returns in single-cluster mode so splitting shared tools from
// per-cluster scopes cannot silently drop, duplicate, or reorder any tool.
func TestSingleClusterToolNamesUnchanged(t *testing.T) {
	t.Setenv("KUBECONFIG", writeLoopbackKubeconfig(t))
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	cfg := &config.Config{
		Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"},
		Cloud: config.Cloud{Provider: ""},
	}
	cfg.Metrics.URL = srv.URL
	cfg.Logs.URL = srv.URL
	cfg.GitOps.Engine = "flux"
	log := discardLog()
	ctx := context.Background()
	gp := GitOpsFromKube(cfg, log)
	if gp == nil {
		t.Fatal("GitOpsFromKube returned nil for loopback kubeconfig")
	}

	_, tools, _, _ := BuildModelAndTools(ctx, cfg, gp, nil, log)
	got := make([]string, len(tools))
	for i, tl := range tools {
		got[i] = tl.Name()
	}

	want := []string{
		"what_changed",
		"gitops_resource_status",
		"gitops_tree",
		"query_metrics",
		"query_metrics_range",
		"discover_metrics",
		"alert_rule",
		"query_logs",
		"logs_error_summary",
		"discover_log_fields",
		"controller_logs",
		"pod_logs",
		"pod_status",
		"kube_events",
		"resource_spec",
		"list_resources",
		"incident_timeline",
		"workload_ownership",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tool names mismatch:\ngot:  %v\nwant: %v", got, want)
	}
}

// TestBuildDepsSplitsSharedAndScopeWithoutDuplicates verifies that BuildDeps keeps
// shared tools in Deps.Tools and cluster-bound tools in Deps.Scopes[""].Tools with
// zero overlap, so LoopInvestigator never offers duplicate tool specs to the model.
func TestBuildDepsSplitsSharedAndScopeWithoutDuplicates(t *testing.T) {
	t.Setenv("KUBECONFIG", writeLoopbackKubeconfig(t))
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	cfg := &config.Config{
		Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"},
	}
	cfg.Metrics.URL = srv.URL
	cfg.Logs.URL = srv.URL
	cfg.GitOps.Engine = "flux"

	log := discardLog()
	ctx := context.Background()
	gp := GitOpsFromKube(cfg, log)

	deps := BuildDeps(ctx, cfg, gp, nil, nil, log)
	if deps == nil {
		t.Fatal("BuildDeps returned nil")
	}
	sc, ok := deps.Scopes.For("")
	if !ok {
		t.Fatal("BuildDeps missing single-cluster scope \"\"")
	}
	if sc.Culprit == nil {
		t.Error("single-cluster scope missing Culprit checker")
	}
	if sc.KindScope == nil {
		t.Error("single-cluster scope missing KindScope")
	}

	sharedNames := toolNames(deps.Tools)
	scopeNames := toolNames(sc.Tools)
	for name := range sharedNames {
		if scopeNames[name] {
			t.Errorf("tool %q duplicated in both Deps.Tools and Deps.Scopes[\"\"].Tools", name)
		}
	}
	if !sharedNames["query_metrics"] || !sharedNames["query_logs"] {
		t.Errorf("expected metrics/logs in Deps.Tools, got %v", sharedNames)
	}
	if !scopeNames["what_changed"] || !scopeNames["pod_status"] || !scopeNames["resource_spec"] {
		t.Errorf("expected cluster tools in scope.Tools, got %v", scopeNames)
	}
}

// TestBuildClusterScopeRespectsEntryEngineAndNetwork verifies that BuildClusterScope
// uses t.Entry.Engine(cfg.GitOps) for GitOps provider construction, GitOps tool kind
// schemas, and controller_logs gating, and respects t.Network.
func TestBuildClusterScopeRespectsEntryEngineAndNetwork(t *testing.T) {
	t.Setenv("KUBECONFIG", writeLoopbackKubeconfig(t))
	restCfg, err := RestConfig()
	if err != nil {
		t.Fatalf("RestConfig: %v", err)
	}

	cfg := &config.Config{}
	cfg.GitOps.Engine = "flux"
	cfg.Network.Provider = config.NetworkHubble
	cfg.Network.Hubble.URL = "hubble-relay:4245"

	entry := config.ClusterEntry{
		Name:        "prod-argo",
		Environment: "prod",
		Auth:        config.ClusterAuth{Type: config.ClusterAuthKubeconfig},
		GitOps:      config.ClusterGitOps{Engine: "argocd"},
	}
	sc, gp := BuildClusterScope(context.Background(), cfg, clusterTarget{
		Entry:   entry,
		Rest:    restCfg,
		Network: false,
	}, nil, nil, discardLog())

	if sc.Name != "prod-argo" || sc.Environment != "prod" {
		t.Fatalf("scope metadata = (%q, %q), want (prod-argo, prod)", sc.Name, sc.Environment)
	}
	if gp == nil {
		t.Fatal("BuildClusterScope must build GitOps provider from t.Rest")
	}
	if rep, ok := gp.(providers.GitOpsEngineReporter); !ok || rep.GitOpsEngine() != providers.EngineArgoCD {
		t.Fatalf("built GitOps provider engine = %T/%v, want argocd", gp, gp)
	}
	names := toolNames(sc.Tools)
	if names["controller_logs"] {
		t.Error("controller_logs must not be registered for an argocd cluster entry")
	}
	if names["network_drops"] {
		t.Error("network_drops must not be registered when t.Network is false")
	}
	for _, tl := range sc.Tools {
		if tl.Name() == "gitops_resource_status" || tl.Name() == "gitops_tree" {
			if enum := schemaKindEnum(t, tl.Name(), tl.Schema()); !slices.Equal(enum, []string{"Application"}) {
				t.Errorf("%s enum = %v, want [Application]", tl.Name(), enum)
			}
		}
	}
}
