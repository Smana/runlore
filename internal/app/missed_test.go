// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

// missedSink records what the reporter sends. With block set, a send waits for it.
type missedSink struct {
	mu    sync.Mutex
	got   []providers.Missed
	sent  chan struct{}
	block chan struct{}
}

func newMissedSink() *missedSink { return &missedSink{sent: make(chan struct{}, 100)} }

func (s *missedSink) DeliverMissed(ctx context.Context, m providers.Missed) error {
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.got = append(s.got, m)
	s.mu.Unlock()
	s.sent <- struct{}{}
	return nil
}

func (s *missedSink) wait(t *testing.T) providers.Missed {
	t.Helper()
	select {
	case <-s.sent:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("no message sent")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got[len(s.got)-1]
}

func (s *missedSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

// missedRig is a reporter whose clock and group timer only move when the test says.
type missedRig struct {
	m      *missedReporter
	sink   *missedSink
	mu     sync.Mutex
	now    time.Time
	timers []chan time.Time
}

func newMissedRig(t *testing.T) *missedRig {
	t.Helper()
	r := &missedRig{sink: newMissedSink(), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	r.m = newMissedReporter(r.sink, discardLog())
	r.m.now = func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now }
	r.m.after = func(d time.Duration) <-chan time.Time {
		if d != time.Minute {
			t.Errorf("group wait = %s, want 1m", d)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		c := make(chan time.Time, 1)
		r.timers = append(r.timers, c)
		return c
	}
	t.Cleanup(func() { r.m.Drain(context.Background()) })
	return r
}

func (r *missedRig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = r.now.Add(d)
}

// fire ends the oldest running group wait.
func (r *missedRig) fire(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.timers) == 0 {
		t.Fatal("no group is waiting")
	}
	r.timers[0] <- r.now
	r.timers = r.timers[1:]
}

func (r *missedRig) waiting() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.timers)
}

func alert(title, key string) investigate.Request {
	return investigate.Request{
		Source: investigate.SourceAlert, Title: title, TriggerKey: key,
		Workload: providers.Workload{Namespace: "apps", Name: "web"},
	}
}

func titles(m providers.Missed) []string {
	var out []string
	for _, a := range m.Alerts {
		out = append(out, a.Title)
	}
	return out
}

func TestOneMessagePerMinute(t *testing.T) {
	r := newMissedRig(t)
	for i := range 8 {
		r.m.Add(alert(fmt.Sprintf("A%d", i), fmt.Sprintf("k%d", i)), investigate.GaveUpNoSlot)
		r.advance(time.Second)
	}
	if r.sink.count() != 0 {
		t.Fatal("sent before the minute was over")
	}
	r.fire(t)
	got := r.sink.wait(t)
	if want := []string{"A0", "A1", "A2", "A3", "A4"}; !slices.Equal(titles(got), want) || got.More != 3 {
		t.Fatalf("message = %v and %d more, want %v and 3 more", titles(got), got.More, want)
	}
	if got.Alerts[0].Resource != "apps/web" || got.Alerts[0].Reason != "the hourly limit left no free slot in time" {
		t.Fatalf("alert = %+v", got.Alerts[0])
	}
	if r.waiting() != 0 || r.sink.count() != 1 {
		t.Fatalf("messages = %d, groups still waiting = %d", r.sink.count(), r.waiting())
	}
}

func TestSameTriggerOncePerHour(t *testing.T) {
	r := newMissedRig(t)
	r.m.Add(alert("PodDown", "k"), investigate.GaveUpModelFailed)
	r.fire(t)
	r.sink.wait(t)

	r.advance(30 * time.Minute)
	r.m.Add(alert("PodDown", "k"), investigate.GaveUpNoSlot)
	if r.waiting() != 0 {
		t.Fatal("reported again after 30 minutes")
	}

	r.advance(31 * time.Minute)
	r.m.Add(alert("PodDown", "k"), investigate.GaveUpModelFailed)
	r.fire(t)
	r.sink.wait(t)
	if r.sink.count() != 2 {
		t.Fatalf("messages = %d, want 2", r.sink.count())
	}
}

