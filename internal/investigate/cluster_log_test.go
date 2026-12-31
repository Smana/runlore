// SPDX-License-Identifier: Apache-2.0

package investigate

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

func assertInvJSONLogCluster(t *testing.T, raw string, wantMsg, wantCluster string) {
	t.Helper()
	matched := 0
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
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
		t.Fatalf("did not find log line with msg=%q in:\n%s", wantMsg, raw)
	}
}

func TestLogInvestigatorClusterLog(t *testing.T) {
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
			li := LogInvestigator{Log: log}
			_ = li.Investigate(context.Background(), Request{
				Source:   SourceAlert,
				Title:    "HighCPU",
				Cluster:  tc.cluster,
				Workload: providers.Workload{Namespace: "apps", Name: "web"},
			})
			assertInvJSONLogCluster(t, buf.String(), "investigate", tc.cluster)
		})
	}
}

func TestDebouncerClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name+"/cleared", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			d := NewDebouncer(time.Millisecond, func(context.Context, providers.Workload) (bool, error) {
				return false, nil
			}, log)
			d.Debounce(context.Background(), Request{
				Title:    "SyncFailed",
				Cluster:  tc.cluster,
				Workload: providers.Workload{Namespace: "flux-system", Name: "apps"},
				Reason:   "ReconciliationFailed",
			}, &capEnqueuer{})
			assertInvJSONLogCluster(t, buf.String(), "gitops-failure cleared within debounce window; dropping transient", tc.cluster)
		})

		t.Run(tc.name+"/recheck_err", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			d := NewDebouncer(time.Millisecond, func(context.Context, providers.Workload) (bool, error) {
				return false, errors.New("apiserver timeout")
			}, log)
			d.Debounce(context.Background(), Request{
				Title:    "SyncFailed",
				Cluster:  tc.cluster,
				Workload: providers.Workload{Namespace: "flux-system", Name: "apps"},
				Reason:   "ReconciliationFailed",
			}, &capEnqueuer{})
			assertInvJSONLogCluster(t, buf.String(), "gitops-failure debounce re-check errored; enqueuing anyway", tc.cluster)
		})
	}
}

type capEnqueuer struct{ reqs []Request }

func (c *capEnqueuer) Enqueue(r Request) { c.reqs = append(c.reqs, r) }

func TestQueueClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name+"/cancel_by_fp", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			q := NewQueue(LogInvestigator{Log: log}, log)
			q.Enqueue(Request{
				Title:       "PodCrash",
				Cluster:     tc.cluster,
				Fingerprint: "fp-cancel",
				Workload:    providers.Workload{Namespace: "apps", Name: "web"},
			})
			if !q.CancelByFingerprint("fp-cancel") {
				t.Fatalf("expected CancelByFingerprint to succeed")
			}
			assertInvJSONLogCluster(t, buf.String(), "incident resolved before investigation started; cancelling queued investigation", tc.cluster)
		})

		t.Run(tc.name+"/give_up", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			q := NewQueue(LogInvestigator{Log: log}, log)
			q.giveUp(context.Background(), Request{
				Title:   "PodCrash",
				Cluster: tc.cluster,
			}, GaveUpModelFailed, errors.New("boom"))
			assertInvJSONLogCluster(t, buf.String(), "alert will not be investigated", tc.cluster)
		})
	}
}

func TestLoopInvestigatorClusterLog(t *testing.T) {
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
			model := &scriptModel{responses: []providers.CompletionResponse{{
				ToolCalls: []providers.ToolCall{{
					ID:   "tc-1",
					Name: "submit_findings",
					Args: `{"root_causes":[{"summary":"OOM","evidence":["exit 137"],"confidence":0.9}],"confidence":0.9}`,
				}},
			}}}
			li := &LoopInvestigator{
				Model:    model,
				Log:      log,
				MaxSteps: 4,
			}
			if tc.cluster != "" {
				li.Scopes = ClusterScopes{
					tc.cluster: {Name: tc.cluster, Environment: "prod"},
				}
			}
			err := li.Investigate(context.Background(), Request{
				Source:   SourceAlert,
				Title:    "OOMKilled",
				Cluster:  tc.cluster,
				Workload: providers.Workload{Namespace: "apps", Name: "web"},
			})
			if err != nil {
				t.Fatalf("Investigate: %v", err)
			}
			assertInvJSONLogCluster(t, buf.String(), "investigation step", tc.cluster)
			assertInvJSONLogCluster(t, buf.String(), "confidence", tc.cluster)
			assertInvJSONLogCluster(t, buf.String(), "investigation complete", tc.cluster)
		})
	}
}

func TestEmitProgressCluster(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []providers.ProgressUpdate
			li := &LoopInvestigator{
				Model:              &scriptModel{responses: progressScript()},
				Log:                slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
				ProgressEverySteps: 2,
				OnProgress:         func(up providers.ProgressUpdate) { got = append(got, up) },
			}
			if tc.cluster != "" {
				li.Scopes = ClusterScopes{
					tc.cluster: {Name: tc.cluster, Environment: "prod"},
				}
			}
			if err := li.Investigate(context.Background(), Request{
				Source:   SourceAlert,
				Title:    "HarborDown",
				Cluster:  tc.cluster,
				Workload: providers.Workload{Namespace: "apps", Name: "web"},
			}); err != nil {
				t.Fatalf("Investigate: %v", err)
			}
			if len(got) == 0 {
				t.Fatalf("expected progress updates, got none")
			}
			for i, up := range got {
				if up.Cluster != tc.cluster {
					t.Errorf("progress[%d].Cluster = %q, want %q", i, up.Cluster, tc.cluster)
				}
			}
		})
	}
}
