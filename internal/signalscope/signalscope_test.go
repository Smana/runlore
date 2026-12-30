// SPDX-License-Identifier: Apache-2.0

package signalscope_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/Smana/runlore/internal/signalscope"
)

func TestMetricsSelector(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]string
		want string
	}{
		{
			name: "nil map",
			in:   nil,
			want: "",
		},
		{
			name: "empty map",
			in:   map[string]string{},
			want: "",
		},
		{
			name: "single label",
			in:   map[string]string{"cluster": "prod-eu"},
			want: `{cluster="prod-eu"}`,
		},
		{
			name: "multiple labels sorted",
			in:   map[string]string{"region": "eu-west-1", "cluster": "prod-eu", "env": "prod"},
			want: `{cluster="prod-eu",env="prod",region="eu-west-1"}`,
		},
		{
			name: "quoted special characters",
			in:   map[string]string{"cluster": `a"b\c`},
			want: `{cluster="a\"b\\c"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := signalscope.MetricsSelector(tc.in); got != tc.want {
				t.Errorf("MetricsSelector(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestLogsFilter(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]string
		want string
	}{
		{
			name: "nil map",
			in:   nil,
			want: "",
		},
		{
			name: "empty map",
			in:   map[string]string{},
			want: "",
		},
		{
			name: "single label",
			in:   map[string]string{"cluster": "prod-eu"},
			want: `cluster="prod-eu"`,
		},
		{
			name: "multiple labels sorted",
			in:   map[string]string{"region": "eu-west-1", "cluster": "prod-eu", "env": "prod"},
			want: `cluster="prod-eu" env="prod" region="eu-west-1"`,
		},
		{
			name: "quoted special characters",
			in:   map[string]string{"cluster": `a"b c`},
			want: `cluster="a\"b c"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := signalscope.LogsFilter(tc.in); got != tc.want {
				t.Errorf("LogsFilter(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHintLine(t *testing.T) {
	tests := []struct {
		name  string
		scope signalscope.Scope
		want  string
	}{
		{
			name: "both maps with environment",
			scope: signalscope.Scope{
				Cluster:     "prod-eu",
				Environment: "prod",
				Metrics:     map[string]string{"cluster": "prod-eu", "env": "prod"},
				Logs:        map[string]string{"k8s_cluster": "prod-eu"},
			},
			want: `Cluster: prod-eu (environment: prod). Filter every metrics query on {cluster="prod-eu",env="prod"} and every logs query on k8s_cluster="prod-eu".`,
		},
		{
			name: "metrics only",
			scope: signalscope.Scope{
				Cluster:     "prod-eu",
				Environment: "prod",
				Metrics:     map[string]string{"cluster": "prod-eu"},
			},
			want: `Cluster: prod-eu (environment: prod). Filter every metrics query on {cluster="prod-eu"}.`,
		},
		{
			name: "logs only",
			scope: signalscope.Scope{
				Cluster:     "prod-eu",
				Environment: "prod",
				Logs:        map[string]string{"cluster": "prod-eu"},
			},
			want: `Cluster: prod-eu (environment: prod). Filter every logs query on cluster="prod-eu".`,
		},
		{
			name: "neither map",
			scope: signalscope.Scope{
				Cluster:     "prod-eu",
				Environment: "prod",
			},
			want: "Cluster: prod-eu (environment: prod).",
		},
		{
			name: "empty cluster",
			scope: signalscope.Scope{
				Environment: "prod",
				Metrics:     map[string]string{"cluster": "prod-eu"},
				Logs:        map[string]string{"cluster": "prod-eu"},
			},
			want: "",
		},
		{
			name: "empty environment with both maps",
			scope: signalscope.Scope{
				Cluster: "prod-eu",
				Metrics: map[string]string{"cluster": "prod-eu"},
				Logs:    map[string]string{"cluster": "prod-eu"},
			},
			want: `Cluster: prod-eu. Filter every metrics query on {cluster="prod-eu"} and every logs query on cluster="prod-eu".`,
		},
		{
			name: "empty environment with neither map",
			scope: signalscope.Scope{
				Cluster: "prod-eu",
			},
			want: "Cluster: prod-eu.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.scope.HintLine(); got != tc.want {
				t.Errorf("HintLine() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFlag(t *testing.T) {
	tests := []struct {
		name string
		key  string
		seen []string
		want string
		exp  string
	}{
		{
			name: "match only",
			key:  "cluster",
			seen: []string{"prod-eu"},
			want: "prod-eu",
			exp:  "",
		},
		{
			name: "mixed values",
			key:  "cluster",
			seen: []string{"prod-eu", "prod-us"},
			want: "prod-eu",
			exp:  "Note: these results cover cluster=prod-eu, prod-us; this incident is on cluster=prod-eu.",
		},
		{
			name: "other only",
			key:  "cluster",
			seen: []string{"staging"},
			want: "prod-eu",
			exp:  "Note: these results cover cluster=staging; this incident is on cluster=prod-eu.",
		},
		{
			name: "empty seen",
			key:  "cluster",
			seen: nil,
			want: "prod-eu",
			exp:  "",
		},
		{
			name: "duplicates deduplicated",
			key:  "cluster",
			seen: []string{"prod-us", "prod-eu", "prod-us", "prod-eu"},
			want: "prod-eu",
			exp:  "Note: these results cover cluster=prod-eu, prod-us; this incident is on cluster=prod-eu.",
		},
		{
			name: "unsorted values sorted",
			key:  "cluster",
			seen: []string{"z-cluster", "a-cluster", "m-cluster"},
			want: "a-cluster",
			exp:  "Note: these results cover cluster=a-cluster, m-cluster, z-cluster; this incident is on cluster=a-cluster.",
		},
		{
			name: "empty-string elements ignored leaving match only",
			key:  "cluster",
			seen: []string{"", "prod-eu", ""},
			want: "prod-eu",
			exp:  "",
		},
		{
			name: "only empty-string elements",
			key:  "cluster",
			seen: []string{"", ""},
			want: "prod-eu",
			exp:  "",
		},
		{
			name: "empty-string elements ignored with mismatch",
			key:  "cluster",
			seen: []string{"", "prod-us", ""},
			want: "prod-eu",
			exp:  "Note: these results cover cluster=prod-us; this incident is on cluster=prod-eu.",
		},
		{
			name: "empty want",
			key:  "cluster",
			seen: []string{"prod-us"},
			want: "",
			exp:  "",
		},
		{
			name: "empty key",
			key:  "",
			seen: []string{"prod-us"},
			want: "prod-eu",
			exp:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := slices.Clone(tc.seen)
			if got := signalscope.Flag(tc.key, tc.seen, tc.want); got != tc.exp {
				t.Errorf("Flag(%q, %v, %q) = %q, want %q", tc.key, tc.seen, tc.want, got, tc.exp)
			}
			if !slices.Equal(tc.seen, orig) {
				t.Errorf("Flag mutated caller slice: got %v, want %v", tc.seen, orig)
			}
		})
	}
}

func TestWithFrom(t *testing.T) {
	if _, ok := signalscope.From(context.Background()); ok {
		t.Fatal("From(Background) = ok, want false")
	}

	var nilCtx context.Context
	if _, ok := signalscope.From(nilCtx); ok {
		t.Fatal("From(nil) = ok, want false")
	}

	in := signalscope.Scope{
		Cluster:     "prod-eu",
		Environment: "prod",
		Metrics:     map[string]string{"cluster": "prod-eu"},
		Logs:        map[string]string{"k8s_cluster": "prod-eu"},
	}
	ctx := signalscope.With(context.Background(), in)

	// Mutating caller maps after With must not affect stored scope.
	in.Metrics["cluster"] = "mutated"
	in.Logs["k8s_cluster"] = "mutated"

	got, ok := signalscope.From(ctx)
	if !ok {
		t.Fatal("From(ctx) = false, want true")
	}
	if got.Cluster != "prod-eu" || got.Environment != "prod" {
		t.Errorf("got Cluster=%q Environment=%q, want prod-eu/prod", got.Cluster, got.Environment)
	}
	wantMetrics := map[string]string{"cluster": "prod-eu"}
	if !maps.Equal(got.Metrics, wantMetrics) {
		t.Errorf("got Metrics=%v, want %v", got.Metrics, wantMetrics)
	}
	wantLogs := map[string]string{"k8s_cluster": "prod-eu"}
	if !maps.Equal(got.Logs, wantLogs) {
		t.Errorf("got Logs=%v, want %v", got.Logs, wantLogs)
	}

	// Mutating returned maps from From must not affect subsequent From calls.
	got.Metrics["cluster"] = "other"
	got.Logs["k8s_cluster"] = "other"
	got2, ok := signalscope.From(ctx)
	if !ok {
		t.Fatal("second From(ctx) = false, want true")
	}
	if !maps.Equal(got2.Metrics, wantMetrics) || !maps.Equal(got2.Logs, wantLogs) {
		t.Errorf("second From(ctx) saw mutated maps: metrics=%v logs=%v", got2.Metrics, got2.Logs)
	}

	emptyCases := []struct {
		name  string
		scope signalscope.Scope
		want  bool
	}{
		{name: "zero value", scope: signalscope.Scope{}, want: true},
		{name: "environment only", scope: signalscope.Scope{Environment: "prod"}, want: true},
		{name: "cluster set", scope: signalscope.Scope{Cluster: "prod-eu"}, want: false},
		{name: "metrics set", scope: signalscope.Scope{Metrics: map[string]string{"a": "b"}}, want: false},
		{name: "logs set", scope: signalscope.Scope{Logs: map[string]string{"a": "b"}}, want: false},
	}
	for _, tc := range emptyCases {
		t.Run("Empty/"+tc.name, func(t *testing.T) {
			if got := tc.scope.Empty(); got != tc.want {
				t.Errorf("Scope.Empty() = %v, want %v", got, tc.want)
			}
		})
	}
}
