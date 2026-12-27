// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/ratelimit"
	"github.com/Smana/runlore/internal/telemetry"
)

// stepClock is the queue's and the window's time in the tests that drive step.
type stepClock struct{ t time.Time }

func (c *stepClock) now() time.Time          { return c.t }
func (c *stepClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// scriptedInv records every run, then does what on says.
type scriptedInv struct {
	ran []Request
	on  func(ctx context.Context, r Request) error
}

func (s *scriptedInv) Investigate(ctx context.Context, r Request) error {
	s.ran = append(s.ran, r)
	if s.on != nil {
		return s.on(ctx, r)
	}
	return nil
}

func (s *scriptedInv) titles() []string {
	out := make([]string, 0, len(s.ran))
	for _, r := range s.ran {
		out = append(out, r.Title)
	}
	return out
}

type givenUp struct {
	title string
	why   GiveUp
}

// steppedQueue is a queue driven by hand: its clock only moves when the test says.
func steppedQueue(inv Investigator) (*Queue, *stepClock, *[]givenUp) {
	clk := &stepClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	q := NewQueue(inv, discardLog)
	q.now = clk.now
	gaveUp := &[]givenUp{}
	q.OnGiveUp = func(_ context.Context, r Request, why GiveUp) {
		// The hook runs outside the queue's lock: calling back in must not deadlock.
		q.CancelByFingerprint("nobody")
		*gaveUp = append(*gaveUp, givenUp{r.Title, why})
	}
	return q, clk, gaveUp
}

func capped(q *Queue, clk *stepClock, maxStarts int, maxWait time.Duration) *ratelimit.Window {
	w := ratelimit.NewWithClock(maxStarts, time.Hour, clk.now)
	q.ConfigureRateLimit(w, maxWait, nil)
	return w
}

// settle steps until the queue has nothing to do at this instant, and returns the
// wait it then asked for.
func settle(t *testing.T, q *Queue) time.Duration {
	t.Helper()
	for range 100 {
		if wait := q.step(context.Background()); wait != 0 {
			return wait
		}
	}
	t.Fatal("step never stopped asking to run again")
	return 0
}

func alert(title string) Request {
	return Request{Source: SourceAlert, Title: title, Fingerprint: "fp-" + title, Fingerprints: []string{"fp-" + title}}
}

func assertEmpty(t *testing.T, q *Queue) {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) != 0 || len(q.byFP) != 0 || len(q.inflight) != 0 {
		t.Fatalf("queue not empty: items=%d byFP=%d inflight=%d", len(q.items), len(q.byFP), len(q.inflight))
	}
}

