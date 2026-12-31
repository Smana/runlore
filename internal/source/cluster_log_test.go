// SPDX-License-Identifier: Apache-2.0

package source

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

func assertJSONLogCluster(t *testing.T, raw string, wantMsg, wantCluster string) {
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
				t.Errorf("msg=%q: expected no cluster field in single-cluster mode, got line: %s", wantMsg, line)
			}
			continue
		}
		if count != 1 {
			t.Errorf("msg=%q: expected exactly 1 cluster key (no duplicates), got %d in line: %s", wantMsg, count, line)
		}
		if rec["cluster"] != wantCluster {
			t.Errorf("msg=%q: cluster = %v, want %q", wantMsg, rec["cluster"], wantCluster)
		}
	}
	if matched == 0 {
		t.Fatalf("did not find log line with msg=%q in output:\n%s", wantMsg, raw)
	}
}

func TestPipelineClusterLog(t *testing.T) {
	t.Run("multi-cluster attaches cluster without duplicates", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		p := NewPipeline(matchAllCfg(), &capEnq{}, nil, log).WithClusters(testClusters())
		p.Ingest(context.Background(), MatchGated, DecodeResult{
			Requests: []investigate.Request{{
				Source:      investigate.SourceAlert,
				Title:       "HighMem",
				Severity:    "critical",
				Environment: "staging", // triggers env override debug log too
				Workload:    providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
				Labels:      map[string]string{"cluster": "prod-a"},
				Fingerprint: "fp-mc",
			}},
		})

		assertJSONLogCluster(t, buf.String(), "overriding alert environment with cluster registry environment", "prod-a")
		assertJSONLogCluster(t, buf.String(), "incident", "prod-a")
	})

	t.Run("single-cluster omits cluster field", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		p := NewPipeline(matchAllCfg(), &capEnq{}, nil, log)
		p.Ingest(context.Background(), MatchGated, DecodeResult{
			Requests: []investigate.Request{{
				Source:      investigate.SourceAlert,
				Title:       "HighMem",
				Severity:    "critical",
				Workload:    providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"},
				Fingerprint: "fp-sc",
			}},
		})

		assertJSONLogCluster(t, buf.String(), "incident", "")
	})
}

func TestIncidentDebouncerClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name+"/resolved", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			d := newIncidentDebouncer(time.Minute, log)
			d.Hold(context.Background(), investigate.Request{
				Title:       "PodFlap",
				Severity:    "warning",
				Cluster:     tc.cluster,
				Fingerprint: "fp-res",
			}, &capEnq{})
			d.Cancel("fp-res")
			d.waitIdle()

			assertJSONLogCluster(t, buf.String(), "alert resolved within debounce window; dropping self-resolving incident", tc.cluster)
		})

		t.Run(tc.name+"/shutdown_drop", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			d := newIncidentDebouncer(time.Minute, log)
			ctx, cancel := context.WithCancel(context.Background())
			d.Hold(ctx, investigate.Request{
				Title:       "PodFlap",
				Severity:    "warning",
				Cluster:     tc.cluster,
				Fingerprint: "fp-drop",
			}, &capEnq{})
			cancel()
			d.waitIdle()

			assertJSONLogCluster(t, buf.String(), "held incident DROPPED: shutting down before its debounce window elapsed", tc.cluster)
		})
	}
}
