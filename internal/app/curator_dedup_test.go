// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"io"
	"log/slog"
	"slices"
	"strings"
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

// A tuned dup_score does nothing once causes are compared, and says so once; the default
// value and the bm25 gate stay silent.
func TestDupScoreIgnoredWarning(t *testing.T) {
	t.Setenv("TEST_GITLAB_TOKEN", "tok")
	for name, tc := range map[string]struct {
		backend string
		score   float64
		want    int
	}{
		"tuned, by default":   {score: 0.5, want: 1},
		"tuned, with model":   {backend: "model", score: 0.5, want: 1},
		"tuned, with bm25":    {backend: "bm25", score: 0.5},
		"default, with model": {backend: "model"},
	} {
		cfg := &config.Config{Model: config.Model{Provider: "anthropic", Model: "m"}}
		cfg.Forge.Provider, cfg.Forge.KBRepo, cfg.Forge.GitLab.TokenEnv = "gitlab", "g/kb", "TEST_GITLAB_TOKEN"
		cfg.Forge.DedupBackend, cfg.Forge.DupScore = tc.backend, tc.score
		config.ApplyDefaults(cfg)
		var out bytes.Buffer
		if BuildCurator(cfg, nil, nil, slog.New(slog.NewTextHandler(&out, nil))) == nil {
			t.Fatalf("%s: no curator", name)
		}
		if got := strings.Count(out.String(), "forge.dup_score is not used"); got != tc.want {
			t.Errorf("%s: %d warnings, want %d\n%s", name, got, tc.want, out.String())
		}
	}
}

// The start-up line names the gate that runs and its bars, and nothing of the other gate:
// a dup_score in it reads as the threshold in force.
func TestCuratorStartupLineNamesTheGate(t *testing.T) {
	t.Setenv("TEST_GITLAB_TOKEN", "tok")
	model := config.Model{Provider: "anthropic", Model: "m"}
	for name, tc := range map[string]struct {
		backend string
		model   config.Model
		want    string
		not     string
	}{
		"by default":             {model: model, want: "dedup_backend=model dedup_skip_above=0.85 dedup_annotate_above=0.5", not: "dup_score="},
		"bm25":                   {backend: "bm25", model: model, want: "dedup_backend=bm25 dup_score=5", not: "dedup_skip_above="},
		"model, none configured": {backend: "model", want: "dedup_backend=bm25 dup_score=5", not: "dedup_skip_above="},
	} {
		cfg := &config.Config{Model: tc.model}
		cfg.Forge.Provider, cfg.Forge.KBRepo, cfg.Forge.GitLab.TokenEnv = "gitlab", "g/kb", "TEST_GITLAB_TOKEN"
		cfg.Forge.DedupBackend = tc.backend
		config.ApplyDefaults(cfg)
		var out bytes.Buffer
		BuildCurator(cfg, nil, nil, slog.New(slog.NewTextHandler(&out, nil)))
		var line string
		for l := range strings.Lines(out.String()) {
			if strings.Contains(l, "curator enabled") {
				line = l
			}
		}
		if !strings.Contains(line, tc.want) || strings.Contains(line, tc.not) {
			t.Errorf("%s: line = %q, want %q and no %q", name, line, tc.want, tc.not)
		}
	}
}
