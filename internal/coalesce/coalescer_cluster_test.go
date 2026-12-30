// SPDX-License-Identifier: Apache-2.0

package coalesce

import (
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

func TestCoalescerNeverMergesAcrossClusters(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		req  func(cluster string) investigate.Request
	}{
		{
			name: "correlation_labels",
			cfg:  Config{Debounce: time.Second, CorrelationLabels: []string{"app", "team"}},
			req: func(cluster string) investigate.Request {
				return investigate.Request{
					Title:    "KubePodCrashLooping",
					Workload: providers.Workload{Namespace: "apps", Name: "web"},
					Severity: "warning",
					Cluster:  cluster,
					GroupKey: "gk-shared",
					Labels:   map[string]string{"app": "web", "team": "platform"},
				}
			},
		},
		{
			name: "group_key",
			cfg:  Config{Debounce: time.Second},
			req: func(cluster string) investigate.Request {
				return investigate.Request{
					Title:    "KubePodCrashLooping",
					Workload: providers.Workload{Namespace: "apps", Name: "web"},
					Severity: "warning",
					Cluster:  cluster,
					GroupKey: "gk-shared",
				}
			},
		},
		{
			name: "namespace_and_title",
			cfg:  Config{Debounce: time.Second},
			req: func(cluster string) investigate.Request {
				return investigate.Request{
					Title:    "KubePodCrashLooping",
					Workload: providers.Workload{Namespace: "apps", Name: "web"},
					Severity: "warning",
					Cluster:  cluster,
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			var flushed [][]investigate.Request
			c := New(tc.cfg, func(batch []investigate.Request) {
				flushed = append(flushed, batch)
			})
			c.now = func() time.Time { return now }

			a := tc.req("prod-a")
			b := tc.req("prod-b")
			if ka, kb := c.key(a), c.key(b); ka == kb {
				t.Fatalf("keys across clusters must differ, both = %q", ka)
			}

			c.Add(a)
			c.Add(b)
			now = now.Add(2 * time.Second)
			c.sweep()

			if len(flushed) != 2 {
				t.Fatalf("expected 2 separate investigations across clusters, got %d (%+v)", len(flushed), flushed)
			}
			seen := map[string]int{}
			for _, batch := range flushed {
				if len(batch) != 1 {
					t.Fatalf("expected singleton batch per cluster, got %d alerts", len(batch))
				}
				seen[batch[0].Cluster]++
			}
			if seen["prod-a"] != 1 || seen["prod-b"] != 1 {
				t.Fatalf("expected one batch each for prod-a and prod-b, got %v", seen)
			}
		})
	}
}

func TestCoalescerSingleClusterKeyUnchanged(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		req  investigate.Request
		want string
	}{
		{
			name: "correlation_labels",
			cfg:  Config{CorrelationLabels: []string{"app", "team"}},
			req: investigate.Request{
				Title:    "KubePodCrashLooping",
				Workload: providers.Workload{Namespace: "apps"},
				GroupKey: "gk-1",
				Labels:   map[string]string{"app": "web", "team": "platform"},
			},
			want: "apps/web/platform",
		},
		{
			name: "group_key",
			cfg:  Config{},
			req: investigate.Request{
				Title:    "KubePodCrashLooping",
				Workload: providers.Workload{Namespace: "apps"},
				GroupKey: "gk-1",
			},
			want: "gk-1",
		},
		{
			name: "namespace_and_title",
			cfg:  Config{},
			req: investigate.Request{
				Title:    "KubePodCrashLooping",
				Workload: providers.Workload{Namespace: "apps"},
			},
			want: "apps/KubePodCrashLooping",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New(tc.cfg, nil)
			if got := c.key(tc.req); got != tc.want {
				t.Fatalf("single-cluster key = %q, want %q", got, tc.want)
			}
		})
	}
}
