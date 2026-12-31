// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

// fakeExecutor is a no-op action.Executor for wiring tests that need a non-nil
// cluster executor without a real cluster.
type fakeExecutor struct{}

func (fakeExecutor) Execute(context.Context, providers.Action) error { return nil }

// discardLog returns a logger that drops every record, keeping wiring tests quiet
// and deterministic.
func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestBuildModelAndToolsSmoke is a wiring smoke test for the shared
// model+tools+recall assembly used by serve/investigate. With a representative
// minimal config — a configured model, no gitops, no catalog, no
// metrics/logs/network/cloud — it must build a non-nil model and a (possibly
// empty) tool slice without panicking, and not enable instant recall absent a
// catalog. KUBECONFIG is pointed at a nonexistent file so the in-cluster/kube
// probe fails fast and deterministically (the cluster-backed tools are simply
// omitted) rather than depending on the host's ambient kube context.
func TestBuildModelAndToolsSmoke(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))

	for _, provider := range []string{"openai", "anthropic", "gemini"} {
		t.Run(provider, func(t *testing.T) {
			cfg := &config.Config{Model: config.Model{Provider: provider, BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
			log := discardLog()

			model, tools, recall, cat := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
			if model == nil {
				t.Fatal("BuildModelAndTools returned a nil model")
			}
			// A nil/empty tool slice is acceptable (nothing wired here); each present
			// tool must just be usable.
			for i, tl := range tools {
				if tl == nil {
					t.Fatalf("tool %d is nil", i)
				}
				if tl.Name() == "" {
					t.Fatalf("tool %d has an empty name", i)
				}
			}
			if recall != nil {
				t.Fatal("instant recall must be off without a catalog")
			}
			if cat != nil {
				t.Fatal("no catalog configured, want nil catalog")
			}
		})
	}
}

// toolNames collects the registered tool names into a set for membership assertions.
func toolNames(tools []investigate.Tool) map[string]bool {
	names := map[string]bool{}
	for _, tl := range tools {
		names[tl.Name()] = true
	}
	return names
}

// TestDiscoveryToolsGatedByProvider asserts the new investigation tools appear
// EXACTLY when their backing provider is configured: discover_metrics + alert_rule with
// the metrics backend, and logs_error_summary + discover_log_fields with the logs backend. With
// neither configured they must be absent; wiring only one backend must not enable the
// other's tools. KUBECONFIG is pointed at a nonexistent file so cluster-backed tools are
// deterministically omitted and don't perturb the assertions.
func TestDiscoveryToolsGatedByProvider(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()
	base := config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}

	tests := []struct {
		name        string
		metricsURL  string
		logsURL     string
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name:       "no backends -> no discovery tools",
			wantAbsent: []string{"discover_metrics", "alert_rule", "logs_error_summary", "discover_log_fields"},
		},
		{
			name:        "metrics only -> discover_metrics present, log tools absent",
			metricsURL:  "http://metrics:9090",
			wantPresent: []string{"discover_metrics", "query_metrics", "alert_rule"},
			wantAbsent:  []string{"logs_error_summary", "discover_log_fields"},
		},
		{
			name:        "logs only -> log discovery tools present, discover_metrics absent",
			logsURL:     "http://logs:9428",
			wantPresent: []string{"logs_error_summary", "discover_log_fields", "query_logs"},
			wantAbsent:  []string{"discover_metrics", "alert_rule"},
		},
		{
			name:        "both -> all discovery tools present",
			metricsURL:  "http://metrics:9090",
			logsURL:     "http://logs:9428",
			wantPresent: []string{"discover_metrics", "alert_rule", "logs_error_summary", "discover_log_fields"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Model: base}
			cfg.Metrics.URL = tc.metricsURL
			cfg.Logs.URL = tc.logsURL
			_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
			names := toolNames(tools)
			for _, w := range tc.wantPresent {
				if !names[w] {
					t.Errorf("tool %q must be present, got %v", w, names)
				}
			}
			for _, w := range tc.wantAbsent {
				if names[w] {
					t.Errorf("tool %q must be absent, got %v", w, names)
				}
			}
		})
	}
}

// The alert_rule tool must be handed the instrument set, or its degradation counter
// is dead code: the series would read zero forever, which on a dashboard is
// indistinguishable from "this deployment never degrades" — the exact silent-loss
// failure the counter was added to end. Nothing else can catch a missed wiring here,
// because a nil instrument set is legal (telemetry is optional) and silent by design.
func TestAlertRuleToolWiredToTelemetry(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
	cfg.Metrics.URL = "http://metrics:9090"
	metrics := telemetry.NewMetrics()

	_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, nil, metrics, discardLog())
	var found bool
	for _, tl := range tools {
		art, ok := tl.(investigate.AlertRuleTool)
		if !ok {
			continue
		}
		found = true
		if art.Telemetry != metrics {
			t.Fatalf("alert_rule must carry the instrument set, got %v", art.Telemetry)
		}
	}
	if !found {
		t.Fatal("alert_rule must be registered when the metrics backend is configured")
	}
}

