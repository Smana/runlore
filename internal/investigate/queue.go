// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/ratelimit"
	"github.com/Smana/runlore/internal/telemetry"
)

// key identifies a waiting request; duplicate triggers with the same key coalesce.
type key struct {
	Cluster   string
	Source    Source
	Namespace string
	Name      string
	Title     string
}

func keyOf(r Request) key {
	return key{
		Cluster:   r.Cluster,
		Source:    r.Source,
		Namespace: r.Workload.Namespace,
		Name:      r.Workload.Name,
		Title:     r.Title,
	}
}

// GiveUp says why an accepted request will not be investigated.
type GiveUp string

const (
	// GaveUpModelFailed means every try failed.
	GaveUpModelFailed GiveUp = "model_failed"
	// GaveUpRefused means a try failed with a permanent error.
	GaveUpRefused GiveUp = "refused"
	// GaveUpNoSlot means the hourly cap left no slot in time.
	GaveUpNoSlot GiveUp = "no_slot"
	// GaveUpNoClusterLabel means a multi-cluster request arrived with no cluster label.
	GaveUpNoClusterLabel GiveUp = "no_cluster_label"
	// GaveUpClusterNotConfigured means the request targeted an unconfigured cluster.
	GaveUpClusterNotConfigured GiveUp = "cluster_not_configured"
)

// retryWaits is the pause before each new try of a failed investigation: four tries in all.
var retryWaits = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// minBlockedSleep keeps Run from spinning while it waits for a slot.
const minBlockedSleep = 10 * time.Millisecond

// item is one waiting request.
type item struct {
	req          Request
	seq          uint64    // changes when a new firing replaces req
	readySince   time.Time // when it became ready: the oldest one starts first
	notBefore    time.Time // set by a failed try
	blockedSince time.Time // when the hourly cap first held it back; zero if it has not
	tries        int
	throttled    bool // already counted as throttled
}

// term is one Run: one leadership term.
type term struct {
	wake  chan struct{} // capacity 1: something changed, look again
	drain chan struct{} // closed by Drain: start nothing more
	done  chan struct{} // closed when Run returns
}

func (t *term) draining() bool {
	select {
	case <-t.drain:
		return true
	default:
		return false
	}
}

// Queue runs investigations one at a time. Duplicate triggers coalesce, a waiting
// critical alert goes first, a failed investigation is tried again a few times, and
// a full hourly cap makes requests wait. A request that will not be investigated is
// given up in the open: logged, counted and passed to OnGiveUp. Waiting requests
// outlive a Run, so the next leadership term picks them up.
type Queue struct {
	mu    sync.Mutex
	items map[key]*item
	// byFP indexes waiting SINGLE-fingerprint requests by their sole alert
	// fingerprint so a resolved webhook can cancel one (CancelByFingerprint)
	// without scanning items. Multi-fingerprint batches are never indexed (see
	// cancellableFingerprint). Maintained by Enqueue and removeLocked, under mu,
	// so an index entry can never outlive its request.
	byFP map[string]key
	// inflight marks keys whose Investigate is running: they are neither started
	// again nor cancelled.
	inflight map[key]struct{}
	seq      uint64
	term     *term // the current Run; nil between terms
	inv      Investigator
	log      *slog.Logger
	now      func() time.Time
	after    func(time.Duration) <-chan time.Time // ends Run's sleeps

	// OnGiveUp is called, outside the queue's lock, for each request given up. Set it before Run.
	OnGiveUp func(ctx context.Context, r Request, why GiveUp)

	starts     *ratelimit.Window            // sliding-window start budget; nil = unlimited
	perCluster map[string]*ratelimit.Window // optional per-cluster sliding-window start caps
	maxWait    time.Duration                // how long the cap may hold a request back
	metrics    *telemetry.Metrics           // nil-safe; counters for started/throttled/dropped
	throttled  *ratelimit.Window            // 1-per-window guard: log.Warn at most once per window
}

