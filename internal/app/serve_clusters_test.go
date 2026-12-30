// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/config"
)

func TestServeRefusesRegistryUntilRouting(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     *config.Config
		wantErr string
	}{
		{
			name: "nil config",
			cfg:  nil,
		},
		{
			name: "empty registry",
			cfg:  &config.Config{},
		},
		{
			name: "one registered cluster",
			cfg: &config.Config{
				Clusters: config.Clusters{
					Registry: []config.ClusterEntry{
						{
							Name:        "prod-a",
							Environment: "production",
							Auth:        config.ClusterAuth{Type: config.ClusterAuthInCluster},
						},
					},
				},
			},
			wantErr: "lore serve does not route alerts across clusters yet",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := checkServeClusters(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkServeClusters() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkServeClusters() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkServeClusters() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestCheckConfigRefusesClustersRegistry(t *testing.T) {
	t.Parallel()

	cfgYAML := `clusters:
  registry:
    - name: platform
      environment: production
      auth:
        type: in_cluster
`
	path := filepath.Join(t.TempDir(), "runlore.yaml")
	if err := os.WriteFile(path, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out bytes.Buffer
	err := CheckConfig(path, &out)
	if err == nil {
		t.Fatal("CheckConfig() = nil, want error refusing clusters.registry")
	}
	const want = "lore serve does not route alerts across clusters yet"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("CheckConfig() error = %q, want substring %q", err.Error(), want)
	}
}