// TestIncidentTimelineGatedByProviders asserts the P1 wiring: incident_timeline is
// registered when at least one contributing source is wired (here the GitOps provider),
// and absent when none are (no gitops, no cloud, and — via a nonexistent KUBECONFIG — no
// cluster reader). It fans out to whichever sources are present, so a GitOps-only
// deployment still gets the fused timeline.
func TestIncidentTimelineGatedByProviders(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()
	base := config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}

	// No contributing sources → absent.
	cfg := &config.Config{Model: base}
	_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
	if toolNames(tools)["incident_timeline"] {
		t.Errorf("incident_timeline must be absent with no contributing providers, got %v", toolNames(tools))
	}

	// GitOps wired → present.
	_, tools, _, _ = BuildModelAndTools(context.Background(), cfg, fakeGitOps{}, nil, log)
	if !toolNames(tools)["incident_timeline"] {
		t.Errorf("incident_timeline must be present when a GitOps provider is wired, got %v", toolNames(tools))
	}
}

// fakeClusterReader is a no-op clusterReader for the engine-gating test: it needs no
// live cluster, only to satisfy the LogReader+KubeReader interfaces so clusterTools can
// build the tool structs.
type fakeClusterReader struct{}

func (fakeClusterReader) PodLogs(context.Context, providers.PodLogQuery) (providers.LogResult, error) {
	return providers.LogResult{}, nil
}

func (fakeClusterReader) PodStatuses(context.Context, string, string) ([]providers.PodStatus, error) {
	return nil, nil
}

func (fakeClusterReader) Events(context.Context, string, string, bool) ([]providers.KubeEvent, error) {
	return nil, nil
}

// TestClusterToolsControllerLogsGatedByEngine asserts the Task-2 wiring fix:
// controller_logs is Flux-only (it enumerates the Flux controllers in flux-system), so
// it must be registered ONLY when the configured GitOps engine is Flux — including the
// empty/default engine, which resolves to flux — and absent for ArgoCD. The other
// cluster tools (pod_logs, pod_status, kube_events) are engine-agnostic and must always
// be present.
func TestClusterToolsControllerLogsGatedByEngine(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		want   bool
	}{
		{"flux -> controller_logs present", "flux", true},
		{"default (empty) -> flux -> present", "", true},
		{"argocd -> controller_logs absent", "argocd", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.GitOps.Engine = tc.engine
			names := toolNames(clusterTools(fakeClusterReader{}, cfg))
			if names["controller_logs"] != tc.want {
				t.Errorf("controller_logs present=%v, want %v (engine=%q)", names["controller_logs"], tc.want, tc.engine)
			}
			// Engine-agnostic cluster tools are always registered.
			for _, always := range []string{"pod_logs", "pod_status", "kube_events"} {
				if !names[always] {
					t.Errorf("engine-agnostic tool %q must always be present, got %v", always, names)
				}
			}
		})
	}
}

func TestClusterToolsPodLogNamespacesPreservation(t *testing.T) {
	t.Run("nil allowlist registers pod_logs with nil AllowedNamespaces", func(t *testing.T) {
		cfg := &config.Config{}
		tools := clusterTools(fakeClusterReader{}, cfg)
		var found *investigate.PodLogsTool
		for _, tl := range tools {
			if p, ok := tl.(investigate.PodLogsTool); ok {
				found = &p
			}
		}
		if found == nil {
			t.Fatal("pod_logs must be registered when PodLogNamespaces is nil")
		}
		if found.AllowedNamespaces != nil {
			t.Fatalf("AllowedNamespaces = %#v, want nil", found.AllowedNamespaces)
		}
	})

	t.Run("non-nil empty allowlist omits pod_logs completely", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Investigation.PodLogNamespaces = []string{}
		names := toolNames(clusterTools(fakeClusterReader{}, cfg))
		if names["pod_logs"] {
			t.Fatalf("pod_logs must be omitted when PodLogNamespaces is non-nil empty, got %v", names)
		}
		for _, still := range []string{"pod_status", "kube_events"} {
			if !names[still] {
				t.Errorf("%q must still be present, got %v", still, names)
			}
		}
	})

	t.Run("non-empty allowlist registers pod_logs with exact allowlist", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Investigation.PodLogNamespaces = []string{"flux-system"}
		tools := clusterTools(fakeClusterReader{}, cfg)
		var found *investigate.PodLogsTool
		for _, tl := range tools {
			if p, ok := tl.(investigate.PodLogsTool); ok {
				found = &p
			}
		}
		if found == nil {
			t.Fatal("pod_logs must be registered when PodLogNamespaces is [flux-system]")
		}
		if !slices.Equal(found.AllowedNamespaces, []string{"flux-system"}) {
			t.Fatalf("AllowedNamespaces = %#v, want [flux-system]", found.AllowedNamespaces)
		}
	})
}