// NewQueue builds an investigation queue.
func NewQueue(inv Investigator, log *slog.Logger) *Queue {
	return &Queue{
		items: map[key]*item{}, byFP: map[string]key{}, inflight: map[key]struct{}{},
		inv: inv, log: log, now: time.Now, after: time.After,
	}
}

// SetClock replaces the queue's time and the timer that ends its sleeps, for a test that
// must not wait the minutes between two tries. Call before Run.
func (q *Queue) SetClock(now func() time.Time, after func(time.Duration) <-chan time.Time) {
	q.now, q.after = now, after
}

// ConfigureRateLimit installs the hourly cap. maxWait bounds how long a request waits
// for a slot. Call before Run; nil starts = unlimited.
func (q *Queue) ConfigureRateLimit(starts *ratelimit.Window, maxWait time.Duration, m *telemetry.Metrics) {
	q.starts = starts
	q.maxWait = maxWait
	q.metrics = m
	if starts != nil {
		q.throttled = ratelimit.New(1, starts.Window())
	}
}

// ConfigureClusterLimits installs optional per-cluster sliding-window start caps.
// Clusters absent from the map (or mapped to nil) are bounded only by the global cap.
// Call before Run.
func (q *Queue) ConfigureClusterLimits(perCluster map[string]*ratelimit.Window) {
	if len(perCluster) == 0 {
		q.perCluster = nil
		return
	}
	cp := make(map[string]*ratelimit.Window, len(perCluster))
	var firstWin time.Duration
	for name, w := range perCluster {
		if w == nil {
			continue
		}
		cp[name] = w
		if firstWin == 0 {
			firstWin = w.Window()
		}
	}
	if len(cp) == 0 {
		q.perCluster = nil
		return
	}
	q.perCluster = cp
	if q.throttled == nil && firstWin > 0 {
		q.throttled = ratelimit.New(1, firstWin)
	}
}

// Enqueue submits a request. A request with the same key as a waiting one replaces
// its content and nothing else: neither the tries nor the waiting time start over.
func (q *Queue) Enqueue(r Request) {
	k := keyOf(r)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.seq++
	if it, ok := q.items[k]; ok {
		q.unindexLocked(it.req, k)
		it.req, it.seq = r, q.seq
	} else {
		q.items[k] = &item{req: r, seq: q.seq, readySince: q.now()}
	}
	if fp, ok := cancellableFingerprint(r); ok {
		q.byFP[fp] = k
	}
	q.wakeLocked()
}

// wakeLocked makes the current Run look again. The channel holds one signal, so one
// sent while Run is between step and its sleep is not lost.
func (q *Queue) wakeLocked() {
	if q.term == nil {
		return
	}
	select {
	case q.term.wake <- struct{}{}:
	default:
	}
}

// cancellableFingerprint returns the fingerprint under which r may be cancelled
// on resolve, if any. Only a SINGLE-fingerprint request qualifies: a coalesced
// multi-alert batch (len(Fingerprints) > 1) is never cancelled on one member's
// resolve — one alert resolving says nothing about the rest of the batch, and
// partial resolution is ambiguous — so the batch investigation always proceeds.
func cancellableFingerprint(r Request) (string, bool) {
	if r.Fingerprint == "" || len(r.Fingerprints) > 1 {
		return "", false
	}
	return r.Fingerprint, true
}

// unindexLocked drops r's cancel-index entry if it still points at k. The value
// check keeps a same-fingerprint-different-key overwrite from clobbering the newer
// entry. Callers must hold q.mu.
func (q *Queue) unindexLocked(r Request, k key) {
	fp, ok := cancellableFingerprint(r)
	if !ok {
		return
	}
	if cur, ok := q.byFP[fp]; ok && cur == k {
		delete(q.byFP, fp)
	}
}

// removeLocked deletes k's request and its cancel-index entry together. Callers
// must hold q.mu.
func (q *Queue) removeLocked(k key, r Request) {
	q.unindexLocked(r, k)
	delete(q.items, k)
}

