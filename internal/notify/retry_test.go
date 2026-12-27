// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

// retryClock stands in for time in Multi: every wait is handed to the test, which fires it.
type retryClock struct {
	mu    sync.Mutex
	now   time.Time
	waits chan retryWait
}

type retryWait struct {
	d    time.Duration
	fire chan time.Time
}

func (c *retryClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *retryClock) after(d time.Duration) <-chan time.Time {
	w := retryWait{d: d, fire: make(chan time.Time, 1)}
	c.waits <- w
	return w.fire
}

// next returns the wait Multi is sleeping on.
func (c *retryClock) next(t *testing.T) retryWait {
	t.Helper()
	select {
	case w := <-c.waits:
		return w
	case <-time.After(400 * time.Millisecond):
		t.Fatal("no retry was scheduled")
		return retryWait{}
	}
}

func (c *retryClock) elapse(w retryWait) {
	c.mu.Lock()
	c.now = c.now.Add(w.d)
	now := c.now
	c.mu.Unlock()
	w.fire <- now
}

type retryRig struct {
	m      *Multi
	clock  *retryClock
	logs   *lockedBuffer
	reader *sdkmetric.ManualReader
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newRetryRig(t *testing.T, sinks ...providers.Notifier) retryRig {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	ctr, err := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t").Int64Counter("abandoned")
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	m := NewMulti(slog.New(slog.NewTextHandler(logs, nil)), sinks...)
	clock := &retryClock{now: time.Unix(1_000_000, 0), waits: make(chan retryWait, 1000)}
	m.now, m.after = clock.Now, clock.after
	m.RetryFor(time.Hour, &telemetry.Metrics{DeliveriesAbandoned: ctr})
	t.Cleanup(func() { // no retry goroutine outlives its test
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		m.Drain(ctx)
	})
	return retryRig{m: m, clock: clock, logs: logs, reader: reader}
}

// settle waits for every retry goroutine to end.
func (r retryRig) settle(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() { r.m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("a retry is still running")
	}
}

func (r retryRig) abandoned(t *testing.T) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, p := range sum.DataPoints {
					total += p.Value
				}
			}
		}
	}
	return total
}

// fakeSlack answers each request with the next reply, then 200, and keeps what it accepted.
type fakeSlack struct {
	mu       sync.Mutex
	replies  []slackReply
	requests int
	accepted []map[string]any
	srv      *httptest.Server
}

type slackReply struct {
	status     int
	body       string
	retryAfter string
}

func newFakeSlack(t *testing.T, replies ...slackReply) *fakeSlack {
	t.Helper()
	f := &fakeSlack{replies: replies}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests++
		rep := slackReply{status: http.StatusOK, body: `{"ok":true,"ts":"1.2"}`}
		if len(f.replies) > 0 {
			rep, f.replies = f.replies[0], f.replies[1:]
		}
		if rep.retryAfter != "" {
			w.Header().Set("Retry-After", rep.retryAfter)
		}
		if rep.status == http.StatusOK && !strings.Contains(rep.body, `"ok":false`) {
			var msg map[string]any
			_ = json.Unmarshal(body, &msg)
			f.accepted = append(f.accepted, msg)
		}
		w.WriteHeader(rep.status)
		_, _ = io.WriteString(w, rep.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) counts() (requests, messages int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests, len(f.accepted)
}

func (f *fakeSlack) webhook() *Slack { return &Slack{webhookURL: f.srv.URL, http: f.srv.Client()} }

func (f *fakeSlack) bot() *SlackBot {
	return &SlackBot{token: "xoxb-test", channel: "C1", baseURL: f.srv.URL, http: f.srv.Client()}
}

func (f *fakeSlack) want(t *testing.T, requests, messages int) {
	t.Helper()
	if r, m := f.counts(); r != requests || m != messages {
		t.Fatalf("requests=%d messages=%d, want %d and %d", r, m, requests, messages)
	}
}

var (
	tooMany  = slackReply{status: http.StatusTooManyRequests}
	badGate  = slackReply{status: http.StatusBadGateway}
	finding  = providers.Investigation{Title: "PodDown"}
	detailed = providers.Investigation{Title: "PodDown", Unresolved: []string{"why it stopped"}}
)

func deliverFails(t *testing.T, m *Multi, inv providers.Investigation) {
	t.Helper()
	if err := m.Deliver(context.Background(), inv); err == nil {
		t.Fatal("the first attempt's error must be returned")
	}
}

func TestSlack429IsRetried(t *testing.T) {
	for name, sink := range map[string]func(*fakeSlack) providers.Notifier{
		"webhook": func(f *fakeSlack) providers.Notifier { return f.webhook() },
		"bot":     func(f *fakeSlack) providers.Notifier { return f.bot() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSlack(t, tooMany)
			r := newRetryRig(t, sink(f))
			deliverFails(t, r.m, finding)
			w := r.clock.next(t)
			if w.d != 5*time.Second {
				t.Fatalf("first wait = %v, want 5s", w.d)
			}
			r.clock.elapse(w)
			r.settle(t)
			f.want(t, 2, 1)
			if !strings.Contains(r.logs.String(), "tries=2") {
				t.Fatalf("success must be logged with the number of tries: %s", r.logs)
			}
			if got := r.abandoned(t); got != 0 {
				t.Fatalf("abandoned = %d, want 0", got)
			}
		})
	}
}