func TestClusterToolsForEnginePodLogNamespaces(t *testing.T) {
	t.Run("nil allows incident-namespace fallback", func(t *testing.T) {
		tools := clusterToolsForEngine(fakeClusterReader{}, "flux", nil)
		p, ok := findPodLogsTool(tools)
		if !ok {
			t.Fatal("pod_logs must be registered when podLogNamespaces is nil")
		}
		if p.AllowedNamespaces != nil {
			t.Fatalf("AllowedNamespaces = %#v, want nil", p.AllowedNamespaces)
		}
	})

	t.Run("non-nil empty omits pod_logs", func(t *testing.T) {
		tools := clusterToolsForEngine(fakeClusterReader{}, "argocd", []string{})
		if _, ok := findPodLogsTool(tools); ok {
			t.Fatal("pod_logs must be omitted when podLogNamespaces is []")
		}
		names := toolNames(tools)
		if !names["pod_status"] || !names["kube_events"] {
			t.Errorf("pod_status and kube_events must remain registered, got %v", names)
		}
	})

	t.Run("non-empty list clones and wires exact allowlist", func(t *testing.T) {
		src := []string{"payments", "flux-system"}
		tools := clusterToolsForEngine(fakeClusterReader{}, "flux", src)
		src[0] = "mutated"
		p, ok := findPodLogsTool(tools)
		if !ok {
			t.Fatal("pod_logs must be registered for non-empty podLogNamespaces")
		}
		if !slices.Equal(p.AllowedNamespaces, []string{"payments", "flux-system"}) {
			t.Fatalf("AllowedNamespaces = %#v, want [payments flux-system]", p.AllowedNamespaces)
		}
	})
}

// inspectingGitOps is a GitOpsProvider that ALSO satisfies providers.GitOpsInspector,
// so BuildModelAndTools takes the branch that registers gitops_resource_status and
// gitops_tree. The methods are never called — only the type assertion matters.
type inspectingGitOps struct{ fakeGitOps }

func (inspectingGitOps) ResourceStatus(context.Context, providers.Workload) (providers.ResourceStatus, error) {
	return providers.ResourceStatus{}, nil
}

func (inspectingGitOps) DependencyTree(context.Context, providers.Workload) (providers.DepNode, error) {
	return providers.DepNode{}, nil
}

// TestGitOpsToolsAdvertiseTheConfiguredEngine pins the wiring the engine-scoping fix
// depends on, and had none: replacing GitopsEngine(cfg) with "" in BuildModelAndTools
// built cleanly and left ./internal/app/... and ./internal/investigate/... fully green,
// so the whole of #503's fix could be deleted without a red test.
//
// Deleting it is not a return to the old behaviour, it is worse than it. Engine defaults
// to flux, so on an Argo CD deployment the model would again be offered HelmRelease and
// Kustomization — #503's exact shape, three authoritative negatives on a cluster with no
// Flux CRDs — while Application, the one kind that DOES exist there, would be refused by
// the enum.
//
// Same shape as TestClusterToolsControllerLogsGatedByEngine next door, including the
// empty-engine row: "" resolves to flux, so a wiring bug that loses the engine looks
// exactly like the default and only the argocd row catches it.
func TestGitOpsToolsAdvertiseTheConfiguredEngine(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()
	base := config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}

	tests := []struct {
		name       string
		engine     string
		wantKinds  []string
		wantAbsent []string
	}{
		{"flux", "flux", []string{"HelmRelease", "Kustomization", "ExternalArtifact"}, []string{"Application"}},
		{"default (empty) -> flux", "", []string{"HelmRelease", "Kustomization"}, []string{"Application"}},
		{"argocd", "argocd", []string{"Application"}, []string{"HelmRelease", "Kustomization"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Model: base}
			cfg.GitOps.Engine = tc.engine
			_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, inspectingGitOps{}, nil, log)

			found := 0
			for _, tl := range tools {
				if tl.Name() != "gitops_resource_status" && tl.Name() != "gitops_tree" {
					continue
				}
				found++
				enum := schemaKindEnum(t, tl.Name(), tl.Schema())
				for _, want := range tc.wantKinds {
					if !slices.Contains(enum, want) {
						t.Errorf("%s: engine %q must offer kind %q, enum = %v", tl.Name(), tc.engine, want, enum)
					}
				}
				for _, absent := range tc.wantAbsent {
					if slices.Contains(enum, absent) {
						t.Errorf("%s: engine %q offers %q, which that engine cannot own, enum = %v",
							tl.Name(), tc.engine, absent, enum)
					}
					// The description is a second, independent channel to the model: prose
					// naming a kind the enum refuses sends it to a dead end.
					if strings.Contains(tl.Description(), absent) {
						t.Errorf("%s: engine %q describes %q, which the enum refuses:\n%s",
							tl.Name(), tc.engine, absent, tl.Description())
					}
				}
			}
			if found != 2 {
				t.Fatalf("want gitops_resource_status + gitops_tree registered, found %d in %v", found, toolNames(tools))
			}
		})
	}
}