// CancelByFingerprint drops a WAITING investigation whose sole alert fingerprint
// matches, including one waiting for its next try, and reports whether one was
// cancelled. It is called from the pipeline's resolved-webhook path when
// triggers.incidents.cancel_queued_on_resolve is enabled.
//
// Deliberate boundaries:
//   - Only SINGLE-fingerprint requests cancel (see cancellableFingerprint); a
//     coalesced multi-alert batch survives one member's resolve.
//   - A running investigation is never cancelled: the model loop is burning spend
//     that aborting cannot recover, so it completes and delivers.
func (q *Queue) CancelByFingerprint(fp string) bool {
	if fp == "" {
		return false
	}
	q.mu.Lock()
	k, ok := q.byFP[fp]
	if !ok {
		q.mu.Unlock()
		return false
	}
	if _, busy := q.inflight[k]; busy {
		q.mu.Unlock()
		return false
	}
	it, ok := q.items[k]
	if !ok {
		// Defensive: index and requests change under the same mutex, so a dangling
		// entry should be impossible — drop it rather than "cancel" nothing.
		delete(q.byFP, fp)
		q.mu.Unlock()
		return false
	}
	title := it.req.Title
	cluster := it.req.Cluster
	q.removeLocked(k, it.req)
	q.mu.Unlock()
	logging.WithCluster(q.log, cluster).Info("incident resolved before investigation started; cancelling queued investigation",
		"fingerprint", fp, "title", title)
	return true
}

// Run starts waiting requests until ctx is done or Drain is called. Safe to call
// again on re-acquired leadership: what was waiting is still there.
func (q *Queue) Run(ctx context.Context) {
	t := &term{wake: make(chan struct{}, 1), drain: make(chan struct{}), done: make(chan struct{})}
	q.mu.Lock()
	q.term = t
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		if q.term == t {
			q.term = nil
		}
		q.mu.Unlock()
		close(t.done)
	}()

	for ctx.Err() == nil && !t.draining() {
		wait := q.step(ctx)
		if wait == 0 {
			continue
		}
		var due <-chan time.Time // nil: sleep until woken
		if wait > 0 {
			due = q.after(wait)
		}
		select {
		case <-ctx.Done():
		case <-t.drain:
		case <-t.wake:
		case <-due:
		}
	}
}

// Drain stops the current Run from starting new work and waits for it to return,
// that is for a running investigation to finish, up to ctx's deadline. It is the
// graceful counterpart to a workCtx cancel (which aborts immediately — used on LOST
// leadership): on SIGTERM the leader keeps its work context alive and calls Drain so
// the in-flight investigation can COMPLETE (record its outcome + deliver) before the
// process exits. A no-op when not running (no leadership / between terms). If the
// deadline fires first it returns, and the caller's subsequent workCtx cancel
// aborts the straggler.
func (q *Queue) Drain(ctx context.Context) {
	q.mu.Lock()
	t := q.term
	if t != nil && !t.draining() {
		close(t.drain)
	}
	q.mu.Unlock()
	if t == nil {
		return
	}
	select {
	case <-t.done:
	case <-ctx.Done():
	}
}