// Without a TriggerKey the source, resource and title identify the alert.
func TestNoTriggerKeyIsStillLimited(t *testing.T) {
	r := newMissedRig(t)
	other := alert("PodDown", "")
	other.Workload.Name = "api"
	r.m.Add(alert("PodDown", ""), investigate.GaveUpRefused)
	r.m.Add(alert("PodDown", ""), investigate.GaveUpRefused)
	r.m.Add(other, investigate.GaveUpRefused)
	r.fire(t)
	got := r.sink.wait(t)
	if len(got.Alerts) != 2 || got.More != 0 {
		t.Fatalf("message = %+v, want the two resources once each", got)
	}
}

func TestCoalescedNamesEveryAlert(t *testing.T) {
	r := newMissedRig(t)
	batch := alert("PodDown", "k1")
	batch.BatchSummary = "2 correlated alerts: HighLatency×1, PodDown×1"
	batch.BatchKeys = []string{"k1", "k2"}
	batch.CoalescedWorkloads = []string{"apps/api"}
	r.m.Add(batch, investigate.GaveUpModelFailed)
	r.fire(t)
	got := r.sink.wait(t)
	if got.Alerts[0].Title != batch.BatchSummary || got.Alerts[0].Resource != "apps/web, apps/api" {
		t.Fatalf("alert = %+v", got.Alerts[0])
	}

	// Both alerts have been reported: neither is again within the hour.
	r.m.Add(alert("HighLatency", "k2"), investigate.GaveUpModelFailed)
	if r.waiting() != 0 {
		t.Fatal("a member of a reported batch was reported again")
	}
	// A batch with an alert not yet reported is not lost behind its representative.
	batch.BatchKeys = []string{"k1", "k3"}
	r.m.Add(batch, investigate.GaveUpModelFailed)
	if r.waiting() != 1 {
		t.Fatal("a batch with a new alert was not reported")
	}
}

