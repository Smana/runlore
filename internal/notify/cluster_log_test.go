// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

type stubDeliverer struct {
	errs []error
	i    int
}

func (s *stubDeliverer) Deliver(_ context.Context, _ providers.Investigation) error {
	if s.i >= len(s.errs) {
		return nil
	}
	err := s.errs[s.i]
	s.i++
	return err
}

func assertNotifyJSONLogCluster(t *testing.T, raw string, wantMsg, wantCluster string) {
	t.Helper()
	matched := 0
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal %q: %v", line, err)
		}
		if rec["msg"] != wantMsg {
			continue
		}
		matched++
		count := strings.Count(line, `"cluster":`)
		if wantCluster == "" {
			if count != 0 {
				t.Errorf("msg=%q: single-cluster emitted cluster key: %s", wantMsg, line)
			}
			continue
		}
		if count != 1 || rec["cluster"] != wantCluster {
			t.Errorf("msg=%q: want 1 cluster=%q key, got count=%d line=%s", wantMsg, wantCluster, count, line)
		}
	}
	if matched == 0 {
		t.Fatalf("did not find msg=%q in:\n%s", wantMsg, raw)
	}
}

func TestMultiDeliverRetryClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name+"/permanent_abandon", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			m := NewMulti(log, &stubDeliverer{errs: []error{errors.New("400 bad request")}})
			_ = m.Deliver(context.Background(), providers.Investigation{
				Title:   "OOMKilled",
				Cluster: tc.cluster,
			})
			assertNotifyJSONLogCluster(t, buf.String(), "delivery failed", tc.cluster)
			assertNotifyJSONLogCluster(t, buf.String(), "delivery abandoned", tc.cluster)
		})

		t.Run(tc.name+"/retry_succeeds", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			m := NewMulti(log, &stubDeliverer{errs: []error{
				providers.Transient(errors.New("503 unavailable"), 0),
				nil,
			}})
			m.RetryFor(time.Hour, nil)
			m.after = func(time.Duration) <-chan time.Time {
				ch := make(chan time.Time, 1)
				ch <- time.Now()
				return ch
			}
			_ = m.Deliver(context.Background(), providers.Investigation{
				Title:   "OOMKilled",
				Cluster: tc.cluster,
			})
			m.wg.Wait()
			assertNotifyJSONLogCluster(t, buf.String(), "delivery failed", tc.cluster)
			assertNotifyJSONLogCluster(t, buf.String(), "delivery succeeded after retrying", tc.cluster)
		})
	}
}

type stubProgressDeliverer struct {
	err error
}

func (s *stubProgressDeliverer) Deliver(_ context.Context, _ providers.Investigation) error {
	return nil
}

func (s *stubProgressDeliverer) DeliverProgress(_ context.Context, _ providers.ProgressUpdate) error {
	return s.err
}

func TestMultiDeliverProgressClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			m := NewMulti(log, &stubProgressDeliverer{err: errors.New("slack 500")})
			_ = m.DeliverProgress(context.Background(), providers.ProgressUpdate{
				Title:    "HarborDown",
				Cluster:  tc.cluster,
				Step:     2,
				MaxSteps: 20,
			})
			assertNotifyJSONLogCluster(t, buf.String(), "progress delivery failed (swallowed)", tc.cluster)
		})
	}
}
