// SPDX-License-Identifier: Apache-2.0

package app

import (
	"io"
	"log/slog"
	"testing"

	"github.com/Smana/runlore/internal/config"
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
