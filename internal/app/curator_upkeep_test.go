// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	github "github.com/Smana/runlore/internal/forge/github"
)

func TestBuildCuratorProposerOnGitHubKeepsTheUpkeepPR(t *testing.T) {
	cfg := forgeConfigured(t)
	cfg.Curate.RejectionWindow = config.Duration(48 * time.Hour)
	cur := BuildCurator(cfg, catalog.NewEmpty(), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if cur == nil {
		t.Fatal("no curator")
	}
	u, ok := cur.Proposer.(*github.Upkeep)
	if !ok || u.Client == nil || u.Entries == nil || u.Window != 48*time.Hour {
		t.Fatalf("proposer = %#v", cur.Proposer)
	}
}

func TestBuildCuratorProposerOnGitLabOnlyLogs(t *testing.T) {
	t.Setenv("TEST_GITLAB_TOKEN", "tok")
	cfg := forgeConfigured(t)
	cfg.Forge.Provider, cfg.Forge.KBRepo, cfg.Forge.GitLab.TokenEnv = "gitlab", "g/kb", "TEST_GITLAB_TOKEN"
	var logged bytes.Buffer
	cur := BuildCurator(cfg, nil, nil, slog.New(slog.NewTextHandler(&logged, nil)))
	if cur == nil || cur.Proposer == nil {
		t.Fatal("no proposer")
	}
	if err := cur.Proposer.ProposeAffected(context.Background(), "incidents/x.md", "apps/tooling"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"new affected resource; not proposed on GitLab", "incidents/x.md", "apps/tooling"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log lacks %q: %s", want, logged.String())
		}
	}
}
