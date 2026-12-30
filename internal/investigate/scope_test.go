// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"testing"

	"github.com/Smana/runlore/internal/catalog"
)

func TestEntryInScope(t *testing.T) {
	tests := []struct {
		name        string
		entry       catalog.Entry
		environment string
		cluster     string
		want        bool
	}{
		{
			name:        "unscoped entry matches populated incident",
			entry:       catalog.Entry{},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        true,
		},
		{
			name:        "unscoped entry matches empty incident",
			entry:       catalog.Entry{},
			environment: "",
			cluster:     "",
			want:        true,
		},
		{
			name:        "env-scoped matches matching environment",
			entry:       catalog.Entry{Environments: []string{"production", "staging"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        true,
		},
		{
			name:        "env-scoped rejects different environment",
			entry:       catalog.Entry{Environments: []string{"staging"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        false,
		},
		{
			name:        "env-scoped rejects empty incident environment",
			entry:       catalog.Entry{Environments: []string{"production"}},
			environment: "",
			cluster:     "prod-eu-west",
			want:        false,
		},
		{
			name:        "env-scoped is case-sensitive",
			entry:       catalog.Entry{Environments: []string{"production"}},
			environment: "Production",
			cluster:     "prod-eu-west",
			want:        false,
		},
		{
			name:        "cluster-scoped matches matching cluster",
			entry:       catalog.Entry{Clusters: []string{"prod-eu-west"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        true,
		},
		{
			name:        "cluster-scoped rejects different cluster",
			entry:       catalog.Entry{Clusters: []string{"prod-us-east"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        false,
		},
		{
			name:        "cluster-scoped rejects empty incident cluster",
			entry:       catalog.Entry{Clusters: []string{"prod-eu-west"}},
			environment: "production",
			cluster:     "",
			want:        false,
		},
		{
			name:        "both env and cluster match",
			entry:       catalog.Entry{Environments: []string{"production"}, Clusters: []string{"prod-eu-west"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        true,
		},
		{
			name:        "both set rejects when cluster misses",
			entry:       catalog.Entry{Environments: []string{"production"}, Clusters: []string{"prod-us-east"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        false,
		},
		{
			name:        "both set rejects when environment misses",
			entry:       catalog.Entry{Environments: []string{"staging"}, Clusters: []string{"prod-eu-west"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := entryInScope(tc.entry, tc.environment, tc.cluster); got != tc.want {
				t.Errorf("entryInScope(%q, %q) = %v, want %v", tc.environment, tc.cluster, got, tc.want)
			}
		})
	}
}

func TestScopeNote(t *testing.T) {
	tests := []struct {
		name        string
		entry       catalog.Entry
		environment string
		cluster     string
		want        string
	}{
		{
			name:        "unscoped entry produces empty note",
			entry:       catalog.Entry{},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "",
		},
		{
			name:        "in-scope env entry produces empty note",
			entry:       catalog.Entry{Environments: []string{"production"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "",
		},
		{
			name:        "in-scope cluster entry produces empty note",
			entry:       catalog.Entry{Clusters: []string{"prod-eu-west"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "",
		},
		{
			name:        "in-scope both entry produces empty note",
			entry:       catalog.Entry{Environments: []string{"production"}, Clusters: []string{"prod-eu-west"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "",
		},
		{
			name:        "env-only mismatch",
			entry:       catalog.Entry{Environments: []string{"staging"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "scope: environments=staging; this incident: production (does not match)",
		},
		{
			name:        "env-only mismatch with multiple environments",
			entry:       catalog.Entry{Environments: []string{"staging", "dev"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "scope: environments=staging,dev; this incident: production (does not match)",
		},
		{
			name:        "env-only mismatch with empty incident environment",
			entry:       catalog.Entry{Environments: []string{"staging"}},
			environment: "",
			cluster:     "prod-eu-west",
			want:        "scope: environments=staging; this incident: unknown (does not match)",
		},
		{
			name:        "cluster-only mismatch",
			entry:       catalog.Entry{Clusters: []string{"prod-us-east"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "scope: clusters=prod-us-east; this incident: prod-eu-west (does not match)",
		},
		{
			name:        "cluster-only mismatch with empty incident cluster",
			entry:       catalog.Entry{Clusters: []string{"prod-us-east"}},
			environment: "production",
			cluster:     "",
			want:        "scope: clusters=prod-us-east; this incident: unknown (does not match)",
		},
		{
			name:        "both-set mismatch",
			entry:       catalog.Entry{Environments: []string{"production"}, Clusters: []string{"prod-us-east"}},
			environment: "production",
			cluster:     "prod-eu-west",
			want:        "scope: environments=production, clusters=prod-us-east; this incident: environment=production, cluster=prod-eu-west (does not match)",
		},
		{
			name:        "both-set mismatch with empty incident env and cluster",
			entry:       catalog.Entry{Environments: []string{"production"}, Clusters: []string{"prod-us-east"}},
			environment: "",
			cluster:     "",
			want:        "scope: environments=production, clusters=prod-us-east; this incident: environment=unknown, cluster=unknown (does not match)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := scopeNote(tc.entry, tc.environment, tc.cluster); got != tc.want {
				t.Errorf("scopeNote(%q, %q) = %q, want %q", tc.environment, tc.cluster, got, tc.want)
			}
		})
	}
}
