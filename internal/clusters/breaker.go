// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	breakerThreshold = 3
	breakerCooldown  = 30 * time.Second
)

type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// Breaker is a per-cluster HTTP transport circuit breaker. It opens after three
// consecutive transport errors, fails fast for 30 seconds, and then allows a
// single half-open trial request through. Any HTTP response (regardless of
// status code) counts as transport success and resets the failure count. Caller
// cancellations (context.Canceled) never affect breaker state.
type Breaker struct {
	cluster string
	now     func() time.Time

	mu        sync.Mutex
	state     breakerState
	failures  int
	openUntil time.Time
	lastErr   error
	epoch     uint64
}

// NewBreaker returns a Breaker for cluster using now as its clock (defaulting
// to time.Now when nil).
func NewBreaker(cluster string, now func() time.Time) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{
		cluster: cluster,
		now:     now,
	}
}

// Wrap returns an http.RoundTripper that guards rt with b.
func (b *Breaker) Wrap(rt http.RoundTripper) http.RoundTripper {
	return &breakerTransport{
		breaker: b,
		base:    rt,
	}
}

// Reset closes the circuit and resets consecutive transport failures.
func (b *Breaker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = breakerClosed
	b.failures = 0
	b.openUntil = time.Time{}
	b.lastErr = nil
	b.epoch++
}

func (b *Breaker) beforeCall() (epoch uint64, isTrial bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case breakerClosed:
		return b.epoch, false, nil
	case breakerOpen:
		if b.now().Before(b.openUntil) {
			return 0, false, b.openErrLocked()
		}
		b.state = breakerHalfOpen
		return b.epoch, true, nil
	case breakerHalfOpen:
		return 0, false, b.openErrLocked()
	default:
		return b.epoch, false, nil
	}
}

func (b *Breaker) afterCall(epoch uint64, isTrial bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if epoch != b.epoch {
		return
	}

	if err == nil {
		b.state = breakerClosed
		b.failures = 0
		b.openUntil = time.Time{}
		b.lastErr = nil
		return
	}

	if errors.Is(err, context.Canceled) {
		if isTrial && b.state == breakerHalfOpen {
			// Release the half-open slot without extending cooldown so the
			// next non-canceled request can probe immediately.
			b.state = breakerOpen
		}
		return
	}

	if isTrial {
		b.state = breakerOpen
		b.failures = breakerThreshold
		b.openUntil = b.now().Add(breakerCooldown)
		b.lastErr = err
		return
	}

	if b.state == breakerClosed {
		b.failures++
		b.lastErr = err
		if b.failures >= breakerThreshold {
			b.state = breakerOpen
			b.openUntil = b.now().Add(breakerCooldown)
		}
	}
}

func (b *Breaker) abortTrial(epoch uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.epoch == epoch && b.state == breakerHalfOpen {
		b.state = breakerOpen
	}
}

func (b *Breaker) openErrLocked() error {
	return fmt.Errorf("cluster %q unreachable (circuit open after %d failures: %w)", b.cluster, breakerThreshold, b.lastErr)
}

type breakerTransport struct {
	breaker *Breaker
	base    http.RoundTripper
}

func (t *breakerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	epoch, isTrial, err := t.breaker.beforeCall()
	if err != nil {
		return nil, err
	}

	completed := false
	defer func() {
		if !completed && isTrial {
			t.breaker.abortTrial(epoch)
		}
	}()

	resp, err := t.base.RoundTrip(req)
	completed = true
	t.breaker.afterCall(epoch, isTrial, err)
	return resp, err
}

func (t *breakerTransport) WrappedRoundTripper() http.RoundTripper {
	return t.base
}
