// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

type countingInv struct{ n int }

func (c *countingInv) Investigate(_ context.Context, _ Request) error { c.n++; return nil }

func workloadNS(ns string) providers.Workload { return providers.Workload{Namespace: ns} }

func TestQueueRateLimitGate(t *testing.T) {
	inv := &countingInv{}
	q, clk, _ := steppedQueue(inv)
	capped(q, clk, 1, time.Hour) // budget 1 per hour

	// Two distinct keys in one window: only one reaches Investigate.
	q.Enqueue(Request{Source: SourceAlert, Title: "A", Workload: workloadNS("a")})
	q.Enqueue(Request{Source: SourceAlert, Title: "B", Workload: workloadNS("b")})
	settle(t, q)
	settle(t, q)

	if inv.n != 1 {
		t.Fatalf("rate limit should allow exactly one investigation, got %d", inv.n)
	}
}

// A request the cap never lets through is eventually removed, without ever running.
func TestQueueRateLimitDrop(t *testing.T) {
	inv := &countingInv{}
	q, clk, gaveUp := steppedQueue(inv)
	capped(q, clk, 1, 30*time.Minute).Allow() // exhaust the single-slot budget

	q.Enqueue(Request{Source: SourceAlert, Title: "drop-me", Workload: workloadNS("ns"), Fingerprint: "f1"})
	settle(t, q)
	clk.advance(29 * time.Minute)
	settle(t, q)
	if len(*gaveUp) != 0 {
		t.Fatalf("given up before max_wait: %v", *gaveUp)
	}
	clk.advance(time.Minute)
	settle(t, q)

	if inv.n != 0 {
		t.Fatalf("dropped investigation must never run; got %d Investigate call(s)", inv.n)
	}
	assertEmpty(t, q)
}