func TestRetryAfterIsRespected(t *testing.T) {
	cases := []struct {
		header string
		want   time.Duration
	}{
		{"60", time.Minute},
		{"1", 5 * time.Second},      // shorter than the schedule
		{"99999", 10 * time.Minute}, // capped
		{"soon", 5 * time.Second},   // not seconds
		{"-4", 5 * time.Second},     // nonsense
	}
	for _, tc := range cases {
		t.Run(tc.header, func(t *testing.T) {
			f := newFakeSlack(t, slackReply{status: http.StatusTooManyRequests, retryAfter: tc.header})
			r := newRetryRig(t, f.webhook())
			deliverFails(t, r.m, finding)
			if w := r.clock.next(t); w.d != tc.want {
				t.Fatalf("wait = %v, want %v", w.d, tc.want)
			}
		})
	}
}

func TestOnlyTheFailingSinkIsRetried(t *testing.T) {
	healthy, failing := newFakeSlack(t), newFakeSlack(t, badGate)
	r := newRetryRig(t, healthy.webhook(), failing.webhook())
	deliverFails(t, r.m, finding)
	r.clock.elapse(r.clock.next(t))
	r.settle(t)
	healthy.want(t, 1, 1)
	failing.want(t, 2, 1)
}

func TestSlackDetailFailureIsNotRetried(t *testing.T) {
	ok := slackReply{status: http.StatusOK, body: `{"ok":true,"ts":"1.2"}`}
	t.Run("at the first attempt", func(t *testing.T) {
		f := newFakeSlack(t, ok, badGate)
		r := newRetryRig(t, f.bot())
		deliverFails(t, r.m, detailed)
		r.settle(t)
		f.want(t, 2, 1)
		if got := r.abandoned(t); got != 0 {
			t.Fatalf("the summary landed, abandoned = %d, want 0", got)
		}
	})
	t.Run("on a retry", func(t *testing.T) {
		f := newFakeSlack(t, badGate, ok, badGate)
		r := newRetryRig(t, f.bot())
		deliverFails(t, r.m, detailed)
		r.clock.elapse(r.clock.next(t))
		r.settle(t)
		f.want(t, 3, 1)
		if got := r.abandoned(t); got != 0 {
			t.Fatalf("the summary landed, abandoned = %d, want 0", got)
		}
	})
}

