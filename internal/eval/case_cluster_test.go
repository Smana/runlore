// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func loadExampleCase(t *testing.T, name string) Case {
	t.Helper()
	cases, err := Load(filepath.Join("..", "..", "examples", "eval"))
	if err != nil {
		t.Fatalf("Load examples/eval: %v", err)
	}
	for _, c := range cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("case %q not found in examples/eval", name)
	return Case{}
}

func TestCaseWithClusterRoutesAndScopes(t *testing.T) {
	c := loadExampleCase(t, "central-alert-routed")
	const wantScopeLine = `Cluster: prod-a (environment: production). Filter every metrics query on {cluster="prod-a"} and every logs query on cluster="prod-a".`

	scripted := func() *recordingModel {
		return &recordingModel{
			resp: []providers.CompletionResponse{
				{ToolCalls: []providers.ToolCall{
					{ID: "1", Name: "what_changed", Args: `{}`},
					{ID: "2", Name: "pod_status", Args: `{}`},
				}},
				findings("checkout-api OOMKilled after memory limit was lowered to 128Mi"),
			},
		}
	}

	t.Run("Runner", func(t *testing.T) {
		model := scripted()
		res := (&Runner{Model: model, Log: discardLog()}).runOne(context.Background(), c)
		if !res.Pass {
			t.Fatalf("expected pass, got missing=%v overclaimed=%v", res.Missing, res.OverClaimed)
		}
		if len(model.reqs) == 0 {
			t.Fatal("expected model calls, got 0")
		}
		seed := firstUserMessage(model.reqs[0])
		if !strings.Contains(seed, wantScopeLine) {
			t.Errorf("seed prompt missing expected cluster scope line:\nwant: %s\ngot:\n%s", wantScopeLine, seed)
		}
		if res.finding == nil {
			t.Fatal("expected res.finding to be populated")
		}
		if res.finding.Cluster != "prod-a" {
			t.Errorf("finding.Cluster = %q, want %q", res.finding.Cluster, "prod-a")
		}
		if res.finding.Environment != "production" {
			t.Errorf("finding.Environment = %q, want %q", res.finding.Environment, "production")
		}
	})

	t.Run("ComparisonRunner", func(t *testing.T) {
		model := scripted()
		runs := (&ComparisonRunner{Model: model, Log: discardLog()}).RunCases(context.Background(), []Case{c}, 1)
		if len(runs) != 1 || len(runs[0].Runs) != 1 {
			t.Fatalf("unexpected RunCases shape: %+v", runs)
		}
		run := runs[0].Runs[0]
		if !run.Result.Pass {
			t.Fatalf("expected pass, got missing=%v overclaimed=%v", run.Result.Missing, run.Result.OverClaimed)
		}
		if !run.HasCoverage || run.Coverage.Ratio != 1.0 {
			t.Errorf("expected full coverage over scoped tools, got has=%v cov=%+v", run.HasCoverage, run.Coverage)
		}
		if len(model.reqs) == 0 {
			t.Fatal("expected model calls, got 0")
		}
		seed := firstUserMessage(model.reqs[0])
		if !strings.Contains(seed, wantScopeLine) {
			t.Errorf("seed prompt missing expected cluster scope line:\nwant: %s\ngot:\n%s", wantScopeLine, seed)
		}
		if run.Result.finding == nil {
			t.Fatal("expected run.Result.finding to be populated")
		}
		if run.Result.finding.Cluster != "prod-a" {
			t.Errorf("finding.Cluster = %q, want %q", run.Result.finding.Cluster, "prod-a")
		}
		if run.Result.finding.Environment != "production" {
			t.Errorf("finding.Environment = %q, want %q", run.Result.finding.Environment, "production")
		}
	})
}