func TestFourTriesThenGiveUp(t *testing.T) {
	inv := &scriptedInv{on: func(context.Context, Request) error { return errTransient }}
	q, clk, gaveUp := steppedQueue(inv)
	start := clk.t
	q.Enqueue(alert("A"))

	for i, at := range []time.Duration{0, time.Minute, 6 * time.Minute, 21 * time.Minute} {
		if i > 0 {
			clk.t = start.Add(at - time.Second)
			if wait := settle(t, q); wait != time.Second {
				t.Fatalf("before try %d: wait = %s, want 1s", i+1, wait)
			}
			if len(inv.ran) != i {
				t.Fatalf("try %d ran early: %d runs", i+1, len(inv.ran))
			}
		}
		clk.t = start.Add(at)
		settle(t, q)
		if len(inv.ran) != i+1 {
			t.Fatalf("at %s: %d runs, want %d", at, len(inv.ran), i+1)
		}
	}
	clk.advance(24 * time.Hour)
	if wait := settle(t, q); wait >= 0 {
		t.Fatalf("empty queue must sleep until woken, got %s", wait)
	}
	if len(inv.ran) != 4 || !slices.Equal(*gaveUp, []givenUp{{"A", GaveUpModelFailed}}) {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func TestPermanentGivesUpAtOnce(t *testing.T) {
	inv := &scriptedInv{on: func(context.Context, Request) error { return providers.Permanent(errors.New("bad request")) }}
	q, clk, gaveUp := steppedQueue(inv)
	q.Enqueue(alert("A"))
	settle(t, q)
	clk.advance(24 * time.Hour)
	settle(t, q)
	if len(inv.ran) != 1 || !slices.Equal(*gaveUp, []givenUp{{"A", GaveUpRefused}}) {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func TestCriticalFirst(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, _ := steppedQueue(inv)
	w := capped(q, clk, 1, 2*time.Hour)
	w.Allow() // no free slot

	warning := alert("warning")
	warning.Severity = "warning"
	critical := alert("critical")
	critical.Severity = "Critical"
	q.Enqueue(warning)
	settle(t, q)
	clk.advance(time.Minute)
	q.Enqueue(critical)
	settle(t, q)
	if len(inv.ran) != 0 {
		t.Fatalf("ran with no free slot: %v", inv.titles())
	}
	clk.advance(59 * time.Minute)
	settle(t, q)
	if got := inv.titles(); !slices.Equal(got, []string{"critical"}) {
		t.Fatalf("ran %v, want the critical one first", got)
	}
}

func TestWaitsForASlot(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	capped(q, clk, 1, time.Hour)
	q.Enqueue(alert("A"))
	q.Enqueue(alert("B"))
	if wait := settle(t, q); wait != time.Hour {
		t.Fatalf("wait = %s, want 1h", wait)
	}
	clk.advance(time.Hour - time.Second)
	settle(t, q)
	if got := inv.titles(); !slices.Equal(got, []string{"A"}) {
		t.Fatalf("ran %v before the slot freed", got)
	}
	clk.advance(time.Second)
	settle(t, q)
	if got := inv.titles(); !slices.Equal(got, []string{"A", "B"}) || len(*gaveUp) != 0 {
		t.Fatalf("ran=%v gaveUp=%v", got, *gaveUp)
	}
	assertEmpty(t, q)
}

func TestNoSlotGivesUpAfterMaxWait(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	capped(q, clk, 1, 10*time.Minute).Allow()
	q.Enqueue(alert("A"))
	if wait := settle(t, q); wait != 10*time.Minute {
		t.Fatalf("wait = %s, want the 10m until it expires", wait)
	}
	clk.advance(10*time.Minute - time.Millisecond)
	if wait := settle(t, q); wait != 10*time.Millisecond {
		t.Fatalf("wait = %s, want the 10ms floor", wait)
	}
	if len(*gaveUp) != 0 {
		t.Fatalf("given up early: %v", *gaveUp)
	}
	clk.advance(time.Millisecond)
	settle(t, q)
	clk.advance(2 * time.Hour)
	settle(t, q)
	if len(inv.ran) != 0 || !slices.Equal(*gaveUp, []givenUp{{"A", GaveUpNoSlot}}) {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func TestBusyWorkerNeverGivesUp(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	q.ConfigureRateLimit(nil, time.Minute, nil)
	inv.on = func(context.Context, Request) error { clk.advance(2 * time.Hour); return nil }
	q.Enqueue(alert("A"))
	q.Enqueue(alert("B"))
	settle(t, q)
	if got := inv.titles(); !slices.Equal(got, []string{"A", "B"}) || len(*gaveUp) != 0 {
		t.Fatalf("ran=%v gaveUp=%v", got, *gaveUp)
	}
}

// A try cut short keeps the request, but not the slot wait it had before the try:
// the next term must not give it up at once for a wait that is over.
func TestCutShortTryStartsItsSlotWaitAgain(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	w := capped(q, clk, 1, 90*time.Minute)
	w.Allow()
	q.Enqueue(alert("A"))
	settle(t, q) // held back by the cap
	ctx, cancel := context.WithCancel(context.Background())
	inv.on = func(ctx context.Context, _ Request) error { cancel(); return ctx.Err() }
	clk.advance(time.Hour)
	q.step(ctx)
	clk.advance(40 * time.Minute)
	w.Allow() // the cap is full again in the next term
	settle(t, q)
	if len(inv.ran) != 1 || len(*gaveUp) != 0 {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
}

// The wait that max_wait bounds is the wait for a slot: time spent behind another
// investigation does not count, even when the cap is full once that one ends.
func TestTimeBehindAnotherDoesNotCountAgainstMaxWait(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	w := capped(q, clk, 2, 10*time.Minute)
	inv.on = func(context.Context, Request) error {
		if len(inv.ran) == 1 {
			clk.advance(2 * time.Hour)
			w.Allow() // the window is full again when A ends
			w.Allow()
		}
		return nil
	}
	q.Enqueue(alert("A"))
	q.Enqueue(alert("B"))
	settle(t, q)
	if len(*gaveUp) != 0 {
		t.Fatalf("given up for waiting behind another: %v", *gaveUp)
	}
	clk.advance(10 * time.Minute)
	settle(t, q)
	if !slices.Equal(*gaveUp, []givenUp{{"B", GaveUpNoSlot}}) {
		t.Fatalf("gaveUp=%v, want B after 10m without a slot", *gaveUp)
	}
}

// A request held back by the cap is looked at many times, and counted once.
func TestThrottledIsCountedOncePerRequest(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t")
	throttled, err := meter.Int64Counter("throttled")
	if err != nil {
		t.Fatal(err)
	}
	q, clk, _ := steppedQueue(&scriptedInv{})
	w := capped(q, clk, 1, time.Hour)
	w.Allow()
	q.metrics = &telemetry.Metrics{InvestigationsThrottled: throttled}
	q.Enqueue(alert("A"))
	q.Enqueue(alert("B"))
	for range 3 {
		settle(t, q)
		clk.advance(time.Minute)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	sum, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Sum[int64])
	if !ok || len(sum.DataPoints) != 1 || sum.DataPoints[0].Value != 2 {
		t.Fatalf("throttled = %+v, want 2: one per request", rm.ScopeMetrics[0].Metrics[0].Data)
	}
}

func TestMaxWaitZero(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	capped(q, clk, 1, 0).Allow()
	q.Enqueue(alert("A"))
	if wait := q.step(context.Background()); wait >= 0 {
		t.Fatalf("nothing is left to wait for, got %s", wait)
	}
	if len(inv.ran) != 0 || !slices.Equal(*gaveUp, []givenUp{{"A", GaveUpNoSlot}}) {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func TestRefireKeepsTheBackoff(t *testing.T) {
	inv := &scriptedInv{on: func(context.Context, Request) error { return errTransient }}
	q, clk, _ := steppedQueue(inv)
	q.Enqueue(alert("A"))
	settle(t, q)

	refire := alert("A")
	refire.Message = "new content"
	clk.advance(30 * time.Second)
	q.Enqueue(refire)
	if wait := settle(t, q); wait != 30*time.Second || len(inv.ran) != 1 {
		t.Fatalf("a re-fire must not skip the backoff: wait=%s runs=%d", wait, len(inv.ran))
	}
	clk.advance(30 * time.Second)
	settle(t, q)
	if len(inv.ran) != 2 || inv.ran[1].Message != "new content" {
		t.Fatalf("want a second run with the new content, got %+v", inv.ran)
	}
	q.mu.Lock()
	tries := q.items[keyOf(refire)].tries
	q.mu.Unlock()
	if tries != 2 {
		t.Fatalf("tries = %d, want 2: a re-fire does not reset them", tries)
	}
}

func TestRefireWhileRunningRunsAgain(t *testing.T) {
	inv := &scriptedInv{}
	q, clk, gaveUp := steppedQueue(inv)
	inv.on = func(context.Context, Request) error {
		switch len(inv.ran) {
		case 1: // one failed try, so there are tries to reset
			return errTransient
		case 2: // a new firing arrives during the run, which succeeds
			q.Enqueue(alert("A"))
		}
		return nil
	}
	q.Enqueue(alert("A"))
	settle(t, q)
	clk.advance(time.Minute)
	if q.step(context.Background()) != 0 {
		t.Fatal("want the second try to run")
	}
	q.mu.Lock()
	it := q.items[keyOf(alert("A"))]
	if it == nil || it.tries != 0 || !it.notBefore.IsZero() {
		t.Fatalf("want the new firing waiting with no tries, got %+v", it)
	}
	q.mu.Unlock()
	settle(t, q)
	if len(inv.ran) != 3 || len(*gaveUp) != 0 {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func TestLostLeadershipDoesNotCount(t *testing.T) {
	inv := &scriptedInv{}
	q, _, gaveUp := steppedQueue(inv)
	ctx, cancel := context.WithCancel(context.Background())
	inv.on = func(ctx context.Context, _ Request) error {
		if len(inv.ran) == 1 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	q.Enqueue(alert("A"))
	q.step(ctx)
	if wait := q.step(ctx); wait >= 0 || len(inv.ran) != 1 {
		t.Fatalf("a cancelled term must start nothing: wait=%s runs=%d", wait, len(inv.ran))
	}
	q.mu.Lock()
	it := q.items[keyOf(alert("A"))]
	if it == nil || it.tries != 0 || !it.notBefore.IsZero() || len(q.inflight) != 0 {
		t.Fatalf("want the request kept as it was, got %+v", it)
	}
	q.mu.Unlock()

	// The next term's Run picks it up.
	next, stop := context.WithCancel(context.Background())
	ran := make(chan struct{})
	inv.on = func(context.Context, Request) error { close(ran); return nil }
	done := make(chan struct{})
	go func() { q.Run(next); close(done) }()
	waitFor(t, ran, "the next term never ran the kept request")
	stop()
	waitFor(t, done, "Run did not return")
	if len(*gaveUp) != 0 {
		t.Fatalf("gaveUp=%v", *gaveUp)
	}
}

// A run that completed has delivered its finding, even if leadership was lost at the
// same moment: running it again would post it twice.
func TestCompletedAsLeadershipIsLostIsNotRunAgain(t *testing.T) {
	inv := &scriptedInv{}
	q, _, gaveUp := steppedQueue(inv)
	ctx, cancel := context.WithCancel(context.Background())
	inv.on = func(context.Context, Request) error { cancel(); return nil }
	q.Enqueue(alert("A"))
	q.step(ctx)
	settle(t, q) // the next term
	if len(inv.ran) != 1 || len(*gaveUp) != 0 {
		t.Fatalf("runs=%d gaveUp=%v, want one run", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func TestResolvedDuringBackoffIsDropped(t *testing.T) {
	inv := &scriptedInv{on: func(context.Context, Request) error { return errTransient }}
	q, clk, gaveUp := steppedQueue(inv)
	q.Enqueue(alert("A"))
	settle(t, q)
	if !q.CancelByFingerprint("fp-A") {
		t.Fatal("a request waiting for its next try must be cancellable")
	}
	clk.advance(time.Hour)
	settle(t, q)
	if len(inv.ran) != 1 || len(*gaveUp) != 0 {
		t.Fatalf("runs=%d gaveUp=%v", len(inv.ran), *gaveUp)
	}
	assertEmpty(t, q)
}

func waitFor(t *testing.T, c <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(400 * time.Millisecond):
		t.Fatal(msg)
	}
}

// A Run asleep with nothing ready must be woken by Enqueue.
func TestEnqueueWakesASleepingRun(t *testing.T) {
	ran := make(chan string, 4)
	q := NewQueue(investigatorFunc(func(_ context.Context, r Request) error {
		ran <- r.Title
		if r.Title == "failing" {
			return errTransient
		}
		return nil
	}), discardLog)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Run(ctx)
	for _, title := range []string{"failing", "A", "B"} {
		q.Enqueue(alert(title))
		select {
		case got := <-ran:
			if got != title {
				t.Fatalf("ran %q, want %q", got, title)
			}
		case <-time.After(400 * time.Millisecond):
			t.Fatalf("%q was never run", title)
		}
		time.Sleep(5 * time.Millisecond) // let Run go back to sleep
	}
}

// A new term can start while the old term's try is still unwinding. It must not run
// the same request beside it, and must wake up once the old try lets go.
func TestNewTermDoesNotRunWhatTheOldOneStillRuns(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	q := NewQueue(investigatorFunc(func(ctx context.Context, _ Request) error {
		started <- struct{}{}
		<-release
		return ctx.Err()
	}), discardLog)
	old, lose := context.WithCancel(context.Background())
	go q.Run(old)
	q.Enqueue(alert("A"))
	waitFor(t, started, "never started")
	lose()

	next, stop := context.WithCancel(context.Background())
	defer stop()
	go q.Run(next)
	select {
	case <-started:
		t.Fatal("the same request ran twice at once")
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	waitFor(t, started, "the new term never picked the request up")
	close(release)
}

// Drain lets the running try finish and starts none of what waits.
func TestDrainStartsNothingNew(t *testing.T) {
	b := newBlockingInvestigator()
	q := NewQueue(b, discardLog)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Run(ctx)
	q.Enqueue(alert("A"))
	<-b.started
	q.Enqueue(alert("B"))
	done := make(chan struct{})
	go func() { q.Drain(context.Background()); close(done) }()
	for deadline := time.Now().Add(400 * time.Millisecond); ; time.Sleep(time.Millisecond) {
		q.mu.Lock()
		marked := q.term != nil && q.term.draining()
		q.mu.Unlock()
		if marked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Drain never marked the term")
		}
	}
	close(b.release)
	waitFor(t, done, "Drain did not return")
	if len(b.started) != 0 {
		t.Fatal("Drain started a waiting request")
	}
	q.Drain(context.Background()) // a second Drain is a no-op
}

type investigatorFunc func(context.Context, Request) error

func (f investigatorFunc) Investigate(ctx context.Context, r Request) error { return f(ctx, r) }
