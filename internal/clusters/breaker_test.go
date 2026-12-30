// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/config"
)

type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{cur: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newHTTPResponse(status int) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
	}
}

func doBreakerRequest(t *testing.T, rt http.RoundTripper) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.example.net/version", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	return rt.RoundTrip(req)
}

func closeResponse(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

func TestBreakerOpensAfterThreeTransportErrors(t *testing.T) {
	t.Parallel()

	clock := newFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	b := NewBreaker("prod-a", clock.Now)

	opErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	trialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}

	var calls atomic.Int32
	trialStarted := make(chan struct{})
	releaseTrial := make(chan struct{})

	var mu sync.Mutex
	mode := "fail-op"

	rt := b.Wrap(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		calls.Add(1)
		mu.Lock()
		m := mode
		mu.Unlock()

		switch m {
		case "fail-op":
			return nil, opErr
		case "block-trial-fail":
			close(trialStarted)
			<-releaseTrial
			return nil, trialErr
		case "ok":
			return newHTTPResponse(http.StatusOK), nil
		default:
			return nil, errors.New("unexpected test mode")
		}
	}))

	// 3 consecutive transport errors open the circuit.
	for i := 1; i <= 3; i++ {
		resp, err := doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(err, opErr) {
			t.Fatalf("call %d: err = %v, want %v", i, err, opErr)
		}
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("inner calls after 3 errors = %d, want 3", got)
	}

	// 4th call fails fast without calling inner RoundTripper.
	resp, err := doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil {
		t.Fatal("call 4: expected circuit-open error, got nil")
	}
	wantPrefix := `cluster "prod-a" unreachable (circuit open after 3 failures: `
	if !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("call 4: err = %q, want prefix %q", err.Error(), wantPrefix)
	}
	if !errors.Is(err, opErr) {
		t.Fatalf("call 4: errors.Is(err, opErr) = false (err=%v)", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("inner calls after fast-fail = %d, want 3", got)
	}

	// Just before cooldown elapses, still fails fast.
	clock.Advance(29 * time.Second)
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !errors.Is(err, opErr) {
		t.Fatalf("at +29s: err = %v, want circuit-open wrapping %v", err, opErr)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("inner calls at +29s = %d, want 3", got)
	}

	// At +30s, half-open lets exactly one trial call through while concurrent calls fail fast.
	clock.Advance(time.Second)
	mu.Lock()
	mode = "block-trial-fail"
	mu.Unlock()

	trialDone := make(chan error, 1)
	go func() {
		r, callErr := doBreakerRequest(t, rt)
		closeResponse(r)
		trialDone <- callErr
	}()

	<-trialStarted

	// Concurrent call while trial is in flight must fail fast.
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("concurrent half-open call: err = %v, want prefix %q", err, wantPrefix)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("inner calls during half-open = %d, want 4", got)
	}

	// Trial fails -> circuit re-opens for another 30s with the new error.
	close(releaseTrial)
	if err := <-trialDone; !errors.Is(err, trialErr) {
		t.Fatalf("trial err = %v, want %v", err, trialErr)
	}

	clock.Advance(29 * time.Second)
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !errors.Is(err, trialErr) {
		t.Fatalf("at +59s after failed trial: err = %v, want circuit-open wrapping %v", err, trialErr)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("inner calls at +59s = %d, want 4", got)
	}

	// At +60s, a new trial succeeds and closes the circuit.
	clock.Advance(time.Second)
	mu.Lock()
	mode = "ok"
	mu.Unlock()

	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err != nil {
		t.Fatalf("recovery trial: err = %v, want nil", err)
	}
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("recovery trial: status = %v, want 200", resp)
	}

	// Subsequent calls proceed normally.
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err != nil {
		t.Fatalf("post-recovery call: err = %v, want nil", err)
	}
	if got := calls.Load(); got != 6 {
		t.Fatalf("inner calls after recovery = %d, want 6", got)
	}
}

func TestBreakerIgnoresHTTPErrors(t *testing.T) {
	t.Parallel()

	clock := newFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	b := NewBreaker("prod-a", clock.Now)

	netErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}

	type step struct {
		status int
		err    error
	}
	steps := []step{
		{status: http.StatusUnauthorized},
		{status: http.StatusForbidden},
		{status: http.StatusInternalServerError},
		{err: netErr},
		{err: netErr},
		{status: http.StatusUnauthorized}, // resets consecutive error count
		{err: netErr},
		{err: netErr},
		{status: http.StatusForbidden}, // resets consecutive error count
		{err: netErr},
		{err: netErr},
		{status: http.StatusInternalServerError}, // resets consecutive error count
		{err: netErr},
		{err: netErr},
	}

	var idx int
	rt := b.Wrap(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if idx >= len(steps) {
			return nil, netErr
		}
		s := steps[idx]
		idx++
		if s.err != nil {
			return nil, s.err
		}
		return newHTTPResponse(s.status), nil
	}))

	for i, s := range steps {
		resp, err := doBreakerRequest(t, rt)
		if s.err != nil {
			closeResponse(resp)
			if !errors.Is(err, s.err) {
				t.Fatalf("step %d: err = %v, want %v", i, err, s.err)
			}
			continue
		}
		if err != nil {
			closeResponse(resp)
			t.Fatalf("step %d (HTTP %d): unexpected err = %v", i, s.status, err)
		}
		if resp.StatusCode != s.status {
			closeResponse(resp)
			t.Fatalf("step %d: status = %d, want %d", i, resp.StatusCode, s.status)
		}
		closeResponse(resp)
	}

	// One more consecutive transport error (3rd in a row) opens the circuit.
	resp, err := doBreakerRequest(t, rt)
	closeResponse(resp)
	if !errors.Is(err, netErr) {
		t.Fatalf("3rd consecutive transport error: err = %v, want %v", err, netErr)
	}

	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !strings.Contains(err.Error(), "circuit open after 3 failures") {
		t.Fatalf("after 3rd consecutive error: err = %v, want circuit open", err)
	}
}