// step makes one decision: start the next request, give up those that waited too long
// for a slot, or do nothing. It returns how long Run may sleep; zero means step again,
// negative means until woken.
func (q *Queue) step(ctx context.Context) time.Duration {
	now := q.now()
	q.mu.Lock()
	if ctx.Err() != nil || (q.term != nil && q.term.draining()) {
		q.mu.Unlock()
		return -1
	}
	hasReady, backoffWait := q.readyScanLocked(now)
	if !hasReady {
		q.mu.Unlock()
		return backoffWait
	}
	if q.starts != nil && q.starts.NextFree() > 0 {
		late, wait := q.blockedLocked(ctx, now)
		q.mu.Unlock()
		q.maybeNotifyThrottle()
		for _, r := range late {
			q.giveUp(ctx, r, GaveUpNoSlot, nil)
		}
		return wait
	}
	k, it, late, wait, throttledAny := q.pickEligibleLocked(ctx, now)
	if it == nil {
		q.mu.Unlock()
		if throttledAny {
			q.maybeNotifyThrottle()
		}
		for _, r := range late {
			q.giveUp(ctx, r, GaveUpNoSlot, nil)
		}
		if wait >= 0 {
			return max(wait, minBlockedSleep)
		}
		return -1
	}
	// Acquire the per-cluster token first so a full cluster window never burns a
	// global slot. If the global window rejects afterwards, refund the cluster token.
	cw := q.perCluster[it.req.Cluster]
	if cw != nil && !cw.Allow() {
		q.mu.Unlock()
		if throttledAny {
			q.maybeNotifyThrottle()
		}
		for _, r := range late {
			q.giveUp(ctx, r, GaveUpNoSlot, nil)
		}
		return minBlockedSleep
	}
	if q.starts != nil && !q.starts.Allow() {
		if cw != nil {
			cw.Refund()
		}
		globalLate, globalWait := q.blockedLocked(ctx, now)
		late = append(late, globalLate...)
		q.mu.Unlock()
		q.maybeNotifyThrottle()
		for _, r := range late {
			q.giveUp(ctx, r, GaveUpNoSlot, nil)
		}
		return globalWait
	}
	q.inflight[k] = struct{}{}
	it.blockedSince = time.Time{} // it got its slot: a later wait is a new one
	req, seq := it.req, it.seq
	q.mu.Unlock()

	if throttledAny {
		q.maybeNotifyThrottle()
	}
	for _, r := range late {
		q.giveUp(ctx, r, GaveUpNoSlot, nil)
	}
	if q.metrics != nil {
		q.metrics.InvestigationsStarted.Add(ctx, 1)
	}
	err := q.inv.Investigate(ctx, req)
	q.finish(ctx, k, seq, err)
	return 0
}

// readyScanLocked reports whether any non-inflight item is ready at now, and the
// shortest backoff delay among items waiting for a retry (negative if none).
func (q *Queue) readyScanLocked(now time.Time) (bool, time.Duration) {
	wait := time.Duration(-1)
	for k, it := range q.items {
		if _, busy := q.inflight[k]; busy {
			continue // finish wakes Run when it is free again
		}
		if d := it.notBefore.Sub(now); d > 0 {
			wait = sooner(wait, d)
			continue
		}
		return true, wait
	}
	return false, wait
}

// pickEligibleLocked scans waiting requests without head-of-line blocking: items
// whose cluster cap is full are tracked and expired independently while eligible
// requests on other clusters remain selectable via before.
func (q *Queue) pickEligibleLocked(ctx context.Context, now time.Time) (key, *item, []Request, time.Duration, bool) {
	var bestKey key
	var best *item
	var late []Request
	wait := time.Duration(-1)
	throttledAny := false
	for k, it := range q.items {
		if _, busy := q.inflight[k]; busy {
			continue // finish wakes Run when it is free again
		}
		if d := it.notBefore.Sub(now); d > 0 {
			wait = sooner(wait, d)
			continue
		}
		if cw := q.perCluster[it.req.Cluster]; cw != nil {
			if d := cw.NextFree(); d > 0 {
				throttledAny = true
				if !it.throttled {
					it.throttled = true
					if q.metrics != nil {
						q.metrics.InvestigationsThrottled.Add(ctx, 1)
					}
				}
				if it.blockedSince.IsZero() {
					it.blockedSince = now
				}
				if q.maxWait > 0 {
					left := q.maxWait - now.Sub(it.blockedSince)
					if left <= 0 {
						late = append(late, it.req)
						q.removeLocked(k, it.req)
						continue
					}
					wait = sooner(wait, min(left, d))
				} else {
					wait = sooner(wait, d)
				}
				continue
			}
		}
		it.blockedSince = time.Time{}
		if best == nil || before(it, best) {
			bestKey, best = k, it
		}
	}
	return bestKey, best, late, wait, throttledAny
}

// before reports whether a starts ahead of b.
func before(a, b *item) bool {
	if ac, bc := a.req.IsCritical(), b.req.IsCritical(); ac != bc {
		return ac
	}
	if !a.readySince.Equal(b.readySince) {
		return a.readySince.Before(b.readySince)
	}
	return a.seq < b.seq
}