func TestPermanentIsNotRetried(t *testing.T) {
	cases := map[string]slackReply{
		"404":            {status: http.StatusNotFound},
		"not_in_channel": {status: http.StatusOK, body: `{"ok":false,"error":"not_in_channel"}`},
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeSlack(t, reply)
			r := newRetryRig(t, f.bot())
			deliverFails(t, r.m, finding)
			r.settle(t)
			f.want(t, 1, 0)
			if got := r.abandoned(t); got != 1 {
				t.Fatalf("abandoned = %d, want 1", got)
			}
		})
	}
}

func TestRetryStopsAtAPermanentAnswer(t *testing.T) {
	f := newFakeSlack(t, badGate, slackReply{status: http.StatusNotFound})
	r := newRetryRig(t, f.webhook())
	deliverFails(t, r.m, finding)
	r.clock.elapse(r.clock.next(t))
	r.settle(t)
	f.want(t, 2, 0)
	if got := r.abandoned(t); got != 1 {
		t.Fatalf("abandoned = %d, want 1", got)
	}
}

func TestSlackTransientOKFalse(t *testing.T) {
	for _, code := range []string{"ratelimited", "internal_error", "service_unavailable", "fatal_error"} {
		t.Run(code, func(t *testing.T) {
			f := newFakeSlack(t, slackReply{status: http.StatusOK, body: `{"ok":false,"error":"` + code + `"}`})
			r := newRetryRig(t, f.bot())
			deliverFails(t, r.m, finding)
			r.clock.elapse(r.clock.next(t))
			r.settle(t)
			f.want(t, 2, 1)
		})
	}
}

func TestGivesUpAfterAnHour(t *testing.T) {
	down := make([]slackReply, 100)
	for i := range down {
		down[i] = badGate
	}
	f := newFakeSlack(t, down...)
	r := newRetryRig(t, f.webhook())
	start := r.clock.Now()
	deliverFails(t, r.m, finding)

	done := make(chan struct{})
	go func() { r.m.wg.Wait(); close(done) }()
	var waits []time.Duration
	var last time.Duration
	deadline := time.After(400 * time.Millisecond)
	for running := true; running; {
		select {
		case w := <-r.clock.waits:
			waits = append(waits, w.d)
			r.clock.elapse(w)
			last = r.clock.Now().Sub(start)
		case <-done:
			running = false
		case <-deadline:
			t.Fatal("still retrying")
		}
	}
	want := []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i, d := range want {
		if i >= len(waits) || waits[i] != d {
			t.Fatalf("waits = %v, want them to start with %v", waits, want)
		}
	}
	if last > time.Hour || last < 55*time.Minute {
		t.Fatalf("last try after %v, want just within an hour", last)
	}
	f.want(t, len(waits)+1, 0)
	if got := r.abandoned(t); got != 1 {
		t.Fatalf("abandoned = %d, want 1", got)
	}
	if !strings.Contains(r.logs.String(), "title=PodDown") {
		t.Fatalf("the abandon must name the finding: %s", r.logs)
	}
}

// downSink always fails in a way that may pass, and records what it was asked to send.
type downSink struct {
	mu    sync.Mutex
	up    bool
	calls []string
}

func (d *downSink) Deliver(_ context.Context, inv providers.Investigation) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, inv.Title)
	if d.up {
		return nil
	}
	return providers.Transient(context.DeadlineExceeded, 0)
}

func TestAtMost100Waiting(t *testing.T) {
	sink := &downSink{}
	r := newRetryRig(t, sink)
	deliverFails(t, r.m, providers.Investigation{Title: "oldest-finding"})
	for range 99 {
		deliverFails(t, r.m, finding)
	}
	if got := r.abandoned(t); got != 0 {
		t.Fatalf("abandoned = %d with 100 waiting, want 0", got)
	}
	deliverFails(t, r.m, finding)
	for start := time.Now(); r.abandoned(t) != 1; time.Sleep(time.Millisecond) {
		if time.Since(start) > 400*time.Millisecond {
			t.Fatalf("abandoned = %d with 101 waiting, want 1", r.abandoned(t))
		}
	}
	if !strings.Contains(r.logs.String(), "title=oldest-finding") {
		t.Fatalf("the oldest must be the one abandoned: %s", r.logs)
	}
}

