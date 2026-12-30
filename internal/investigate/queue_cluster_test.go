// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/ratelimit"
)

func clusterAlert(cluster, title string) Request {
	fp := "fp-" + cluster + "-" + title
	return Request{
		Source:       SourceAlert,
		Cluster:      cluster,
		Title:        title,
		Workload:     providers.Workload{Namespace: "prod", Name: "api"},
		Fingerprint:  fp,
		Fingerprints: []string{fp},
	}
}

func TestQueueKeepsSameAlertOnTwoClusters(t *testing.T) {
	inv := &scriptedInv{}
	q, _, gaveUp := steppedQueue(inv)

	q.Enqueue(clusterAlert("prod-a", "CrashLoopBackOff"))
	q.Enqueue(clusterAlert("prod-b", "CrashLoopBackOff"))
	// Duplicate on the same cluster still coalesces.
	q.Enqueue(clusterAlert("prod-a", "CrashLoopBackOff"))
	settle(t, q)

	if len(*gaveUp) != 0 {
		t.Fatalf("unexpected giveUps: %v", *gaveUp)
	}
	if len(inv.ran) != 2 {
		t.Fatalf("got %d dispatched runs, want 2 (one per cluster)", len(inv.ran))
	}
	clusters := []string{inv.ran[0].Cluster, inv.ran[1].Cluster}
	slices.Sort(clusters)
	if !slices.Equal(clusters, []string{"prod-a", "prod-b"}) {
		t.Fatalf("dispatched clusters = %v, want [prod-a prod-b]", clusters)
	}
	assertEmpty(t, q)
}

func TestQueuePerClusterCapLeavesOthers(t *testing.T) {
	t.Run("nil global cap does not HOL-block and expires capped item", func(t *testing.T) {
		inv := &scriptedInv{}
		q, clk, gaveUp := steppedQueue(inv)
		q.ConfigureRateLimit(nil, 10*time.Minute, nil)
		capA := ratelimit.NewWithClock(1, time.Hour, clk.now)
		capA.Allow() // exhaust cluster a's budget before enqueuing
		q.ConfigureClusterLimits(map[string]*ratelimit.Window{
			"a": capA,
			"b": ratelimit.NewWithClock(2, time.Hour, clk.now),
		})

		// Queue cluster a AHEAD of b (and as critical so before(a, b) is strictly true).
		reqA := clusterAlert("a", "A-capped")
		reqA.Severity = SeverityCritical
		reqB := clusterAlert("b", "B-free")
		q.Enqueue(reqA)
		q.Enqueue(reqB)

		wait := settle(t, q)
		if got := inv.titles(); !slices.Equal(got, []string{"B-free"}) {
			t.Fatalf("ran = %v, want [B-free] (cluster a cap must not HOL-block cluster b)", got)
		}
		if wait != 10*time.Minute {
			t.Fatalf("wait = %s, want 10m until A-capped expires", wait)
		}
		if len(*gaveUp) != 0 {
			t.Fatalf("A-capped given up before maxWait: %v", *gaveUp)
		}

		clk.advance(10*time.Minute - time.Millisecond)
		if w := settle(t, q); w != minBlockedSleep {
			t.Fatalf("wait near expiry = %s, want %s floor", w, minBlockedSleep)
		}
		if len(*gaveUp) != 0 {
			t.Fatalf("A-capped given up early: %v", *gaveUp)
		}

		clk.advance(time.Millisecond)
		if w := settle(t, q); w >= 0 {
			t.Fatalf("after expiry wait = %s, want < 0 (queue empty)", w)
		}
		if !slices.Equal(*gaveUp, []givenUp{{"A-capped", GaveUpNoSlot}}) {
			t.Fatalf("gaveUp = %v, want [{A-capped no_slot}]", *gaveUp)
		}
		assertEmpty(t, q)
	})

	t.Run("blocked cluster does not burn global tokens", func(t *testing.T) {
		inv := &scriptedInv{}
		q, clk, gaveUp := steppedQueue(inv)
		global := capped(q, clk, 1, 10*time.Minute) // single global token
		capA := ratelimit.NewWithClock(1, time.Hour, clk.now)
		capA.Allow() // cluster a is already full
		q.ConfigureClusterLimits(map[string]*ratelimit.Window{
			"a": capA,
			"b": ratelimit.NewWithClock(1, time.Hour, clk.now),
		})

		// Queue cluster a AHEAD of cluster b. If a burned the single global token
		// before checking its own cluster cap, b could not run.
		reqA := clusterAlert("a", "A-capped")
		reqA.Severity = SeverityCritical
		q.Enqueue(reqA)
		q.Enqueue(clusterAlert("b", "B-gets-global"))

		settle(t, q)
		if got := inv.titles(); !slices.Equal(got, []string{"B-gets-global"}) {
			t.Fatalf("ran = %v, want [B-gets-global] (blocked cluster must not burn global token)", got)
		}
		if global.Count() != 1 {
			t.Fatalf("global token count = %d, want 1", global.Count())
		}

		clk.advance(10 * time.Minute)
		settle(t, q)
		if !slices.Equal(*gaveUp, []givenUp{{"A-capped", GaveUpNoSlot}}) {
			t.Fatalf("gaveUp = %v, want [{A-capped no_slot}]", *gaveUp)
		}
		assertEmpty(t, q)
	})
}