// sooner returns the shorter of two waits, where a negative wait means "none".
func sooner(wait, d time.Duration) time.Duration {
	if wait < 0 || d < wait {
		return d
	}
	return wait
}

// blockedLocked runs when the hourly cap has no room. It counts each ready request
// once as throttled, removes and returns those the cap has held back for maxWait,
// and returns how long until a slot frees or the next request expires.
//
// The wait is measured from the first time the cap held the request back, not from
// its arrival: time spent behind another investigation never gives a request up.
func (q *Queue) blockedLocked(ctx context.Context, now time.Time) ([]Request, time.Duration) {
	var late []Request
	wait := time.Duration(-1)
	waiting := false
	for k, it := range q.items {
		if _, busy := q.inflight[k]; busy {
			continue
		}
		if d := it.notBefore.Sub(now); d > 0 {
			wait = sooner(wait, d)
			waiting = true
			continue
		}
		if !it.throttled {
			it.throttled = true
			if q.metrics != nil {
				q.metrics.InvestigationsThrottled.Add(ctx, 1)
			}
		}
		if it.blockedSince.IsZero() {
			it.blockedSince = now
		}
		left := q.maxWait - now.Sub(it.blockedSince)
		if left <= 0 {
			late = append(late, it.req)
			q.removeLocked(k, it.req)
			continue
		}
		wait = sooner(wait, left)
		waiting = true
	}
	if !waiting {
		return late, -1
	}
	if q.starts != nil {
		wait = sooner(wait, q.starts.NextFree())
	}
	return late, max(wait, minBlockedSleep)
}

// finish records how a try ended.
func (q *Queue) finish(ctx context.Context, k key, seq uint64, err error) {
	q.mu.Lock()
	delete(q.inflight, k)
	q.wakeLocked() // a newer term may be waiting for this key
	it := q.items[k]
	if it == nil || (err != nil && ctx.Err() != nil) {
		// Cut short by shutdown or lost leadership: the try does not count. One that
		// completed anyway is done: running it again would deliver it twice.
		q.mu.Unlock()
		return
	}
	req := it.req
	var why GiveUp
	switch {
	case err == nil && it.seq == seq:
		q.removeLocked(k, req)
	case err == nil: // a new firing arrived during the run
		it.tries, it.readySince = 0, q.now()
		it.notBefore, it.throttled = time.Time{}, false
	case errors.Is(err, ErrClusterNotConfigured):
		why = GaveUpClusterNotConfigured
		q.removeLocked(k, req)
	case providers.IsPermanent(err):
		why = GaveUpRefused
		q.removeLocked(k, req)
	case it.tries < len(retryWaits):
		it.notBefore = q.now().Add(retryWaits[it.tries])
		it.readySince = it.notBefore
		it.tries++
	default:
		why = GaveUpModelFailed
		q.removeLocked(k, req)
	}
	q.mu.Unlock()

	switch {
	case why != "":
		q.giveUp(ctx, req, why, err)
	case err != nil:
		logging.WithCluster(q.log, req.Cluster).Error("investigation failed; retrying", "title", req.Title, "err", err)
	}
}

// giveUp counts and logs a request that will not be investigated, then tells
// OnGiveUp. Callers must NOT hold q.mu.
func (q *Queue) giveUp(ctx context.Context, r Request, why GiveUp, err error) {
	if q.metrics != nil {
		q.metrics.InvestigationsDropped.Add(ctx, 1)
	}
	attrs := []any{"title", r.Title, "reason", string(why)}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	logging.WithCluster(q.log, r.Cluster).Error("alert will not be investigated", attrs...)
	if q.OnGiveUp != nil {
		q.OnGiveUp(ctx, r, why)
	}
}

// maybeNotifyThrottle emits a warning log at most once per throttle window.
func (q *Queue) maybeNotifyThrottle() {
	if q.throttled != nil && q.throttled.Allow() {
		q.log.Warn("investigation rate limit engaged; throttling new investigations this window")
	}
}