func TestReasons(t *testing.T) {
	want := map[investigate.GiveUp]string{
		investigate.GaveUpModelFailed: "the model did not answer after 4 tries",
		investigate.GaveUpRefused:     "the model refused the request",
		investigate.GaveUpNoSlot:      "the hourly limit left no free slot in time",
	}
	r := newMissedRig(t)
	for why := range want {
		r.m.Add(alert(string(why), string(why)), why)
	}
	r.fire(t)
	got := r.sink.wait(t)
	if len(got.Alerts) != len(want) {
		t.Fatalf("alerts = %+v", got.Alerts)
	}
	for _, a := range got.Alerts {
		if a.Reason != want[investigate.GiveUp(a.Title)] {
			t.Errorf("%s: reason = %q", a.Title, a.Reason)
		}
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	const token = "ghp_0123456789abcdefghijABCDEFGHIJ"
	r := newMissedRig(t)
	a := alert("leak "+token, "k")
	a.Workload.Name = token
	r.m.Add(a, investigate.GaveUpRefused)
	r.fire(t)
	got := r.sink.wait(t).Alerts[0]
	if strings.Contains(got.Title+got.Resource, token) || !strings.Contains(got.Title, "[REDACTED]") {
		t.Fatalf("alert = %+v", got)
	}
}

func TestLastReportsArePruned(t *testing.T) {
	r := newMissedRig(t)
	// 10,000 triggers over two hours, one group a minute.
	for i := range 10_000 {
		r.m.Add(alert("A", fmt.Sprintf("k%d", i)), investigate.GaveUpNoSlot)
		if i%84 == 83 {
			r.advance(time.Minute)
			r.fire(t)
			r.sink.wait(t)
		}
	}
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	// At most an hour of them, that is 60 groups, is left.
	if n := len(r.m.last); n > 61*84 {
		t.Fatalf("remembered triggers = %d, want at most %d", n, 61*84)
	}
}

func TestDrainSends(t *testing.T) {
	r := newMissedRig(t)
	r.m.Add(alert("PodDown", "k"), investigate.GaveUpNoSlot)
	r.m.Drain(context.Background())
	r.sink.wait(t)
	if r.sink.count() != 1 {
		t.Fatalf("messages after Drain = %d, want 1", r.sink.count())
	}
	// A request given up after the drain is sent at once: no minute is left to wait.
	r.m.Add(alert("Late", "late"), investigate.GaveUpNoSlot)
	if r.sink.wait(t); r.sink.count() != 2 {
		t.Fatalf("messages = %d, want 2", r.sink.count())
	}
}

// Add runs on the queue's worker: a sink that hangs must not hold it, and Drain
// stops waiting when its context ends.
func TestSlowSinkBlocksNeitherAddNorDrain(t *testing.T) {
	r := newMissedRig(t)
	r.sink.block = make(chan struct{})
	t.Cleanup(func() { close(r.sink.block) })
	r.m.Add(alert("A", "a"), investigate.GaveUpNoSlot)
	r.fire(t) // the send is now stuck
	r.m.Add(alert("B", "b"), investigate.GaveUpNoSlot)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { r.m.Drain(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("Drain outlived its context")
	}
}

func TestMergeBatchKeepsEveryAlertForTheReport(t *testing.T) {
	a, b := alert("PodDown", "k1"), alert("HighLatency", "")
	a.Fingerprint, b.Fingerprint = "f1", "f2"
	b.Workload.Name = "api"

	got := mergeBatch([]investigate.Request{a, b})
	if got.BatchSummary != "2 correlated alerts: HighLatency×1, PodDown×1" || got.Message != got.BatchSummary {
		t.Fatalf("summary = %q, message = %q", got.BatchSummary, got.Message)
	}
	if want := []string{"k1", "alert|apps/api|HighLatency"}; !slices.Equal(got.BatchKeys, want) {
		t.Fatalf("keys = %v, want %v", got.BatchKeys, want)
	}
	if !slices.Equal(got.Fingerprints, []string{"f1", "f2"}) || !slices.Equal(got.CoalescedWorkloads, []string{"apps/api"}) {
		t.Fatalf("request = %+v", got)
	}
	if one := mergeBatch([]investigate.Request{a}); one.BatchSummary != "" || one.BatchKeys != nil {
		t.Fatalf("a single alert is no batch: %+v", one)
	}
}

func TestMissedReasonText(t *testing.T) {
	const token = "ghp_0123456789abcdefghijABCDEFGHIJ"

	tests := []struct {
		name          string
		clusterLabels []string
		req           investigate.Request
		why           investigate.GiveUp
		wantReason    string
		wantNoToken   bool
	}{
		{
			name:          "no cluster label with custom labels",
			clusterLabels: []string{"target_cluster", "cluster"},
			req:           alert("PodDown", "k1"),
			why:           investigate.GaveUpNoClusterLabel,
			wantReason:    "the alert carries none of the cluster labels (target_cluster, cluster)",
		},
		{
			name:          "no cluster label with default labels",
			clusterLabels: nil,
			req:           alert("PodDown", "k2"),
			why:           investigate.GaveUpNoClusterLabel,
			wantReason:    "the alert carries none of the cluster labels (cluster)",
		},
		{
			name:          "cluster not configured from label",
			clusterLabels: []string{"target_cluster", "cluster"},
			req: investigate.Request{
				Source:     investigate.SourceAlert,
				Title:      "PodDown",
				TriggerKey: "k3",
				Workload:   providers.Workload{Namespace: "apps", Name: "web"},
				Labels:     map[string]string{"target_cluster": "staging-b", "cluster": "central"},
			},
			why:        investigate.GaveUpClusterNotConfigured,
			wantReason: `cluster "staging-b" is not configured`,
		},
		{
			name:          "cluster not configured from req.Cluster",
			clusterLabels: []string{"cluster"},
			req: investigate.Request{
				Source:     investigate.SourceAlert,
				Title:      "PodDown",
				TriggerKey: "k4",
				Cluster:    "staging-b",
				Workload:   providers.Workload{Namespace: "apps", Name: "web"},
			},
			why:        investigate.GaveUpClusterNotConfigured,
			wantReason: `cluster "staging-b" is not configured`,
		},
		{
			name:          "cluster not configured redacts secret token",
			clusterLabels: []string{"cluster"},
			req: investigate.Request{
				Source:     investigate.SourceAlert,
				Title:      "PodDown",
				TriggerKey: "k5",
				Workload:   providers.Workload{Namespace: "apps", Name: "web"},
				Labels:     map[string]string{"cluster": "bad-" + token},
			},
			why:         investigate.GaveUpClusterNotConfigured,
			wantNoToken: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newMissedRig(t)
			r.m.withClusterLabels(tc.clusterLabels)
			r.m.Add(tc.req, tc.why)
			r.fire(t)
			got := r.sink.wait(t)
			if len(got.Alerts) != 1 {
				t.Fatalf("alerts = %+v, want 1", got.Alerts)
			}
			reason := got.Alerts[0].Reason
			if tc.wantNoToken {
				if strings.Contains(reason, token) || !strings.Contains(reason, "[REDACTED]") {
					t.Fatalf("reason = %q, want redacted token", reason)
				}
				return
			}
			if reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tc.wantReason)
			}
		})
	}
}