func TestBreakerResetClosesIt(t *testing.T) {
	t.Parallel()

	clock := newFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	b := NewBreaker("prod-a", clock.Now)

	netErr := errors.New("dial tcp: connection refused")
	var fail atomic.Bool
	fail.Store(true)
	var calls atomic.Int32

	rt := b.Wrap(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		calls.Add(1)
		if fail.Load() {
			return nil, netErr
		}
		return newHTTPResponse(http.StatusOK), nil
	}))

	for range 3 {
		resp, err := doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(err, netErr) {
			t.Fatalf("expected %v, got %v", netErr, err)
		}
	}

	// Circuit is open.
	resp, err := doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !strings.Contains(err.Error(), "circuit open after 3 failures") {
		t.Fatalf("expected open circuit, got %v", err)
	}

	// Reset closes circuit and clears failure counter.
	b.Reset()
	fail.Store(false)

	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err != nil {
		t.Fatalf("after Reset: err = %v, want nil", err)
	}

	// Two failures after Reset must not open the circuit.
	fail.Store(true)
	for range 2 {
		resp, err = doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(err, netErr) {
			t.Fatalf("post-reset failure: err = %v, want %v", err, netErr)
		}
	}
	before := calls.Load()
	fail.Store(false)
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err != nil {
		t.Fatalf("call after 2 post-reset failures: err = %v, want nil", err)
	}
	if calls.Load() != before+1 {
		t.Fatalf("expected call to reach inner transport")
	}
}

func TestBreakerIgnoresContextCanceled(t *testing.T) {
	t.Parallel()

	clock := newFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	b := NewBreaker("prod-a", clock.Now)

	netErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	wrappedCancel := fmt.Errorf("request aborted: %w", context.Canceled)
	urlCancel := &url.Error{Op: "Get", URL: "https://api.example.net/version", Err: context.Canceled}

	var nextErr error
	var calls atomic.Int32
	rt := b.Wrap(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		calls.Add(1)
		if nextErr != nil {
			return nil, nextErr
		}
		return newHTTPResponse(http.StatusOK), nil
	}))

	// 2 transport errors, followed by several canceled requests: must NOT trip breaker.
	nextErr = netErr
	for range 2 {
		resp, err := doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(err, netErr) {
			t.Fatalf("expected %v, got %v", netErr, err)
		}
	}

	for _, cErr := range []error{context.Canceled, wrappedCancel, urlCancel, context.Canceled} {
		nextErr = cErr
		resp, err := doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	}

	// Breaker is still closed; 1 more real transport error is the 3rd consecutive failure and opens it.
	nextErr = netErr
	resp, err := doBreakerRequest(t, rt)
	closeResponse(resp)
	if !errors.Is(err, netErr) {
		t.Fatalf("3rd real failure: err = %v, want %v", err, netErr)
	}

	// Confirm circuit is now open.
	before := calls.Load()
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !strings.Contains(err.Error(), "circuit open after 3 failures") {
		t.Fatalf("expected open circuit, got %v", err)
	}
	if calls.Load() != before {
		t.Fatalf("expected fast-fail without calling inner transport")
	}

	// Half-open trial canceled by caller must NOT wedge half-open or extend cooldown.
	clock.Advance(30 * time.Second)
	nextErr = urlCancel
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled half-open trial: err = %v, want context.Canceled", err)
	}

	// Immediately (no extra 30s wait), next call runs as the trial and closes the circuit on success.
	nextErr = nil
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err != nil {
		t.Fatalf("trial immediately after canceled trial: err = %v, want nil", err)
	}

	// Context DeadlineExceeded IS a transport failure and MUST open the circuit after 3 errors.
	nextErr = &url.Error{Op: "Get", URL: "https://api.example.net/version", Err: context.DeadlineExceeded}
	for range 3 {
		resp, err = doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline exceeded call: err = %v, want context.DeadlineExceeded", err)
		}
	}
	resp, err = doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !strings.Contains(err.Error(), "circuit open after 3 failures") {
		t.Fatalf("after 3 DeadlineExceeded errors: err = %v, want circuit open", err)
	}
}

