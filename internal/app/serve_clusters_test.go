// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckConfigAcceptsClustersRegistry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfgYAML string
		wantErr string
	}{
		{
			name: "valid single in_cluster entry",
			cfgYAML: `clusters:
  registry:
    - name: platform
      environment: production
      auth:
        type: in_cluster
`,
		},
		{
			name: "valid multi-cluster registry with labels cap and actions",
			cfgYAML: `clusters:
  cluster_labels:
    - cluster
    - k8s_cluster
  max_investigations_per_hour: 10
  registry:
    - name: platform
      environment: production
      auth:
        type: in_cluster
      actions:
        enabled: true
    - name: prod-eu
      environment: production
      server: https://10.0.0.10:6443
      ca_data: |
        -----BEGIN CERTIFICATE-----
        MIIB
        -----END CERTIFICATE-----
      auth:
        type: bearer_token_file
        token_file: /var/run/secrets/prod-eu/token
      max_investigations_per_hour: 4
`,
		},
		{
			name: "invalid duplicate cluster name rejected",
			cfgYAML: `clusters:
  registry:
    - name: platform
      environment: production
      auth:
        type: in_cluster
    - name: platform
      environment: staging
      auth:
        type: in_cluster
`,
			wantErr: "duplicate",
		},
		{
			name: "invalid multiple actions-enabled clusters rejected",
			cfgYAML: `clusters:
  registry:
    - name: prod-a
      environment: production
      auth:
        type: in_cluster
      actions:
        enabled: true
    - name: prod-b
      environment: production
      server: https://10.0.0.10:6443
      ca_data: |
        -----BEGIN CERTIFICATE-----
        MIIB
        -----END CERTIFICATE-----
      auth:
        type: bearer_token_file
        token_file: /var/run/secrets/prod-b/token
      actions:
        enabled: true
`,
			wantErr: "actions.enabled",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "runlore.yaml")
			if err := os.WriteFile(path, []byte(tc.cfgYAML), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			var out bytes.Buffer
			err := CheckConfig(path, &out)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckConfig() unexpected error: %v\noutput:\n%s", err, out.String())
				}
				return
			}
			if err == nil {
				t.Fatalf("CheckConfig() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckConfig() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