// argoReportingGitOps is an inspecting provider that reports itself as Argo CD, the way
// *argocd.Provider does. The config it is paired with says something else.
type argoReportingGitOps struct{ inspectingGitOps }

func (argoReportingGitOps) GitOpsEngine() providers.Engine { return providers.EngineArgoCD }

// TestGitOpsToolsFollowTheWiredProvider pins where the engine comes from.
//
// The tool description states which engine this deployment runs, in the tool list, on
// every turn. Sourcing that from gitops.engine means an operator typo decides it:
// GitopsEngine folds "argo", "ArgoCD" and everything else into flux without a word
// (pinned as intended by TestGitopsEngine), so an Argo CD cluster would be described as
// running Flux and offered Flux kinds it can never own — runlore#503 reached by a
// misspelling. The provider that will actually answer the calls knows better, so it is
// asked.
func TestGitOpsToolsFollowTheWiredProvider(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()

	cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
	cfg.GitOps.Engine = "argo" // a misspelling: GitopsEngine silently resolves it to flux
	_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, argoReportingGitOps{}, nil, log)

	found := 0
	for _, tl := range tools {
		if tl.Name() != "gitops_resource_status" && tl.Name() != "gitops_tree" {
			continue
		}
		found++
		if enum := schemaKindEnum(t, tl.Name(), tl.Schema()); !slices.Equal(enum, []string{"Application"}) {
			t.Errorf("%s: enum = %v, want [Application] — the wired provider reports Argo CD, "+
				"whatever gitops.engine says", tl.Name(), enum)
		}
	}
	if found != 2 {
		t.Fatalf("want both GitOps tools registered, found %d", found)
	}
}

// schemaKindEnum extracts properties.kind.enum from a tool's argument schema.
func schemaKindEnum(t *testing.T, tool, schema string) []string {
	t.Helper()
	var got struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(schema), &got); err != nil {
		t.Fatalf("%s: schema is not valid JSON: %v", tool, err)
	}
	if len(got.Properties.Kind.Enum) == 0 {
		t.Fatalf("%s: kind carries no enum, so any kind can be asked: %s", tool, schema)
	}
	return got.Properties.Kind.Enum
}

// TestBuildInvestigatorSelectsImplementation asserts the central wiring decision:
// no configured model yields the read-only LogInvestigator (with a nil catalog),
// while a configured model yields the LLM ReAct LoopInvestigator. KUBECONFIG is
// pointed at a nonexistent file so the configured-model path doesn't depend on an
// ambient cluster.
func TestBuildInvestigatorSelectsImplementation(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()

	t.Run("no model -> LogInvestigator", func(t *testing.T) {
		cfg := &config.Config{} // no model configured
		deps := BuildDeps(context.Background(), cfg, nil, nil, nil, log)
		if deps != nil {
			t.Fatal("BuildDeps must return nil when no model is configured")
		}
		inv, cat, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, nil, nil, log)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := inv.(investigate.LogInvestigator); !ok {
			t.Fatalf("want LogInvestigator, got %T", inv)
		}
		if cat != nil {
			t.Fatal("LogInvestigator path must return a nil catalog")
		}
	})

	t.Run("model -> LoopInvestigator", func(t *testing.T) {
		cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
		deps := BuildDeps(context.Background(), cfg, nil, nil, nil, log)
		inv, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, nil, nil, log)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := inv.(*investigate.LoopInvestigator); !ok {
			t.Fatalf("want *LoopInvestigator, got %T", inv)
		}
	})

	t.Run("per-tool timeout: default when unset, explicit respected", func(t *testing.T) {
		// Unset tool_timeout (0) ⇒ the 60s default is applied at construction, mirroring
		// the other investigation defaults.
		cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
		deps := BuildDeps(context.Background(), cfg, nil, nil, nil, log)
		inv, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, nil, nil, log)
		if err != nil {
			t.Fatal(err)
		}
		li, ok := inv.(*investigate.LoopInvestigator)
		if !ok {
			t.Fatalf("want *LoopInvestigator, got %T", inv)
		}
		if li.ToolTimeout != defaultToolTimeout {
			t.Fatalf("unset tool_timeout must default to %v, got %v", defaultToolTimeout, li.ToolTimeout)
		}

		// Explicit tool_timeout flows through unchanged.
		cfg.Investigation.ToolTimeout = config.Duration(5 * time.Second)
		deps2 := BuildDeps(context.Background(), cfg, nil, nil, nil, log)
		inv2, _, _, err := BuildInvestigator(context.Background(), cfg, deps2, nil, nil, nil, nil, nil, log)
		if err != nil {
			t.Fatal(err)
		}
		li2 := inv2.(*investigate.LoopInvestigator)
		if li2.ToolTimeout != 5*time.Second {
			t.Fatalf("explicit tool_timeout not wired: got %v, want 5s", li2.ToolTimeout)
		}
	})
}

