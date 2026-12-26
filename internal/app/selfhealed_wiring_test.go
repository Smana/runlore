// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

// Unwired, a self-healed incident is filed at once and nothing says so.
func TestBuildInvestigatorHoldsBackASelfHealedIncident(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	t.Setenv("KB_TOKEN", "t")
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("a held-back incident must write nothing to the forge: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer forge.Close()
	cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
	cfg.Forge.Provider, cfg.Forge.KBRepo = "gitlab", "g/kb"
	cfg.Forge.GitLab.BaseURL, cfg.Forge.GitLab.TokenEnv = forge.URL, "KB_TOKEN"
	cfg.Forge.DedupBackend = "model"
	config.ApplyDefaults(cfg)
	ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	deps := BuildDeps(context.Background(), cfg, nil, nil, ledger, discardLog())
	inv, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, ledger, nil, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	inv.(*investigate.LoopInvestigator).OnComplete(providers.Investigation{
		Title: "t", Verified: true, Confidence: 0.9, SelfHealed: true,
		Resource:   providers.Workload{Namespace: "infra", Name: "karpenter"},
		RootCauses: []providers.Hypothesis{{Summary: "a blip", Evidence: []string{"e"}, SuggestedAction: "wait"}},
	})
	if got := ledger.UnfiledSince(time.Now().Add(-time.Minute)); len(got) != 1 || got[0].Cause != "a blip" {
		t.Fatalf("unfiled = %+v, want the held cause", got)
	}
}