func TestDrainTriesOnce(t *testing.T) {
	t.Run("sends what waits", func(t *testing.T) {
		f := newFakeSlack(t, badGate)
		r := newRetryRig(t, f.webhook())
		deliverFails(t, r.m, finding)
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		r.m.Drain(ctx)
		f.want(t, 2, 1)
		if ctx.Err() != nil {
			t.Fatal("Drain did not return once the message was sent")
		}
	})
	t.Run("one attempt only", func(t *testing.T) {
		f := newFakeSlack(t, badGate, badGate, badGate)
		r := newRetryRig(t, f.webhook())
		deliverFails(t, r.m, finding)
		r.m.Drain(context.Background())
		f.want(t, 2, 0)
		if got := r.abandoned(t); got != 1 {
			t.Fatalf("abandoned = %d, want 1", got)
		}
		deliverFails(t, r.m, finding) // after Drain nothing waits any more
		r.settle(t)
		f.want(t, 3, 0)
		if got := r.abandoned(t); got != 2 {
			t.Fatalf("abandoned = %d, want 2", got)
		}
	})
	t.Run("returns when ctx ends", func(t *testing.T) {
		release := make(chan struct{})
		sink := &stuckSink{release: release}
		r := newRetryRig(t, sink)
		t.Cleanup(func() { close(release) })
		deliverFails(t, r.m, finding)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		done := make(chan struct{})
		go func() { r.m.Drain(ctx); close(done) }()
		select {
		case <-done:
		case <-time.After(400 * time.Millisecond):
			t.Fatal("Drain did not return when ctx ended")
		}
	})
}

// stuckSink fails once, then hangs until released, ignoring its context.
type stuckSink struct {
	mu      sync.Mutex
	calls   int
	release chan struct{}
}

func (s *stuckSink) Deliver(context.Context, providers.Investigation) error {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if !first {
		<-s.release
	}
	return providers.Transient(context.DeadlineExceeded, 0)
}

func TestRetryIgnoresTheCallerContext(t *testing.T) {
	f := newFakeSlack(t, badGate)
	r := newRetryRig(t, f.webhook())
	ctx, cancel := context.WithCancel(context.Background())
	if err := r.m.Deliver(ctx, finding); err == nil {
		t.Fatal("want the first error")
	}
	cancel()
	r.clock.elapse(r.clock.next(t))
	r.settle(t)
	f.want(t, 2, 1)
}

func TestNoRetryWithoutRetryFor(t *testing.T) {
	for name, setup := range map[string]func(*Multi){
		"never called": func(*Multi) {},
		"zero":         func(m *Multi) { m.RetryFor(0, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSlack(t, badGate)
			m := NewMulti(slog.New(slog.NewTextHandler(io.Discard, nil)), f.webhook())
			setup(m)
			err := m.Deliver(context.Background(), finding)
			if err == nil || m.WillRetry(err) {
				t.Fatalf("err = %v, WillRetry = %v", err, m.WillRetry(err))
			}
			m.wg.Wait()
			m.Drain(context.Background())
			f.want(t, 1, 0)
		})
	}
	var none *Multi
	none.Drain(context.Background()) // serve without a model has no Multi
}

func TestRetryNeverLogsTheWebhookURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	sink := &Slack{webhookURL: srv.URL + "/services/T0/B0/s3cr3t-path", http: srv.Client()}
	srv.Close() // a transport error, which net/http reports with the URL
	r := newRetryRig(t, sink)
	err := r.m.Deliver(context.Background(), finding)
	if err == nil || !r.m.WillRetry(err) {
		t.Fatalf("a transport error must be retried: %v", err)
	}
	r.m.Drain(context.Background())
	if strings.Contains(err.Error()+r.logs.String(), "s3cr3t") {
		t.Fatalf("the webhook URL leaked: %v\n%s", err, r.logs)
	}
}