// TestBuildAuto asserts rung-3 wiring: nil unless action mode is "auto" AND a
// cluster executor is available. The auto-on path is only reached with a non-nil
// executor (no cluster needed — a fake suffices).
func TestBuildAuto(t *testing.T) {
	log := discardLog()

	tests := []struct {
		name    string
		mode    config.ActionMode
		exec    action.Executor
		wantNil bool
	}{
		{"off mode -> nil", config.ActionOff, fakeExecutor{}, true},
		{"approve mode -> nil", config.ActionApprove, fakeExecutor{}, true},
		{"auto mode, no executor -> nil", config.ActionAuto, nil, true},
		{"auto mode + executor -> non-nil", config.ActionAuto, fakeExecutor{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Actions.Mode = tc.mode
			got := BuildAuto(cfg, tc.exec, audit.Nop{}, log)
			if (got == nil) != tc.wantNil {
				t.Fatalf("BuildAuto nil=%v, want nil=%v", got == nil, tc.wantNil)
			}
		})
	}
}

// TestBuildApprovals asserts rung-2 wiring: non-nil only in "approve" mode with a
// cluster executor; nil otherwise.
func TestBuildApprovals(t *testing.T) {
	log := discardLog()

	tests := []struct {
		name    string
		mode    config.ActionMode
		exec    action.Executor
		wantNil bool
	}{
		{"off mode -> nil", config.ActionOff, fakeExecutor{}, true},
		{"auto mode -> nil", config.ActionAuto, fakeExecutor{}, true},
		{"approve mode, no executor -> nil", config.ActionApprove, nil, true},
		{"approve mode + executor -> non-nil", config.ActionApprove, fakeExecutor{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Actions.Mode = tc.mode
			got := BuildApprovals(cfg, tc.exec, audit.Nop{}, log)
			if (got == nil) != tc.wantNil {
				t.Fatalf("BuildApprovals nil=%v, want nil=%v", got == nil, tc.wantNil)
			}
		})
	}
}

// TestAppendMCPToolsSkipsUnreachable verifies failure-isolation: a healthy MCP server
// contributes its namespaced tools, while a broken server (500) is skipped so the
// investigation loop still starts with the healthy server's tools.
func TestAppendMCPToolsSkipsUnreachable(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{"name": "query", "description": "d"}}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		}
	}))
	defer healthy.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer broken.Close()

	cfg := &config.Config{MCP: config.MCP{Servers: []config.MCPServer{
		{Name: "good", Endpoint: config.Endpoint{URL: healthy.URL}},
		{Name: "bad", Endpoint: config.Endpoint{URL: broken.URL}},
	}}}
	var tools []investigate.Tool
	tools = appendMCPTools(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), tools)

	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	if len(names) != 1 || names[0] != "good__query" {
		t.Fatalf("want only good__query (bad server skipped), got %v", names)
	}
}

// TestAppendMCPToolsAllowlist: with a tools allowlist, only listed remote tools
// are registered; unlisted advertised tools never become investigate.Tools.
func TestAppendMCPToolsAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{
					{"name": "query", "description": "d"},
					{"name": "delete_everything", "description": "d"},
				}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	cfg := &config.Config{MCP: config.MCP{Servers: []config.MCPServer{
		{Name: "kb", Endpoint: config.Endpoint{URL: srv.URL}, Tools: []string{"query", "not_advertised"}},
	}}}
	var tools []investigate.Tool
	tools = appendMCPTools(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), tools)

	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	if len(names) != 1 || names[0] != "kb__query" {
		t.Fatalf("want only kb__query (delete_everything filtered), got %v", names)
	}
}