func TestMissedDistinctUnconfiguredClustersNotSuppressed(t *testing.T) {
	r := newMissedRig(t)
	r.m.withClusterLabels([]string{"target_cluster", "cluster"})

	// Centrally evaluated alerts share the same TriggerKey (from cluster=central),
	// while targeting distinct unconfigured clusters via target_cluster.
	makeReq := func(target string) investigate.Request {
		req := alert("PodDown", "alertmanager|PodDown|cluster=central|apps/web")
		req.Labels = map[string]string{
			"cluster":        "central",
			"target_cluster": target,
		}
		return req
	}

	r.m.Add(makeReq("staging-b"), investigate.GaveUpClusterNotConfigured)
	r.m.Add(makeReq("staging-c"), investigate.GaveUpClusterNotConfigured)
	r.fire(t)
	got := r.sink.wait(t)
	if len(got.Alerts) != 2 {
		t.Fatalf("alerts = %+v, want 2 distinct unconfigured cluster reports", got.Alerts)
	}
	wantReasons := []string{
		`cluster "staging-b" is not configured`,
		`cluster "staging-c" is not configured`,
	}
	gotReasons := []string{got.Alerts[0].Reason, got.Alerts[1].Reason}
	if !slices.Equal(gotReasons, wantReasons) {
		t.Fatalf("reasons = %v, want %v", gotReasons, wantReasons)
	}

	// A repeat of staging-b within the hour is suppressed.
	r.advance(30 * time.Minute)
	r.m.Add(makeReq("staging-b"), investigate.GaveUpClusterNotConfigured)
	if r.waiting() != 0 {
		t.Fatal("repeat of staging-b within 1h was not suppressed")
	}

	// After the hour elapses, staging-b is reported again.
	r.advance(31 * time.Minute)
	r.m.Add(makeReq("staging-b"), investigate.GaveUpClusterNotConfigured)
	if r.waiting() != 1 {
		t.Fatal("staging-b after 1h was not reported")
	}
	r.fire(t)
	got = r.sink.wait(t)
	if len(got.Alerts) != 1 || got.Alerts[0].Reason != `cluster "staging-b" is not configured` {
		t.Fatalf("after 1h alerts = %+v", got.Alerts)
	}
}

func TestMissedReportKeyClusterPrefix(t *testing.T) {
	single := alert("PodDown", "")
	if got, want := reportKey(single), "alert|apps/web|PodDown"; got != want {
		t.Fatalf("single-cluster reportKey = %q, want %q", got, want)
	}

	multi := alert("PodDown", "")
	multi.Cluster = "prod-eu"
	if got, want := reportKey(multi), "prod-eu|alert|apps/web|PodDown"; got != want {
		t.Fatalf("multi-cluster reportKey = %q, want %q", got, want)
	}

	withTrigger := alert("PodDown", "trig-1")
	withTrigger.Cluster = "prod-eu"
	if got, want := reportKey(withTrigger), "trig-1"; got != want {
		t.Fatalf("triggerKey reportKey = %q, want %q", got, want)
	}
}
