// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

func TestBuildCuratorScopeEnvironments(t *testing.T) {
	t.Setenv("TEST_GITLAB_TOKEN", "tok")

	tests := []struct {
		name     string
		registry []config.ClusterEntry
		want     bool
	}{
		{
			name:     "single-cluster (empty registry)",
			registry: nil,
			want:     false,
		},
		{
			name: "multi-cluster (non-empty registry)",
			registry: []config.ClusterEntry{{
				Name:        "prod-eu-west",
				Environment: "production",
				Server:      "https://prod.example.com",
				Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
			}},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				Clusters: config.Clusters{Registry: tc.registry},
			}
			cfg.Forge.Provider = "gitlab"
			cfg.Forge.KBRepo = "g/kb"
			cfg.Forge.GitLab.TokenEnv = "TEST_GITLAB_TOKEN"

			cur := BuildCurator(cfg, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if cur == nil {
				t.Fatal("BuildCurator returned nil")
			}
			if cur.ScopeEnvironments != tc.want {
				t.Errorf("ScopeEnvironments = %v, want %v", cur.ScopeEnvironments, tc.want)
			}
		})
	}
}

func TestOnCompletePriorRespectsScope(t *testing.T) {
	found := providers.Investigation{
		Title:       "Harbor down",
		Fingerprint: "fp1",
		TriggerKey:  "k",
		Environment: "production",
		Cluster:     "prod-eu",
		Resource:    providers.Workload{Namespace: "apps", Name: "web"},
		RootCauses:  []providers.Hypothesis{{Summary: "valkey crashed"}},
	}
	dupFP := curator.DupFingerprint(found)

	seedLedger := func(t *testing.T) *outcome.Ledger {
		t.Helper()
		ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
		if err != nil {
			t.Fatalf("new ledger: %v", err)
		}
		if err := ledger.Open(outcome.Event{
			Fingerprint: "fp0", TriggerKey: "k", At: time.Now().Add(-2 * time.Hour),
		}); err != nil {
			t.Fatalf("seed open: %v", err)
		}
		return ledger
	}

	t.Run("staging entry never quoted for production finding", func(t *testing.T) {
		dir := t.TempDir()
		stagingMD := "---\ntype: Incident\ntitle: Staging Harbor\ndescription: d\nresource: apps/web\nenvironments: [staging]\nfingerprint: " + dupFP + "\n---\n## Cause\n\nstaging cause\n\n## Resolution\n\nstaging fix\n"
		if err := os.WriteFile(filepath.Join(dir, "a-staging.md"), []byte(stagingMD), 0o600); err != nil {
			t.Fatal(err)
		}
		cat, err := catalog.New(dir)
		if err != nil {
			t.Fatalf("catalog.New: %v", err)
		}
		sink := &captureNotifier{}
		onInvestigationComplete(context.Background(), found, seedLedger(t), cat, nil,
			notify.NewMulti(discardLog(), sink), nil, nil, nil, discardLog())
		if sink.got.Prior != nil {
			t.Fatalf("Prior = %+v, want nil (staging entry must not be quoted for production)", sink.got.Prior)
		}
	})

	t.Run("staging entry does not shadow production entry sharing fingerprint", func(t *testing.T) {
		dir := t.TempDir()
		stagingMD := "---\ntype: Incident\ntitle: Staging Harbor\ndescription: d\nresource: apps/web\nenvironments: [staging]\nfingerprint: " + dupFP + "\n---\n## Cause\n\nstaging cause\n\n## Resolution\n\nstaging fix\n"
		prodMD := "---\ntype: Incident\ntitle: Prod Harbor\ndescription: d\nresource: apps/web\nenvironments: [production]\nfingerprint: " + dupFP + "\n---\n## Cause\n\nprod cause\n\n## Resolution\n\nprod fix\n"
		if err := os.WriteFile(filepath.Join(dir, "a-staging.md"), []byte(stagingMD), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "z-prod.md"), []byte(prodMD), 0o600); err != nil {
			t.Fatal(err)
		}
		cat, err := catalog.New(dir)
		if err != nil {
			t.Fatalf("catalog.New: %v", err)
		}
		sink := &captureNotifier{}
		onInvestigationComplete(context.Background(), found, seedLedger(t), cat, nil,
			notify.NewMulti(discardLog(), sink), nil, nil, nil, discardLog())
		if sink.got.Prior == nil {
			t.Fatal("Prior = nil, want z-prod.md")
		}
		if sink.got.Prior.EntryPath != "z-prod.md" {
			t.Errorf("Prior.EntryPath = %q, want z-prod.md", sink.got.Prior.EntryPath)
		}
		if !strings.Contains(sink.got.Prior.Cause, "prod cause") {
			t.Errorf("Prior.Cause = %q, want prod cause", sink.got.Prior.Cause)
		}
	})

	t.Run("fallback FindFingerprint filters out-of-scope entry", func(t *testing.T) {
		entry := catalog.Entry{
			Path:         "a-staging.md",
			Environments: []string{"staging"},
			Body:         "## Cause\n\nstaging cause\n\n## Resolution\n\nstaging fix\n",
		}
		sink := &captureNotifier{}
		onInvestigationComplete(context.Background(), found, seedLedger(t), fakePrior{e: entry, ok: true}, nil,
			notify.NewMulti(discardLog(), sink), nil, nil, nil, discardLog())
		if sink.got.Prior != nil {
			t.Fatalf("Prior = %+v, want nil for out-of-scope fallback prior", sink.got.Prior)
		}
	})
}
