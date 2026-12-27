// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/coalesce"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

// runs records the investigations the queue starts.
type runs struct{ ch chan string }

func (r runs) Investigate(_ context.Context, req investigate.Request) error {
	r.ch <- req.Fingerprint
	return nil
}

// rig is the real pipeline, coalescer and queue. The queue is only run by drain, so a
// request waits in it for as long as the test needs.
type rig struct {
	p       *Pipeline
	q       *investigate.Queue
	cz      *coalesce.Coalescer
	ran     runs
	flushed []string // fingerprint of each batch the coalescer sent on
}

func newRig(cancelOn bool) *rig {
	cfg := matchAllCfg()
	cfg.Triggers.Incidents.CancelQueuedOnResolve = ptr(cancelOn)
	r := &rig{ran: runs{ch: make(chan string, 64)}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.q = investigate.NewQueue(r.ran, log)
	r.cz = coalesce.New(coalesce.Config{Debounce: time.Hour, MaxBatch: 100, Cooldown: 10 * time.Minute},
		func(batch []investigate.Request) {
			r.flushed = append(r.flushed, batch[0].Fingerprint)
			r.q.Enqueue(batch[0])
		})
	r.p = NewPipeline(cfg, r.cz, nil, log).WithCanceller(r.q).WithGroup(r.cz)
	return r
}

func (r *rig) fire(fps ...string) {
	res := DecodeResult{}
	for _, fp := range fps {
		res.Requests = append(res.Requests, investigate.Request{
			Source: investigate.SourceAlert, Title: "PodDown", Severity: "critical", GroupKey: "GK",
			Workload: providers.Workload{Namespace: "apps", Name: fp}, Fingerprint: fp,
		})
	}
	r.p.Ingest(context.Background(), MatchGated, res)
}

func (r *rig) resolve(fps ...string) {
	res := DecodeResult{}
	for _, fp := range fps {
		res.Resolved = append(res.Resolved, Resolution{Fingerprint: fp, At: time.Now()})
	}
	r.p.Ingest(context.Background(), MatchGated, res)
}

// drain runs the queue until it has started everything that waits, and returns what ran.
// A marker that is not critical and was queued last is started last.
func (r *rig) drain(t *testing.T) []string {
	t.Helper()
	const marker = "marker"
	r.q.Enqueue(investigate.Request{Title: marker, Fingerprint: marker})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.q.Run(ctx) }()
	defer func() { cancel(); <-done }()
	var got []string
	for {
		select {
		case fp := <-r.ran.ch:
			if fp == marker {
				return got
			}
			got = append(got, fp)
		case <-time.After(400 * time.Millisecond):
			t.Fatal("the queue never reached the marker")
		}
	}
}

func TestStormSurvivesOneResolve(t *testing.T) {
	r := newRig(true)
	r.fire("a", "b", "c")
	r.resolve("a")
	if got := r.drain(t); len(got) != 1 || (got[0] != "b" && got[0] != "c") {
		t.Fatalf("want one investigation, for b or c, got %v", got)
	}
}

func TestStormAllResolved(t *testing.T) {
	for _, order := range [][]string{{"a", "b", "c"}, {"c", "b", "a"}, {"b", "a", "c"}} {
		r := newRig(true)
		r.fire("a", "b", "c")
		r.resolve(order...)
		if got := r.drain(t); len(got) != 0 {
			t.Errorf("order %v: want nothing to run, got %v", order, got)
		}
		// Nothing was even sent to the queue on the way: a running queue would have
		// started it before the next resolve of the same webhook.
		if !slices.Equal(r.flushed, []string{"a"}) {
			t.Errorf("order %v: a resolved alert was submitted again: %v", order, r.flushed)
		}
	}
}

func TestFlapThenStays(t *testing.T) {
	r := newRig(true)
	r.fire("a")
	r.resolve("a")
	r.fire("a")
	if got := r.drain(t); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("want one investigation of a, got %v", got)
	}
}

// An alert set aside for its group is waiting too: if it resolves and comes back, it
// must not be held off by the dedup window once the group's first alert resolves.
func TestSetAsideFlapComesBack(t *testing.T) {
	r := newRig(true)
	r.fire("a", "b")
	r.resolve("b")
	r.fire("b")
	r.resolve("a")
	if got := r.drain(t); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("want one investigation of b, got %v", got)
	}
}