func TestQueueGlobalCapStillApplies(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	capped(q, clk, 1, 2*time.Hour)
	q.ConfigureClusterLimits(map[string]*ratelimit.Window{
		"a": ratelimit.NewWithClock(5, time.Hour, clk.now),
		"b": ratelimit.NewWithClock(5, time.Hour, clk.now),
	})

	q.Enqueue(clusterAlert("a", "A"))
	q.Enqueue(clusterAlert("b", "B"))
	if wait := settle(t, q); wait != time.Hour {
		t.Fatalf("wait = %s, want 1h (global cap full)", wait)
	}
	if got := inv.titles(); !slices.Equal(got, []string{"A"}) {
		t.Fatalf("ran = %v, want only [A] under global cap 1/h", got)
	}

	clk.advance(time.Hour)
	settle(t, q)
	if got := inv.titles(); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("ran after window = %v, want [A B]", got)
	}
	if len(*gaveUp) != 0 {
		t.Fatalf("unexpected giveUps: %v", *gaveUp)
	}
	assertEmpty(t, q)
}

func TestQueueDoesNotRetryErrClusterNotConfigured(t *testing.T) {
	inv := &scriptedInv{
		on: func(context.Context, Request) error {
			return fmt.Errorf("%w: %q", ErrClusterNotConfigured, "ghost")
		},
	}
	q, clk, gaveUp := steppedQueue(inv)

	q.Enqueue(clusterAlert("ghost", "PodCrash"))
	settle(t, q)
	clk.advance(time.Hour)
	settle(t, q)

	if len(inv.ran) != 1 {
		t.Fatalf("Investigate calls = %d, want 1 (zero retries on ErrClusterNotConfigured)", len(inv.ran))
	}
	if !slices.Equal(*gaveUp, []givenUp{{"PodCrash", GaveUpClusterNotConfigured}}) {
		t.Fatalf("gaveUp = %v, want [{PodCrash cluster_not_configured}]", *gaveUp)
	}
	assertEmpty(t, q)
}

func TestQueuePerClusterCapZeroMaxWaitWaitsForWindow(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	// Do not call ConfigureRateLimit: q.maxWait stays 0 (no expiry bound).
	capA := ratelimit.NewWithClock(1, time.Hour, clk.now)
	capA.Allow() // exhaust cluster a's budget before enqueuing
	q.ConfigureClusterLimits(map[string]*ratelimit.Window{
		"a": capA,
	})

	q.Enqueue(clusterAlert("a", "A-waits"))

	wait := settle(t, q)
	if wait != time.Hour {
		t.Fatalf("wait = %s, want 1h (cluster window NextFree)", wait)
	}
	if len(inv.ran) != 0 {
		t.Fatalf("ran = %v, want none while cluster window is full", inv.titles())
	}
	if len(*gaveUp) != 0 {
		t.Fatalf("A-waits must not be dropped when maxWait == 0: %v", *gaveUp)
	}

	clk.advance(time.Hour)
	settle(t, q)
	if got := inv.titles(); !slices.Equal(got, []string{"A-waits"}) {
		t.Fatalf("ran after window = %v, want [A-waits]", got)
	}
	if len(*gaveUp) != 0 {
		t.Fatalf("unexpected giveUps: %v", *gaveUp)
	}
	assertEmpty(t, q)
}