func TestBreakerWrapImplementsWrappedRoundTripper(t *testing.T) {
	t.Parallel()

	b := NewBreaker("prod-a", nil)
	inner := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return newHTTPResponse(http.StatusOK), nil
	})
	wrapped := b.Wrap(inner)

	type wrapper interface {
		WrappedRoundTripper() http.RoundTripper
	}
	w, ok := wrapped.(wrapper)
	if !ok {
		t.Fatalf("wrapped transport %T does not implement WrappedRoundTripper()", wrapped)
	}
	if w.WrappedRoundTripper() == nil {
		t.Fatal("WrappedRoundTripper() returned nil")
	}
}

func TestBreakerConcurrent(t *testing.T) {
	t.Parallel()

	clock := newFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	b := NewBreaker("prod-a", clock.Now)

	netErr := errors.New("dial tcp: i/o timeout")
	var seq atomic.Int64

	rt := b.Wrap(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		n := seq.Add(1)
		switch n % 5 {
		case 0:
			return newHTTPResponse(http.StatusOK), nil
		case 1:
			return newHTTPResponse(http.StatusInternalServerError), nil
		case 2:
			return nil, context.Canceled
		default:
			return nil, netErr
		}
	}))

	const workers = 16
	const iters = 60

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				resp, _ := doBreakerRequest(t, rt)
				closeResponse(resp)
				if (id+i)%11 == 0 {
					clock.Advance(15 * time.Second)
				}
				if (id+i)%23 == 0 {
					b.Reset()
				}
			}
		}(w)
	}
	wg.Wait()
}

type failingPresigner struct {
	calls atomic.Int32
	err   error
}

func (p *failingPresigner) PresignGetCallerIdentity(_ context.Context, _ string) (string, error) {
	p.calls.Add(1)
	return "", p.err
}

func TestRestConfigBreakerOutermostEKS(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t, "api.eks.example.net", nil)
	clock := newFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	b := NewBreaker("eks-a", clock.Now)

	stsErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("sts unreachable")}
	presigner := &failingPresigner{err: stsErr}

	entry := config.ClusterEntry{
		Name:          "eks-a",
		Environment:   "production",
		Server:        api.server.URL,
		TLSServerName: "api.eks.example.net",
		CAData:        string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type: config.ClusterAuthEKS,
		},
		Cloud: &config.Cloud{
			Provider:    config.CloudAWS,
			Region:      "eu-west-1",
			ClusterName: "eks-a",
			RoleARN:     "arn:aws:iam::123456789012:role/runlore",
		},
	}

	cfg, err := RestConfig(entry, Sources{
		Roles: NewRoleCache(aws.Config{Region: "eu-west-1"}, "runlore-test", nil),
		Presign: func(_ aws.Config) Presigner {
			return presigner
		},
		Breaker: b,
	})
	if err != nil {
		t.Fatalf("RestConfig() err = %v", err)
	}

	rt, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatalf("rest.TransportFor() err = %v", err)
	}

	// 3 STS presign failures trip the outermost breaker.
	for i := 1; i <= 3; i++ {
		resp, callErr := doBreakerRequest(t, rt)
		closeResponse(resp)
		if !errors.Is(callErr, stsErr) {
			t.Fatalf("call %d: err = %v, want %v", i, callErr, stsErr)
		}
	}
	if got := presigner.calls.Load(); got != 3 {
		t.Fatalf("presigner calls = %d, want 3", got)
	}

	// 4th call fails fast in the breaker without invoking STS again.
	resp, err := doBreakerRequest(t, rt)
	closeResponse(resp)
	if err == nil || !strings.Contains(err.Error(), `cluster "eks-a" unreachable (circuit open after 3 failures:`) {
		t.Fatalf("call 4: err = %v, want circuit-open error", err)
	}
	if !errors.Is(err, stsErr) {
		t.Fatalf("call 4: errors.Is(err, stsErr) = false (err=%v)", err)
	}
	if got := presigner.calls.Load(); got != 3 {
		t.Fatalf("presigner calls after open circuit = %d, want 3 (STS should not be called)", got)
	}
}

func TestRestConfigWithoutBreakerLeavesUnwrapped(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t, "api.example.net", nil)
	tokFile := writeTempFile(t, "token", "t0k3n")

	entry := config.ClusterEntry{
		Name:          "prod-a",
		Environment:   "production",
		Server:        api.server.URL,
		TLSServerName: "api.example.net",
		CAData:        string(api.pki.caPEM),
		Auth: config.ClusterAuth{
			Type:      config.ClusterAuthBearerTokenFile,
			TokenFile: tokFile,
		},
	}

	cfg, err := RestConfig(entry, Sources{})
	if err != nil {
		t.Fatalf("RestConfig() err = %v", err)
	}

	rt, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatalf("rest.TransportFor() err = %v", err)
	}

	type wrapper interface {
		WrappedRoundTripper() http.RoundTripper
	}
	for cur := rt; cur != nil; {
		if _, isBreaker := cur.(*breakerTransport); isBreaker {
			t.Fatal("RestConfig with nil Breaker unexpectedly wrapped transport with breakerTransport")
		}
		w, ok := cur.(wrapper)
		if !ok {
			break
		}
		cur = w.WrappedRoundTripper()
	}
}
