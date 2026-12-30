// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestScopeValidation(t *testing.T) {
	clusterWithScope := func(scope ClusterScopeLabels) Clusters {
		return Clusters{
			Registry: []ClusterEntry{
				{
					Name:        "prod-a",
					Environment: "prod",
					Auth:        ClusterAuth{Type: ClusterAuthInCluster},
					Scope:       scope,
				},
			},
		}
	}

	tests := []struct {
		name     string
		metrics  MetricsConfig
		logs     LogsConfig
		clusters Clusters
		wantErr  string
	}{
		{
			name: "default empty",
		},
		{
			name:    "metrics scope hint",
			metrics: MetricsConfig{Scope: ScopeHint},
		},
		{
			name:    "metrics scope enforce without flavor",
			metrics: MetricsConfig{Scope: ScopeEnforce},
			wantErr: "metrics.scope: enforce needs metrics.flavor: victoriametrics (Prometheus ignores extra_label, so the scope would not apply)",
		},
		{
			name: "metrics scope enforce with prometheus flavor",
			metrics: MetricsConfig{
				Flavor: MetricsFlavorPrometheus,
				Scope:  ScopeEnforce,
			},
			wantErr: "metrics.scope: enforce needs metrics.flavor: victoriametrics (Prometheus ignores extra_label, so the scope would not apply)",
		},
		{
			name: "metrics scope enforce with victoriametrics flavor",
			metrics: MetricsConfig{
				Flavor: MetricsFlavorVictoriaMetric,
				Scope:  ScopeEnforce,
			},
		},
		{
			name:    "metrics scope bogus",
			metrics: MetricsConfig{Scope: "bogus"},
			wantErr: "metrics.scope",
		},
		{
			name: "metrics scope enforce with valid prometheus label key",
			metrics: MetricsConfig{
				Flavor: MetricsFlavorVictoriaMetric,
				Scope:  ScopeEnforce,
			},
			clusters: clusterWithScope(ClusterScopeLabels{
				Metrics: map[string]string{"k8s_cluster": "prod-a"},
			}),
		},
		{
			name: "metrics scope enforce rejects key containing equals",
			metrics: MetricsConfig{
				Flavor: MetricsFlavorVictoriaMetric,
				Scope:  ScopeEnforce,
			},
			clusters: clusterWithScope(ClusterScopeLabels{
				Metrics: map[string]string{"cluster=prod": "prod-a"},
			}),
			wantErr: "clusters.registry[0].scope.metrics",
		},
		{
			name: "metrics scope enforce rejects invalid prometheus label key",
			metrics: MetricsConfig{
				Flavor: MetricsFlavorVictoriaMetric,
				Scope:  ScopeEnforce,
			},
			clusters: clusterWithScope(ClusterScopeLabels{
				Metrics: map[string]string{"k8s.cluster": "prod-a"},
			}),
			wantErr: "clusters.registry[0].scope.metrics",
		},
		{
			name: "logs scope hint",
			logs: LogsConfig{Scope: ScopeHint},
		},
		{
			name: "logs scope enforce",
			logs: LogsConfig{Scope: ScopeEnforce},
		},
		{
			name:    "logs scope bogus",
			logs:    LogsConfig{Scope: "bogus"},
			wantErr: "logs.scope",
		},
		{
			name: "logs scope enforce loki with valid label key",
			logs: LogsConfig{
				Provider: LogsProviderLoki,
				Scope:    ScopeEnforce,
			},
			clusters: clusterWithScope(ClusterScopeLabels{
				Logs: map[string]string{"k8s_cluster": "prod-a"},
			}),
		},
		{
			name: "logs scope enforce loki rejects invalid label key",
			logs: LogsConfig{
				Provider: LogsProviderLoki,
				Scope:    ScopeEnforce,
			},
			clusters: clusterWithScope(ClusterScopeLabels{
				Logs: map[string]string{"kubernetes.cluster": "prod-a"},
			}),
			wantErr: "clusters.registry[0].scope.logs",
		},
		{
			name: "logs scope enforce elasticsearch allows dotted field key",
			logs: LogsConfig{
				Provider: LogsProviderElasticsearch,
				Scope:    ScopeEnforce,
			},
			clusters: clusterWithScope(ClusterScopeLabels{
				Logs: map[string]string{"kubernetes.cluster": "prod-a"},
			}),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{
				Metrics:  tc.metrics,
				Logs:     tc.logs,
				Clusters: tc.clusters,
			}
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
