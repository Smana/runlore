// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"testing"

	"github.com/Smana/runlore/internal/config"
)

func TestFirstLabelValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		keys   []string
		want   string
	}{
		{
			name:   "nil labels",
			labels: nil,
			keys:   []string{"cluster"},
			want:   "",
		},
		{
			name:   "empty keys",
			labels: map[string]string{"cluster": "prod-a"},
			keys:   nil,
			want:   "",
		},
		{
			name:   "first non-empty key wins",
			labels: map[string]string{"cluster": "central", "target_cluster": "prod-a"},
			keys:   []string{"target_cluster", "cluster"},
			want:   "prod-a",
		},
		{
			name:   "skips empty and whitespace-only values",
			labels: map[string]string{"target_cluster": "   ", "alt": "", "cluster": " central "},
			keys:   []string{"target_cluster", "alt", "cluster"},
			want:   "central",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := FirstLabelValue(tc.labels, tc.keys); got != tc.want {
				t.Fatalf("FirstLabelValue(%v, %v) = %q, want %q", tc.labels, tc.keys, got, tc.want)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	t.Parallel()

	prodA := config.ClusterEntry{Name: "prod-a", Environment: "production"}
	central := config.ClusterEntry{Name: "central", Environment: "management"}

	defaultCfg := config.Clusters{
		Registry: []config.ClusterEntry{prodA, central},
	}
	multiLabelCfg := config.Clusters{
		ClusterLabels: []string{"target_cluster", "cluster"},
		Registry:      []config.ClusterEntry{prodA, central},
	}

	tests := []struct {
		name      string
		cfg       config.Clusters
		labels    map[string]string
		wantEntry string
		wantValue string
		wantWhy   Unrouted
	}{
		{
			name:      "default cluster label matches",
			cfg:       defaultCfg,
			labels:    map[string]string{"cluster": "prod-a"},
			wantEntry: "prod-a",
			wantValue: "prod-a",
			wantWhy:   UnroutedNone,
		},
		{
			name:      "first configured label wins",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"cluster": "central", "target_cluster": "prod-a"},
			wantEntry: "prod-a",
			wantValue: "prod-a",
			wantWhy:   UnroutedNone,
		},
		{
			name:      "falls back to second label when first absent",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"cluster": "central"},
			wantEntry: "central",
			wantValue: "central",
			wantWhy:   UnroutedNone,
		},
		{
			name:      "falls back to second label when first empty",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"target_cluster": "", "cluster": "central"},
			wantEntry: "central",
			wantValue: "central",
			wantWhy:   UnroutedNone,
		},
		{
			name:      "falls back to second label when first whitespace",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"target_cluster": "  \t ", "cluster": "central"},
			wantEntry: "central",
			wantValue: "central",
			wantWhy:   UnroutedNone,
		},
		{
			name:      "missing all labels",
			cfg:       multiLabelCfg,
			labels:    map[string]string{},
			wantEntry: "",
			wantValue: "",
			wantWhy:   UnroutedNoLabel,
		},
		{
			name:      "all configured labels empty counts as no label",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"target_cluster": "", "cluster": "   "},
			wantEntry: "",
			wantValue: "",
			wantWhy:   UnroutedNoLabel,
		},
		{
			name:      "unknown cluster fails closed",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"cluster": "staging-b"},
			wantEntry: "",
			wantValue: "staging-b",
			wantWhy:   UnroutedNotConfigured,
		},
		{
			name:      "unknown first label does not fall back to second label",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"target_cluster": "staging-b", "cluster": "central"},
			wantEntry: "",
			wantValue: "staging-b",
			wantWhy:   UnroutedNotConfigured,
		},
		{
			name:      "exact case-sensitive mismatch",
			cfg:       multiLabelCfg,
			labels:    map[string]string{"cluster": "Prod-A"},
			wantEntry: "",
			wantValue: "Prod-A",
			wantWhy:   UnroutedNotConfigured,
		},
		{
			name:      "trimmed label value matches",
			cfg:       defaultCfg,
			labels:    map[string]string{"cluster": " prod-a "},
			wantEntry: "prod-a",
			wantValue: "prod-a",
			wantWhy:   UnroutedNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entry, value, why := Resolve(tc.cfg, tc.labels)
			if why != tc.wantWhy {
				t.Fatalf("Resolve() why = %q, want %q", why, tc.wantWhy)
			}
			if value != tc.wantValue {
				t.Fatalf("Resolve() value = %q, want %q", value, tc.wantValue)
			}
			if entry.Name != tc.wantEntry {
				t.Fatalf("Resolve() entry.Name = %q, want %q", entry.Name, tc.wantEntry)
			}
			if tc.wantWhy == UnroutedNone && entry.Environment == "" {
				t.Fatalf("Resolve() returned empty Environment for matched entry %q", entry.Name)
			}
		})
	}
}
