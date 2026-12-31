// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/trigger"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func assertAppJSONLogCluster(t *testing.T, raw string, wantMsg, wantCluster string, minMatches int) {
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
				t.Errorf("msg=%q: expected no cluster key in single-cluster mode, got count=%d line=%s", wantMsg, count, line)
			}
			continue
		}
		if count != 1 || rec["cluster"] != wantCluster {
			t.Errorf("msg=%q: want exactly 1 cluster=%q key (no duplicates), got count=%d cluster=%v line=%s",
				wantMsg, wantCluster, count, rec["cluster"], line)
		}
	}
	if matched < minMatches {
		t.Fatalf("found %d log line(s) with msg=%q, want at least %d in:\n%s", matched, wantMsg, minMatches, raw)
	}
}

type failingWatchGitOps struct {
	watchErr error
	events   []providers.FailureEvent
}

func (f failingWatchGitOps) Changes(context.Context, providers.TimeWindow, providers.Selector) ([]providers.Change, error) {
	return nil, nil
}

func (f failingWatchGitOps) Diff(context.Context, providers.Change) (providers.Diff, error) {
	return providers.Diff{}, nil
}

func (f failingWatchGitOps) WatchFailures(ctx context.Context) (<-chan providers.FailureEvent, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	ch := make(chan providers.FailureEvent, len(f.events))
	for _, ev := range f.events {
		ch <- ev
	}
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (f failingWatchGitOps) ResourceStatus(context.Context, providers.Workload) (providers.ResourceStatus, error) {
	return providers.ResourceStatus{Ready: "True"}, nil
}

func (f failingWatchGitOps) DependencyTree(context.Context, providers.Workload) (providers.DepNode, error) {
	return providers.DepNode{}, nil
}

type noopEnqueuer struct{}

func (noopEnqueuer) Enqueue(investigate.Request) {}

func TestServeClusterLogging(t *testing.T) {
	t.Run("buildServedClusters_watch_gitops_engine_emits_cluster_once", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		defer srv.Close()

		var gitopsNode yaml.Node
		if err := yaml.Unmarshal([]byte("enabled: true\n"), &gitopsNode); err != nil {
			t.Fatalf("unmarshal gitops source node: %v", err)
		}

		cfg := &config.Config{
			GitOps:  config.GitOps{Engine: "flux"},
			Sources: map[string]yaml.Node{"gitops": gitopsNode},
			Clusters: config.Clusters{
				Registry: []config.ClusterEntry{{
					Name:        "prod-eu",
					Environment: "production",
					Server:      srv.URL,
					CAData:      tlsServerCertPEM(srv),
					Auth:        config.ClusterAuth{Type: config.ClusterAuthBearerTokenFile, TokenFile: writeTokenFile(t, "tok-prod")},
					GitOps:      config.ClusterGitOps{Engine: "flux"},
				}},
			},
		}

		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		if _, err := buildServedClustersWith(context.Background(), cfg, clusters.Sources{}, nil, log); err != nil {
			t.Fatalf("buildServedClustersWith: %v", err)
		}

		// Both BuildClusterScope and the watch provider setup in buildServedClustersWith
		// log "gitops engine"; every occurrence must carry exactly one cluster="prod-eu" key.
		assertAppJSONLogCluster(t, buf.String(), "gitops engine", "prod-eu", 2)

		// buildGitOpsDiffer also logs via the cluster-scoped logger (no forge credential warning).
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("unmarshal %q: %v", line, err)
			}
			msg, _ := rec["msg"].(string)
			if strings.HasPrefix(msg, "what_changed:") {
				if count := strings.Count(line, `"cluster":`); count != 1 || rec["cluster"] != "prod-eu" {
					t.Errorf("msg=%q: want 1 cluster=\"prod-eu\" key, got count=%d line=%s", msg, count, line)
				}
			}
		}
	})

	t.Run("startClusterWatchers_logs_cluster_once_without_duplicates", func(t *testing.T) {
		var buf syncBuffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		debounce := config.Duration(time.Millisecond)
		cfg := &config.Config{
			GitOps: config.GitOps{Engine: "flux"},
		}
		cfg.Triggers.GitOpsFailures.Debounce = &debounce

		failEntry := config.ClusterEntry{Name: "prod-fail", Environment: "production"}
		clearEntry := config.ClusterEntry{Name: "prod-clear", Environment: "production"}
		sc := &servedClusters{
			WatchEntries: []config.ClusterEntry{failEntry, clearEntry},
			WatchGitOps: map[string]providers.GitOpsProvider{
				failEntry.Name: failingWatchGitOps{watchErr: errors.New("watch denied")},
				clearEntry.Name: failingWatchGitOps{events: []providers.FailureEvent{{
					Workload: providers.Workload{Kind: "Kustomization", Namespace: "flux-system", Name: "apps"},
					Engine:   providers.EngineFlux,
					Reason:   "ReconciliationFailed",
					Message:  "transient error",
				}}},
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		startClusterWatchers(ctx, cfg, sc, 0, noopEnqueuer{}, trigger.NewDeduper(time.Minute), nil, log)

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			out := buf.String()
			if strings.Contains(out, "source watch failed") &&
				strings.Contains(out, "gitops-failure cleared within debounce window; dropping transient") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()

		raw := buf.String()
		assertAppJSONLogCluster(t, raw, "source watch failed", "prod-fail", 1)
		assertAppJSONLogCluster(t, raw, "gitops-failure cleared within debounce window; dropping transient", "prod-clear", 1)

		// Verify "watching gitops failures" emits exactly 1 "cluster" key per entry (no duplicates).
		watchedSeen := map[string]int{}
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("unmarshal %q: %v", line, err)
			}
			if rec["msg"] != "watching gitops failures" {
				continue
			}
			if count := strings.Count(line, `"cluster":`); count != 1 {
				t.Errorf("watching gitops failures: want 1 cluster key, got %d in line: %s", count, line)
			}
			if cl, ok := rec["cluster"].(string); ok {
				watchedSeen[cl]++
			}
		}
		if watchedSeen["prod-fail"] != 1 || watchedSeen["prod-clear"] != 1 {
			t.Errorf("unexpected watching gitops failures cluster counts: %v\nraw:\n%s", watchedSeen, raw)
		}
	})
}
