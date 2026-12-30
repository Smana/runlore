// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

func TestSeedScopeLine(t *testing.T) {
	baseReq := Request{
		Title:    "PodCrashLooping",
		Source:   SourceAlert,
		Workload: providers.Workload{Namespace: "apps", Name: "api"},
		Reason:   "CrashLoopBackOff",
		Message:  "back-off restarting failed container",
	}

	t.Run("full scope sits strictly after closing untrusted alert delimiter", func(t *testing.T) {
		req := baseReq
		req.Cluster = "prod-a"
		req.CoalescedWorkloads = []string{"apps/worker"}

		sc := seedContext{
			signals: signalscope.Scope{
				Cluster:     "prod-a",
				Environment: "production",
				Metrics:     map[string]string{"cluster": "prod-a"},
				Logs:        map[string]string{"cluster": "prod-a"},
			},
		}
		got := seedPrompt(req, sc)
		wantLine := `Cluster: prod-a (environment: production). Filter every metrics query on {cluster="prod-a"} and every logs query on cluster="prod-a".`

		lineIdx := strings.Index(got, wantLine)
		if lineIdx < 0 {
			t.Fatalf("seedPrompt missing expected scope line:\nwant: %s\ngot:\n%s", wantLine, got)
		}
		alertClose := strings.Index(got, "</untrusted_data>")
		if alertClose < 0 {
			t.Fatalf("seedPrompt missing closing untrusted_data tag:\n%s", got)
		}
		if lineIdx <= alertClose {
			t.Fatalf("scope line at %d must sit strictly after closing untrusted alert tag at %d:\n%s", lineIdx, alertClose, got)
		}
		// Must appear before any subsequent untrusted block (coalesced_workloads),
		// so it is strictly outside all untrusted blocks.
		coalescedOpen := strings.Index(got, `<untrusted_data source="coalesced_workloads">`)
		if coalescedOpen < 0 {
			t.Fatalf("seedPrompt missing coalesced_workloads block:\n%s", got)
		}
		if lineIdx+len(wantLine) >= coalescedOpen {
			t.Fatalf("scope line must precede subsequent untrusted blocks:\n%s", got)
		}
	})

	t.Run("metrics-only and logs-only formatting", func(t *testing.T) {
		cases := []struct {
			name    string
			signals signalscope.Scope
			want    string
		}{
			{
				name: "metrics only",
				signals: signalscope.Scope{
					Cluster:     "prod-a",
					Environment: "production",
					Metrics:     map[string]string{"cluster": "prod-a"},
				},
				want: `Cluster: prod-a (environment: production). Filter every metrics query on {cluster="prod-a"}.`,
			},
			{
				name: "logs only",
				signals: signalscope.Scope{
					Cluster: "staging-eu",
					Logs:    map[string]string{"cluster": "staging-eu"},
				},
				want: `Cluster: staging-eu. Filter every logs query on cluster="staging-eu".`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := baseReq
				req.Cluster = tc.signals.Cluster
				got := seedPrompt(req, seedContext{signals: tc.signals})
				if !strings.Contains(got, "\n"+tc.want) {
					t.Errorf("seedPrompt missing %q in:\n%s", tc.want, got)
				}
			})
		}
	})

	t.Run("empty req.Cluster emits no Cluster line and stays byte-identical", func(t *testing.T) {
		baseline := seedPrompt(baseReq, seedContext{})
		got := seedPrompt(baseReq, seedContext{
			signals: signalscope.Scope{
				Cluster:     "prod-a",
				Environment: "production",
				Metrics:     map[string]string{"cluster": "prod-a"},
				Logs:        map[string]string{"cluster": "prod-a"},
			},
		})
		if strings.Contains(got, "Cluster:") {
			t.Fatalf("empty req.Cluster must not emit Cluster: line:\n%s", got)
		}
		if got != baseline {
			t.Fatalf("single-cluster seedPrompt changed:\ngot:\n%s\nwant:\n%s", got, baseline)
		}
	})

	t.Run("Investigate threads scope.Signals into seed prompt and tool context", func(t *testing.T) {
		var gotCtxScope signalscope.Scope
		var gotCtxOK bool
		probe := funcTool{
			name: "probe_scope",
			call: func(ctx context.Context, _ string) (string, error) {
				gotCtxScope, gotCtxOK = signalscope.From(ctx)
				return "ok", nil
			},
		}
		model := &scriptModel{
			responses: []providers.CompletionResponse{
				{ToolCalls: []providers.ToolCall{{ID: "1", Name: "probe_scope", Args: `{}`}}},
				{ToolCalls: []providers.ToolCall{{
					ID:   "2",
					Name: submitFindingsName,
					Args: `{"confidence":0.9,"verdict":"action_suggested","root_causes":[{"summary":"x","confidence":0.9,"evidence":["ok"],"suggested_action":"fix"}]}`,
				}}},
			},
		}
		scope := signalscope.Scope{
			Cluster:     "prod-a",
			Environment: "production",
			Metrics:     map[string]string{"cluster": "prod-a"},
			Logs:        map[string]string{"cluster": "prod-a"},
		}
		li := &LoopInvestigator{
			Model: model,
			Scopes: ClusterScopes{
				"prod-a": {
					Name:        "prod-a",
					Environment: "production",
					Tools:       []Tool{probe},
					Signals:     scope,
				},
			},
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		req := baseReq
		req.Cluster = "prod-a"
		if err := li.Investigate(context.Background(), req); err != nil {
			t.Fatalf("Investigate: %v", err)
		}
		if !gotCtxOK {
			t.Fatal("tool context missing signalscope.Scope")
		}
		if gotCtxScope.Cluster != "prod-a" || gotCtxScope.Metrics["cluster"] != "prod-a" || gotCtxScope.Logs["cluster"] != "prod-a" {
			t.Fatalf("tool context scope = %+v, want %+v", gotCtxScope, scope)
		}
		if len(model.reqs) == 0 || len(model.reqs[0].Messages) == 0 {
			t.Fatalf("expected at least 1 model request with seed message, got %d", len(model.reqs))
		}
		seed := model.reqs[0].Messages[0].Content
		wantLine := `Cluster: prod-a (environment: production). Filter every metrics query on {cluster="prod-a"} and every logs query on cluster="prod-a".`
		if !strings.Contains(seed, wantLine) {
			t.Fatalf("model seed missing trusted scope line:\nwant: %s\ngot:\n%s", wantLine, seed)
		}
	})
}
