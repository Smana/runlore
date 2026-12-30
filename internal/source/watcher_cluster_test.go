// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/trigger"
)

func TestWatcherDedupKeyIncludesCluster(t *testing.T) {
	t.Run("distinct clusters with same workload both admitted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		reqA := investigate.Request{
			Title:       "fail prod-a",
			Cluster:     "prod-a",
			Workload:    workload("payments", "api"),
			Fingerprint: "fp-a",
		}
		reqB := investigate.Request{
			Title:       "fail prod-b",
			Cluster:     "prod-b",
			Workload:    workload("payments", "api"),
			Fingerprint: "fp-b",
		}

		enq := newChanEnq(2)
		dedup := trigger.NewDeduper(time.Minute)

		RunWatcher(ctx, "gitops-a", fakeWatcher{items: []investigate.Request{reqA}}, enq, dedup, nil, nil)
		RunWatcher(ctx, "gitops-b", fakeWatcher{items: []investigate.Request{reqB}}, enq, dedup, nil, nil)

		if !enq.wait(2 * time.Second) {
			t.Fatalf("timed out waiting for 2 enqueues; got %d: %+v", len(enq.Reqs()), enq.Reqs())
		}
		reqs := enq.Reqs()
		if len(reqs) != 2 {
			t.Fatalf("want 2 enqueued (distinct clusters), got %d: %+v", len(reqs), reqs)
		}
		seen := map[string]bool{}
		for _, r := range reqs {
			seen[r.Cluster] = true
		}
		if !seen["prod-a"] || !seen["prod-b"] {
			t.Fatalf("want both prod-a and prod-b admitted, got clusters %v", seen)
		}
	})

	t.Run("same workload twice on same cluster is deduped", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		req1 := investigate.Request{
			Title:       "fail 1",
			Cluster:     "prod-a",
			Workload:    workload("payments", "api"),
			Fingerprint: "fp-1",
		}
		req2 := investigate.Request{
			Title:       "fail 2",
			Cluster:     "prod-a",
			Workload:    workload("payments", "api"),
			Fingerprint: "fp-2",
		}

		enq := newChanEnq(1)
		dedup := trigger.NewDeduper(time.Minute)

		RunWatcher(ctx, "gitops-a", fakeWatcher{items: []investigate.Request{req1, req2}}, enq, dedup, nil, nil)

		if !enq.wait(2 * time.Second) {
			t.Fatal("timed out waiting for enqueue")
		}
		time.Sleep(20 * time.Millisecond)

		reqs := enq.Reqs()
		if len(reqs) != 1 {
			t.Fatalf("want 1 enqueued (same cluster deduped), got %d: %+v", len(reqs), reqs)
		}
		if reqs[0].Fingerprint != "fp-1" {
			t.Fatalf("want first request fp-1, got %q", reqs[0].Fingerprint)
		}
	})

	t.Run("single-cluster empty cluster still dedups ns/name", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		req1 := investigate.Request{
			Title:       "legacy 1",
			Workload:    workload("payments", "api"),
			Fingerprint: "fp-legacy-1",
		}
		req2 := investigate.Request{
			Title:       "legacy 2",
			Workload:    workload("payments", "api"),
			Fingerprint: "fp-legacy-2",
		}

		if got := watcherDedupKey(req1); got != "payments/api" {
			t.Fatalf("watcherDedupKey(empty cluster) = %q, want %q", got, "payments/api")
		}

		enq := newChanEnq(1)
		dedup := trigger.NewDeduper(time.Minute)

		RunWatcher(ctx, "gitops", fakeWatcher{items: []investigate.Request{req1, req2}}, enq, dedup, nil, nil)

		if !enq.wait(2 * time.Second) {
			t.Fatal("timed out waiting for enqueue")
		}
		time.Sleep(20 * time.Millisecond)

		reqs := enq.Reqs()
		if len(reqs) != 1 {
			t.Fatalf("want 1 enqueued (single-cluster dedup), got %d: %+v", len(reqs), reqs)
		}
	})
}

func TestRunWatcherUsesPerClusterDebouncer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var checksA, checksB atomic.Int32
	debA := investigate.NewDebouncer(10*time.Millisecond, func(_ context.Context, _ providers.Workload) (bool, error) {
		checksA.Add(1)
		return true, nil // still failing on prod-a -> enqueue
	}, nil)
	debB := investigate.NewDebouncer(10*time.Millisecond, func(_ context.Context, _ providers.Workload) (bool, error) {
		checksB.Add(1)
		return false, nil // cleared on prod-b -> drop transient
	}, nil)

	reqA := investigate.Request{
		Title:       "persistent failure",
		Cluster:     "prod-a",
		Workload:    workload("default", "web"),
		Fingerprint: "fp-a",
	}
	reqB := investigate.Request{
		Title:       "transient failure",
		Cluster:     "prod-b",
		Workload:    workload("default", "web"),
		Fingerprint: "fp-b",
	}

	enq := newChanEnq(1)
	dedup := trigger.NewDeduper(time.Minute)

	RunWatcher(ctx, "gitops-prod-a", fakeWatcher{items: []investigate.Request{reqA}}, enq, dedup, debA, nil)
	RunWatcher(ctx, "gitops-prod-b", fakeWatcher{items: []investigate.Request{reqB}}, enq, dedup, debB, nil)

	if !enq.wait(2 * time.Second) {
		t.Fatal("timed out waiting for prod-a debounced enqueue")
	}
	// Wait past prod-b's debounce window so its re-check finishes and would have
	// enqueued if it had wrongly used debA.
	time.Sleep(40 * time.Millisecond)

	if got := checksA.Load(); got != 1 {
		t.Fatalf("prod-a debouncer check count = %d, want 1", got)
	}
	if got := checksB.Load(); got != 1 {
		t.Fatalf("prod-b debouncer check count = %d, want 1", got)
	}
	reqs := enq.Reqs()
	if len(reqs) != 1 {
		t.Fatalf("want only prod-a enqueued, got %d: %+v", len(reqs), reqs)
	}
	if reqs[0].Cluster != "prod-a" {
		t.Fatalf("enqueued cluster = %q, want %q", reqs[0].Cluster, "prod-a")
	}
}