func TestCaseWithUnroutableClusterIsAnError(t *testing.T) {
	tests := []struct {
		name    string
		labels  map[string]string
		cluster *CaseCluster
		wantErr string
	}{
		{
			name:   "not configured cluster",
			labels: map[string]string{"cluster": "other"},
			cluster: &CaseCluster{
				Name:        "prod-a",
				Environment: "production",
			},
			wantErr: `cluster "other" is not configured`,
		},
		{
			name:   "missing cluster label",
			labels: map[string]string{"env": "production"},
			cluster: &CaseCluster{
				Name:        "prod-a",
				Environment: "production",
			},
			wantErr: "the alert carries none of the cluster labels (cluster)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Case{
				Name:    "unroutable-case",
				Prompt:  "checkout-api is failing",
				Labels:  tt.labels,
				Cluster: tt.cluster,
				Tools:   map[string]string{"pod_status": "checkout-api CrashLoopBackOff"},
			}

			t.Run("Runner", func(t *testing.T) {
				model := &recordingModel{}
				res := (&Runner{Model: model, Log: discardLog()}).runOne(context.Background(), c)
				if res.Pass {
					t.Fatalf("expected failure, got pass: %+v", res)
				}
				if len(model.reqs) != 0 {
					t.Errorf("expected 0 model calls on routing error, got %d", len(model.reqs))
				}
				want := noteInvestigationError + tt.wantErr
				if len(res.Missing) != 1 || res.Missing[0] != want {
					t.Errorf("Result.Missing = %v, want [%q]", res.Missing, want)
				}
			})

			t.Run("ComparisonRunner", func(t *testing.T) {
				model := &recordingModel{}
				runs := (&ComparisonRunner{Model: model, Log: discardLog()}).RunCases(context.Background(), []Case{c}, 1)
				if len(runs) != 1 || len(runs[0].Runs) != 1 {
					t.Fatalf("unexpected RunCases shape: %+v", runs)
				}
				res := runs[0].Runs[0].Result
				if res.Pass {
					t.Fatalf("expected failure, got pass: %+v", res)
				}
				if len(model.reqs) != 0 {
					t.Errorf("expected 0 model calls on routing error, got %d", len(model.reqs))
				}
				want := noteInvestigationError + tt.wantErr
				if len(res.Missing) != 1 || res.Missing[0] != want {
					t.Errorf("Result.Missing = %v, want [%q]", res.Missing, want)
				}
			})
		})
	}
}

func TestOldCaseReplaysUnchanged(t *testing.T) {
	c := loadExampleCase(t, "harbor-chart-bump")
	if c.Cluster != nil || len(c.Labels) != 0 {
		t.Fatalf("expected legacy case without cluster/labels, got cluster=%+v labels=%v", c.Cluster, c.Labels)
	}

	scripted := func() *recordingModel {
		return &recordingModel{
			resp: []providers.CompletionResponse{
				findings("harbor-db stalled after chart bump enabled a database migration"),
			},
		}
	}

	t.Run("Runner", func(t *testing.T) {
		model := scripted()
		res := (&Runner{Model: model, Log: discardLog()}).runOne(context.Background(), c)
		if !res.Pass {
			t.Fatalf("expected pass, got missing=%v overclaimed=%v", res.Missing, res.OverClaimed)
		}
		if len(model.reqs) == 0 {
			t.Fatal("expected model calls, got 0")
		}
		seed := firstUserMessage(model.reqs[0])
		if strings.Contains(seed, "Cluster:") {
			t.Errorf("legacy case seed prompt must not contain Cluster: scope line:\n%s", seed)
		}
		if res.finding == nil {
			t.Fatal("expected res.finding to be populated")
		}
		if res.finding.Cluster != "" {
			t.Errorf("finding.Cluster = %q, want empty", res.finding.Cluster)
		}
	})

	t.Run("ComparisonRunner", func(t *testing.T) {
		model := scripted()
		runs := (&ComparisonRunner{Model: model, Log: discardLog()}).RunCases(context.Background(), []Case{c}, 1)
		if len(runs) != 1 || len(runs[0].Runs) != 1 {
			t.Fatalf("unexpected RunCases shape: %+v", runs)
		}
		res := runs[0].Runs[0].Result
		if !res.Pass {
			t.Fatalf("expected pass, got missing=%v overclaimed=%v", res.Missing, res.OverClaimed)
		}
		if len(model.reqs) == 0 {
			t.Fatal("expected model calls, got 0")
		}
		seed := firstUserMessage(model.reqs[0])
		if strings.Contains(seed, "Cluster:") {
			t.Errorf("legacy case seed prompt must not contain Cluster: scope line:\n%s", seed)
		}
		if res.finding == nil {
			t.Fatal("expected res.finding to be populated")
		}
		if res.finding.Cluster != "" {
			t.Errorf("finding.Cluster = %q, want empty", res.finding.Cluster)
		}
	})
}
