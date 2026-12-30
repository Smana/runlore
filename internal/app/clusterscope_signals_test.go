// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"maps"
	"testing"

	"github.com/Smana/runlore/internal/config"
)

// TestClusterScopeSignals verifies that BuildClusterScope leaves Signals empty in
// single-cluster mode and populates cluster, environment, default, and custom
// metrics/logs label maps in multi-cluster mode.
func TestClusterScopeSignals(t *testing.T) {
	tests := []struct {
		name        string
		target      clusterTarget
		wantEmpty   bool
		wantCluster string
		wantEnv     string
		wantMetrics map[string]string
		wantLogs    map[string]string
	}{
		{
			name:      "single-cluster leaves signals empty",
			target:    singleClusterTarget(nil, nil),
			wantEmpty: true,
		},
		{
			name: "multi-cluster defaults metrics and logs to cluster name",
			target: clusterTarget{
				Entry: config.ClusterEntry{
					Name:        "prod-eu",
					Environment: "prod",
				},
			},
			wantEmpty:   false,
			wantCluster: "prod-eu",
			wantEnv:     "prod",
			wantMetrics: map[string]string{"cluster": "prod-eu"},
			wantLogs:    map[string]string{"cluster": "prod-eu"},
		},
		{
			name: "multi-cluster uses custom metrics and logs scope maps",
			target: clusterTarget{
				Entry: config.ClusterEntry{
					Name:        "prod-us",
					Environment: "prod",
					Scope: config.ClusterScopeLabels{
						Metrics: map[string]string{"k8s_cluster": "us-east-1", "env": "prod"},
						Logs:    map[string]string{"cluster_name": "us-east-1"},
					},
				},
			},
			wantEmpty:   false,
			wantCluster: "prod-us",
			wantEnv:     "prod",
			wantMetrics: map[string]string{"k8s_cluster": "us-east-1", "env": "prod"},
			wantLogs:    map[string]string{"cluster_name": "us-east-1"},
		},
		{
			name: "multi-cluster custom metrics with default logs",
			target: clusterTarget{
				Entry: config.ClusterEntry{
					Name:        "staging-a",
					Environment: "staging",
					Scope: config.ClusterScopeLabels{
						Metrics: map[string]string{"cluster_id": "stg-01"},
					},
				},
			},
			wantEmpty:   false,
			wantCluster: "staging-a",
			wantEnv:     "staging",
			wantMetrics: map[string]string{"cluster_id": "stg-01"},
			wantLogs:    map[string]string{"cluster": "staging-a"},
		},
	}

	cfg := &config.Config{}
	ctx := context.Background()
	log := discardLog()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc, _ := BuildClusterScope(ctx, cfg, tc.target, nil, nil, log)
			if got := sc.Signals.Empty(); got != tc.wantEmpty {
				t.Fatalf("Signals.Empty() = %v, want %v (signals=%+v)", got, tc.wantEmpty, sc.Signals)
			}
			if sc.Signals.Cluster != tc.wantCluster {
				t.Errorf("Signals.Cluster = %q, want %q", sc.Signals.Cluster, tc.wantCluster)
			}
			if sc.Signals.Environment != tc.wantEnv {
				t.Errorf("Signals.Environment = %q, want %q", sc.Signals.Environment, tc.wantEnv)
			}
			if !maps.Equal(sc.Signals.Metrics, tc.wantMetrics) {
				t.Errorf("Signals.Metrics = %v, want %v", sc.Signals.Metrics, tc.wantMetrics)
			}
			if !maps.Equal(sc.Signals.Logs, tc.wantLogs) {
				t.Errorf("Signals.Logs = %v, want %v", sc.Signals.Logs, tc.wantLogs)
			}
		})
	}
}
