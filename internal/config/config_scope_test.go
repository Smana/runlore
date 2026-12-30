// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestScopeValidation(t *testing.T) {
	tests := []struct {
		name    string
		metrics MetricsConfig
		logs    LogsConfig
		wantErr string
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
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{
				Metrics: tc.metrics,
				Logs:    tc.logs,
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