func TestHeldFlapThenStays(t *testing.T) {
	cfg := debounceCfg(time.Minute)
	cfg.Triggers.Incidents.CancelQueuedOnResolve = ptr(true)
	enq := &capEnq{}
	clk := newFakeClock()
	p := NewPipeline(cfg, enq, nil, nil)
	p.debounce.clock = clk

	fire := DecodeResult{Requests: []investigate.Request{{Title: "A", Severity: "warning", Fingerprint: "f1"}}}
	p.Ingest(context.Background(), MatchGated, fire)
	p.Ingest(context.Background(), MatchGated, DecodeResult{Resolved: []Resolution{{Fingerprint: "f1"}}})
	p.debounce.waitIdle()
	p.Ingest(context.Background(), MatchGated, fire)
	clk.release()
	p.debounce.waitIdle()
	if len(enq.reqs) != 1 {
		t.Fatalf("want the returning alert enqueued once, got %d", len(enq.reqs))
	}
}

func TestResolveAfterAnswerStaysDeduplicated(t *testing.T) {
	r := newRig(true)
	r.fire("a")
	if got := r.drain(t); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("setup: got %v", got)
	}
	r.resolve("a")
	r.fire("a")
	if got := r.drain(t); len(got) != 0 {
		t.Fatalf("a was answered within the dedup window, got a second investigation: %v", got)
	}
}

// The same without a coalescer, whose cooldown would hide a dedup window that forgot.
func TestAnsweredAlertStaysDeduplicatedWithoutCoalescer(t *testing.T) {
	r := newRig(true)
	r.p = NewPipeline(r.p.cfg, r.q, nil, slog.New(slog.DiscardHandler)).WithCanceller(r.q)
	r.fire("a")
	if got := r.drain(t); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("setup: got %v", got)
	}
	r.resolve("a")
	r.fire("a")
	if got := r.drain(t); len(got) != 0 {
		t.Fatalf("a was answered within the dedup window, got a second investigation: %v", got)
	}
}

// With cancel_queued_on_resolve off, a resolved alert also stays in its batch.
func TestCancelOffKeepsTheBatch(t *testing.T) {
	for _, tc := range []struct {
		cancelOn bool
		first    string // fingerprint leading the flushed batch
	}{{false, "w"}, {true, "c"}} {
		r := newRig(tc.cancelOn)
		warning := investigate.Request{Source: investigate.SourceAlert, Title: "Slow", Severity: "warning", GroupKey: "GK", Fingerprint: "w"}
		r.p.Ingest(context.Background(), MatchGated, DecodeResult{Requests: []investigate.Request{warning}})
		r.resolve("w")
		r.fire("c") // a critical flushes what the group holds
		if !slices.Equal(r.flushed, []string{tc.first}) {
			t.Errorf("cancel on = %v: batch led by %v, want %s", tc.cancelOn, r.flushed, tc.first)
		}
	}
}

func TestCancelOff(t *testing.T) {
	r := newRig(false)
	r.fire("a", "b")
	r.resolve("a")
	r.fire("a")
	if got := r.drain(t); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("want only the queued investigation of a, got %v", got)
	}
}

// expiredClock cancels the hold at the very moment its window ends, so that both are
// ready when the waiting goroutine looks.
type expiredClock struct{ atExpiry func() }

func (c expiredClock) After(time.Duration) <-chan time.Time {
	c.atExpiry()
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

// A Cancel that reports true is a promise: the alert is forgotten by the dedup, so the
// hold must not enqueue it as well.
func TestResolveAtExpiryNeverEnqueues(t *testing.T) {
	for range 100 {
		enq := &capEnq{}
		d := newIncidentDebouncer(time.Minute, nil)
		var cancelled bool
		d.clock = expiredClock{atExpiry: func() { cancelled = d.Cancel("f1") }}
		d.Hold(context.Background(), investigate.Request{Fingerprint: "f1"}, enq)
		d.waitIdle()
		if !cancelled || len(enq.reqs) != 0 {
			t.Fatalf("cancelled=%v, enqueued %d; want true and 0", cancelled, len(enq.reqs))
		}
	}
}
