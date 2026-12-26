// SPDX-License-Identifier: Apache-2.0

package app

import (
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curate"
	"github.com/Smana/runlore/internal/samecause"
)

// Which comparer each dedup_backend wires, and that bm25 and every unusable setting
// keep the bm25 gate (a nil Comparer).
func TestBuildCuratorComparer(t *testing.T) {
	t.Setenv("TEST_GITLAB_TOKEN", "tok")
	jev := config.DecisionModel{Enabled: true, Provider: "typesafe", BaseURL: "https://api.typesafe.ai", Model: "jev-latest"}
	for name, tc := range map[string]struct {
		backend  string
		model    config.Model
		decision config.DecisionModel
		want     string // "", "llm" or "decision"
	}{
		"bm25":                         {backend: "bm25", model: config.Model{Provider: "anthropic", Model: "m"}, decision: jev},
		"model":                        {backend: "model", model: config.Model{Provider: "anthropic", Model: "m"}, want: "llm"},
		"model on the verify tier":     {backend: "model", model: config.Model{Provider: "anthropic", Model: "m", Verify: &config.ModelOverride{Model: "small"}}, want: "llm"},
		"model without a model":        {backend: "model"},
		"jev":                          {backend: "jev", decision: jev, want: "decision"},
		"jev without a usable decider": {backend: "jev", model: config.Model{Provider: "anthropic", Model: "m"}},
	} {
		cfg := &config.Config{Model: tc.model, DecisionModel: tc.decision}
		cfg.Forge.Provider, cfg.Forge.KBRepo, cfg.Forge.GitLab.TokenEnv = "gitlab", "g/kb", "TEST_GITLAB_TOKEN"
		cfg.Forge.DedupBackend = tc.backend
		cfg.Curate.RejectionWindow = config.Duration(time.Hour)
		cfg.Forge.DedupSkipAbove, cfg.Forge.DedupAnnotateAbove = 0.9, 0.5
		cur := BuildCurator(cfg, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if cur == nil {
			t.Fatalf("%s: no curator", name)
		}
		got := ""
		switch cur.Comparer.(type) {
		case samecause.LLM:
			got = "llm"
		case samecause.Decision:
			got = "decision"
		}
		if got != tc.want {
			t.Errorf("%s: comparer = %q, want %q", name, got, tc.want)
		}
		// The two passes that close PRs run only where nothing compares causes.
		var closers []string
		for _, p := range BuildCurateAgent(cfg, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).Passes {
			switch p.(type) {
			case curate.Suppress:
				closers = append(closers, "suppress")
			case curate.Dedup:
				closers = append(closers, "dedup")
			}
		}
		if bm25 := tc.want == ""; bm25 != slices.Equal(closers, []string{"suppress", "dedup"}) || !bm25 && len(closers) != 0 {
			t.Errorf("%s: closing passes = %v", name, closers)
		}
		if cur.RejectionWindow != time.Hour {
			t.Errorf("%s: rejection window = %v", name, cur.RejectionWindow)
		}
		if tc.want != "" && (cur.DedupSkipAbove != 0.9 || cur.DedupAnnotateAbove != 0.5) {
			t.Errorf("%s: bars = %v/%v", name, cur.DedupSkipAbove, cur.DedupAnnotateAbove)
		}
	}
}