// TestBuildVerifyModel asserts the verify-model override wiring: nil when no
// model.verify is configured (verify then runs on the main model), non-nil when an
// override is present.
func TestBuildVerifyModel(t *testing.T) {
	noOverride := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "main"}}
	if got := BuildVerifyModel(noOverride); got != nil {
		t.Fatalf("BuildVerifyModel without override = %T, want nil", got)
	}

	withOverride := &config.Config{Model: config.Model{
		Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "main",
		Verify: &config.ModelOverride{Model: "cheaper"},
	}}
	if got := BuildVerifyModel(withOverride); got == nil {
		t.Fatal("BuildVerifyModel with override = nil, want a non-nil model")
	}
}

// A configured-but-unreachable metrics/logs backend must WARN loudly at startup
// (the silent-half-blind failure this guards against); a reachable one — even one
// answering 404 — must stay quiet.
func TestWarnIfBackendUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound) // any HTTP response ⇒ reachable
	}))
	defer srv.Close()

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	warnIfBackendUnreachable(context.Background(), log, "metrics", srv.URL)
	if strings.Contains(buf.String(), "UNREACHABLE") {
		t.Fatalf("reachable backend must not warn:\n%s", buf.String())
	}

	buf.Reset()
	warnIfBackendUnreachable(context.Background(), log, "logs", "http://127.0.0.1:1")
	if !strings.Contains(buf.String(), "UNREACHABLE") || !strings.Contains(buf.String(), "logs") {
		t.Fatalf("unreachable backend must warn with its kind:\n%s", buf.String())
	}

	// Empty URL and nil logger are no-ops (no panic).
	warnIfBackendUnreachable(context.Background(), log, "metrics", "")
	warnIfBackendUnreachable(context.Background(), nil, "metrics", "http://127.0.0.1:1")
}

// TestLogsBackendSelection: logs.provider pins the backend; empty auto-detects
// (Loki answers /loki/api/v1/status/buildinfo, VictoriaLogs 404s), failing safe
// to victorialogs. The observable contract is the dialect carried on the
// registered query_logs tool — LogQL means the Loki client + LogQL guidance.
func TestLogsBackendSelection(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()
	base := config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}

	lokiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loki/api/v1/status/buildinfo" {
			_, _ = io.WriteString(w, `{"version":"3.1.0"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer lokiSrv.Close()
	vlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer vlSrv.Close()
	esSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loki/api/v1/status/buildinfo" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"version":{"number":"8.11.3"}}`)
	}))
	defer esSrv.Close()

	tests := []struct {
		name, url, pin, wantDialect string
	}{
		{"auto-detect loki", lokiSrv.URL, "", investigate.DialectLogQL},
		{"auto-detect fail-safe victorialogs", vlSrv.URL, "", investigate.DialectLogsQL},
		{"auto-detect elasticsearch", esSrv.URL, "", investigate.DialectElastic},
		{"pinned loki skips probe", vlSrv.URL, "loki", investigate.DialectLogQL},
		{"pinned victorialogs skips probe", lokiSrv.URL, "victorialogs", investigate.DialectLogsQL},
		{"pinned elasticsearch skips probe", vlSrv.URL, "elasticsearch", investigate.DialectElastic},
		{"pinned opensearch skips probe", vlSrv.URL, "opensearch", investigate.DialectElastic},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Model: base}
			cfg.Logs.URL = tc.url
			cfg.Logs.Provider = tc.pin
			_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
			found := false
			for _, tool := range tools {
				if qt, ok := tool.(investigate.QueryLogsTool); ok {
					found = true
					if qt.Fields.Dialect != tc.wantDialect {
						t.Fatalf("dialect = %q, want %q", qt.Fields.Dialect, tc.wantDialect)
					}
				}
			}
			if !found {
				t.Fatalf("query_logs not registered")
			}
		})
	}
}

