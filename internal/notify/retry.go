// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/telemetry"
)

// retryWaits is the pause before each new try; the last one repeats.
var retryWaits = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}

const (
	// maxWaiting bounds the deliveries held for a retry; beyond it the oldest is abandoned.
	maxWaiting = 100
	// maxRetryAfter caps the wait a server can ask for.
	maxRetryAfter = 10 * time.Minute
)

// errSummaryDelivered marks a failure that came after the message itself landed: there is
// nothing to send again and nothing was lost.
var errSummaryDelivered = errors.New("summary delivered")

// FanOut is implemented by a notifier that sends to several destinations. Multi delivers
// to each one alone, so that a retry never repeats a message a working one already got.
type FanOut interface {
	Destinations() []providers.Notifier
}

// TransientStatus marks err as one that may pass when resp is a 429 or a 5xx, with the
// wait its Retry-After header asks for.
func TransientStatus(err error, resp *http.Response) error {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < http.StatusInternalServerError {
		return err
	}
	return providers.Transient(err, retryAfter(resp))
}

// retryAfter reads Retry-After in seconds, capped at maxRetryAfter; zero when there is none.
func retryAfter(resp *http.Response) time.Duration {
	secs, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(min(secs, int(maxRetryAfter/time.Second))) * time.Second
}

// delivery is one message for one destination that waits for another try.
type delivery struct {
	send    func(context.Context) error
	title   string
	cluster string
	sink    string
	start   time.Time     // when the first attempt failed
	evicted chan struct{} // closed when newer deliveries push this one out
}

// RetryFor makes m try a failed delivery again for up to d. Zero means one attempt.
// Call it before the first delivery: it is not safe concurrently with one.
func (m *Multi) RetryFor(d time.Duration, metrics *telemetry.Metrics) {
	m.retryFor, m.metrics = d, metrics
}

// WillRetry reports whether a delivery that returned err is being tried again.
func (m *Multi) WillRetry(err error) bool {
	_, ok := providers.IsTransient(err)
	return ok && m.retryFor > 0
}

// Drain gives every waiting delivery one last attempt, within ctx.
func (m *Multi) Drain(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.drainCtx == nil {
		m.drainCtx = ctx
		close(m.draining)
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// failed decides what becomes of a first attempt that returned err.
func (m *Multi) failed(sink providers.Notifier, title, cluster string, send func(context.Context) error, err error) {
	if errors.Is(err, errSummaryDelivered) {
		return
	}
	d := &delivery{send: send, title: redact.Secrets(title), cluster: cluster, sink: fmt.Sprintf("%T", sink), evicted: make(chan struct{})}
	if !m.WillRetry(err) {
		m.abandon(d, 1, "cannot be retried", err)
		return
	}
	d.start = m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drainCtx != nil {
		m.abandon(d, 1, "shutting down", err)
		return
	}
	if len(m.waiting) >= maxWaiting {
		// The evicted delivery's own goroutine abandons it, after any attempt in flight.
		close(m.waiting[0].evicted)
		m.waiting = slices.Delete(m.waiting, 0, 1)
	}
	m.waiting = append(m.waiting, d)
	m.wg.Add(1)
	go m.retry(d, err)
}

// retry tries d again until it lands, fails for good, or runs out of time. It never uses
// the context of the caller of Deliver, which may have ended.
func (m *Multi) retry(d *delivery, err error) {
	defer m.wg.Done()
	defer m.forget(d)
	for tries := 1; ; tries++ {
		asked, ok := providers.IsTransient(err)
		if !ok {
			m.abandon(d, tries, "cannot be retried", err)
			return
		}
		wait := max(retryWaits[min(tries, len(retryWaits))-1], asked)
		if m.now().Add(wait).Sub(d.start) > m.retryFor {
			m.abandon(d, tries, "out of time", err)
			return
		}
		select {
		case <-d.evicted:
			m.abandon(d, tries, "too many deliveries waiting", err)
			return
		case <-m.draining:
			if err = d.send(m.drainCtx); !m.landed(d, tries+1, err) {
				m.abandon(d, tries+1, "shutting down", err)
			}
			return
		case <-m.after(wait):
		}
		if err = d.send(context.Background()); m.landed(d, tries+1, err) {
			return
		}
	}
}

// landed logs and reports a retry that leaves nothing more to send.
func (m *Multi) landed(d *delivery, tries int, err error) bool {
	log := logging.WithCluster(m.log, d.cluster)
	switch {
	case err == nil:
		log.Info("delivery succeeded after retrying", "tries", tries, "title", d.title, "sink", d.sink)
	case errors.Is(err, errSummaryDelivered):
		log.Warn("delivery succeeded in part after retrying", "tries", tries, "title", d.title, "sink", d.sink, "err", err)
	default:
		return false
	}
	return true
}

func (m *Multi) abandon(d *delivery, tries int, reason string, err error) {
	logging.WithCluster(m.log, d.cluster).Error("delivery abandoned", "reason", reason, "tries", tries, "title", d.title, "sink", d.sink, "err", err)
	if m.metrics != nil && m.metrics.DeliveriesAbandoned != nil {
		m.metrics.DeliveriesAbandoned.Add(context.Background(), 1)
	}
}

func (m *Multi) forget(d *delivery) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := slices.Index(m.waiting, d); i >= 0 {
		m.waiting = slices.Delete(m.waiting, i, i+1)
	}
}