// TestElasticFieldOverridesReachTheWire is the regression guard for the
// `logs.fields` → Elasticsearch-client wiring in BuildModelAndTools. The client
// package's own tests prove WithLevelField/WithMessageField/WithTimestampField
// land in the request body when they are CALLED; only this test proves the app
// layer still calls them. Before it existed, deleting
// `.WithLevelField(...).WithMessageField(...)` from the elasticsearch branch of
// BuildModelAndTools left the entire suite green while every operator override
// of `logs.fields` silently stopped taking effect against a live cluster.
//
// It drives the real logs_error_summary tool end to end, so the assertions are
// on the bytes an actual Elasticsearch would receive.
func TestElasticFieldOverridesReachTheWire(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))

	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		_, _ = io.WriteString(w, `{"aggregations":{"by_time":{"buckets":[]},"top_messages":{"buckets":[]}}}`)
	}))
	defer srv.Close()

	cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
	cfg.Logs.URL = srv.URL
	cfg.Logs.Provider = "elasticsearch"
	cfg.Logs.Fields.LevelField = "severity"
	cfg.Logs.Fields.MessageField = "log.message"
	cfg.Logs.Fields.TimestampField = "event.created"

	_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, discardLog())
	var summary investigate.Tool
	for _, tool := range tools {
		if tool.Name() == "logs_error_summary" {
			summary = tool
		}
	}
	if summary == nil {
		t.Fatal("logs_error_summary not registered")
	}
	if _, err := summary.Call(context.Background(), `{"namespace":"apps","level":"error"}`); err != nil {
		t.Fatalf("logs_error_summary: %v", err)
	}

	// Both aggregations go out as separate requests (Hits, then TopMessages);
	// collect the three field names across whichever body carries each.
	var gotLevel, gotMessage, gotTimestamp string
	for _, body := range bodies {
		aggs, _ := body["aggs"].(map[string]any)
		if byTime, ok := aggs["by_time"].(map[string]any); ok {
			dh, _ := byTime["date_histogram"].(map[string]any)
			gotTimestamp, _ = dh["field"].(string)
			sub, _ := byTime["aggs"].(map[string]any)
			byLevel, _ := sub["by_level"].(map[string]any)
			terms, _ := byLevel["terms"].(map[string]any)
			gotLevel, _ = terms["field"].(string)
		}
		if tm, ok := aggs["top_messages"].(map[string]any); ok {
			terms, _ := tm["terms"].(map[string]any)
			gotMessage, _ = terms["field"].(string)
		}
	}
	if gotLevel != "severity" {
		t.Errorf("logs.fields.level_field did not reach by_level.terms.field: got %q, want %q", gotLevel, "severity")
	}
	if gotMessage != "log.message" {
		t.Errorf("logs.fields.message_field did not reach top_messages.terms.field: got %q, want %q", gotMessage, "log.message")
	}
	if gotTimestamp != "event.created" {
		t.Errorf("logs.fields.timestamp_field did not reach date_histogram.field: got %q, want %q", gotTimestamp, "event.created")
	}
}

// TestBuildInvestigatorWiresTheCostCeiling pins that investigation.max_cost_per_investigation
// reaches the loop. A ceiling parsed into the config but never handed to the
// investigator is the same silent no-op the warning exists to announce — except
// nothing would announce it, because the warning's precondition (pricing configured)
// would be satisfied.
func TestBuildInvestigatorWiresTheCostCeiling(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()
	cfg := &config.Config{Model: config.Model{
		Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model",
		Pricing: &config.Pricing{InputUSDPerMTok: 3, OutputUSDPerMTok: 15},
	}}
	cfg.Investigation.MaxCostPerInvestigation = 4.25
	deps := BuildDeps(context.Background(), cfg, nil, nil, nil, log)
	inv, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, nil, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	li, ok := inv.(*investigate.LoopInvestigator)
	if !ok {
		t.Fatalf("want *LoopInvestigator, got %T", inv)
	}
	if li.MaxCostPerInvestigation != 4.25 {
		t.Fatalf("max_cost_per_investigation not wired: got %v, want 4.25", li.MaxCostPerInvestigation)
	}
}

// rerankBackendCfg builds a minimal config with a real (empty) catalog dir and
// instant recall enabled, so BuildModelAndTools wires a Reranker — the shared setup
// for the decision-model wiring tests below.
func rerankBackendCfg(t *testing.T, backend string, dm config.DecisionModel) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Model:   config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"},
		Catalog: config.Catalog{Dir: t.TempDir()},
	}
	cfg.Catalog.InstantRecall.Enabled = true
	cfg.Catalog.InstantRecall.RerankBackend = backend
	cfg.Catalog.InstantRecall.RerankThresholdJev = 0.3
	cfg.DecisionModel = dm
	return cfg
}

// TestRerankBackendFallsBackWithOneWarning pins the kill switch's observable
// behaviour (carried question 2): a consumer pointing at "jev" with no usable
// decision model falls back to the llm backend, logging exactly one warning that
// names the configured backend — not silence, and not a wrong recall.
func TestRerankBackendFallsBackWithOneWarning(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	cfg := rerankBackendCfg(t, "jev", config.DecisionModel{}) // absent

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	_, _, recall, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
	if recall == nil || recall.Rerank == nil {
		t.Fatal("reranker not wired")
	}
	if recall.Rerank.Decider != nil {
		t.Fatal("no decision model is usable: Decider must stay nil")
	}
	got := buf.String()
	const want = "rerank_backend is set but no decision model is usable"
	if n := strings.Count(got, want); n != 1 {
		t.Fatalf("want exactly one fallback warning, got %d:\n%s", n, got)
	}
	if !strings.Contains(got, "jev") {
		t.Fatalf("warning must name the configured backend:\n%s", got)
	}

	// "configured but disabled" must behave identically to "absent" — that's what
	// makes enabled a kill switch rather than a second way to spell presence.
	buf.Reset()
	cfg = rerankBackendCfg(t, "jev", config.DecisionModel{Provider: "typesafe", BaseURL: "https://x", Model: "jev-latest"})
	_, _, recall, _ = BuildModelAndTools(context.Background(), cfg, nil, nil, log)
	if recall.Rerank.Decider != nil {
		t.Fatal("disabled decision model: Decider must stay nil")
	}
	if n := strings.Count(buf.String(), want); n != 1 {
		t.Fatalf("disabled block must still warn exactly once, got %d:\n%s", n, buf.String())
	}
}

// TestRerankBackendWiresDeciderWhenUsable pins the success path: an enabled, usable
// decision_model reaches the Reranker's Decider/Backend/ThresholdJev, and no
// fallback warning fires.
func TestRerankBackendWiresDeciderWhenUsable(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	cfg := rerankBackendCfg(t, "jev", config.DecisionModel{
		Enabled: true, Provider: "typesafe", BaseURL: "https://x", Model: "jev-latest",
	})

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	_, _, recall, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
	if recall == nil || recall.Rerank == nil {
		t.Fatal("reranker not wired")
	}
	if recall.Rerank.Decider == nil {
		t.Fatal("a usable decision model must build a Decider")
	}
	if recall.Rerank.Backend != "jev" {
		t.Fatalf("Backend = %q, want jev", recall.Rerank.Backend)
	}
	if recall.Rerank.ThresholdJev != 0.3 {
		t.Fatalf("ThresholdJev = %v, want 0.3", recall.Rerank.ThresholdJev)
	}
	if buf.Len() != 0 {
		t.Fatalf("a usable decision model must not warn:\n%s", buf.String())
	}
}

// TestRerankBackendLLMIgnoresDecisionModel pins "off by default" (global
// constraint): the llm backend must never build a decider or warn, even when
// decision_model is fully configured and enabled — an absent or disabled
// decision_model block is not the only way to leave the reranker unchanged; so is
// simply not pointing a consumer at it.
func TestRerankBackendLLMIgnoresDecisionModel(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	cfg := rerankBackendCfg(t, "llm", config.DecisionModel{
		Enabled: true, Provider: "typesafe", BaseURL: "https://x", Model: "jev-latest",
	})

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	_, _, recall, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, log)
	if recall == nil || recall.Rerank == nil {
		t.Fatal("reranker not wired")
	}
	if recall.Rerank.Decider != nil {
		t.Fatal("llm backend must never build a Decider")
	}
	if recall.Rerank.Backend != "" {
		t.Fatalf("Backend = %q, want untouched (empty)", recall.Rerank.Backend)
	}
	if buf.Len() != 0 {
		t.Fatalf("llm backend must not warn:\n%s", buf.String())
	}
}

func TestBuildInvestigatorLogsToolCounts(t *testing.T) {
	cfg := &config.Config{
		Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"},
	}

	t.Run("single scope logs total tools", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		deps := &Deps{
			Model: BuildModel(cfg, ""),
			Tools: make([]investigate.Tool, 2),
			Scopes: investigate.SingleScope(investigate.ClusterScope{
				Tools: make([]investigate.Tool, 3),
			}),
		}
		if _, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, nil, nil, log); err != nil {
			t.Fatalf("BuildInvestigator() error = %v", err)
		}
		got := buf.String()
		if !strings.Contains(got, `msg="using LLM investigator"`) || !strings.Contains(got, "tools=5") {
			t.Errorf("log output = %q, want tools=5", got)
		}
	})

	t.Run("multi scope logs shared tools and scope count", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		deps := &Deps{
			Model: BuildModel(cfg, ""),
			Tools: make([]investigate.Tool, 2),
			Scopes: investigate.ClusterScopes{
				"prod-a": {Name: "prod-a", Tools: make([]investigate.Tool, 3)},
				"prod-b": {Name: "prod-b", Tools: make([]investigate.Tool, 4)},
			},
		}
		if _, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, nil, nil, log); err != nil {
			t.Fatalf("BuildInvestigator() error = %v", err)
		}
		got := buf.String()
		if !strings.Contains(got, `msg="using LLM investigator"`) || !strings.Contains(got, "shared_tools=2") || !strings.Contains(got, "scopes=2") {
			t.Errorf("log output = %q, want shared_tools=2 and scopes=2", got)
		}
	})
}
