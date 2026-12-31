// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func assertCuratorJSONLogCluster(t *testing.T, raw string, wantMsg, wantCluster string) {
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

func TestCuratorClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name+"/recalled", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			c := &Curator{Log: log}
			_, err := c.Curate(context.Background(), providers.Investigation{
				Title:    "OOMKilled",
				Cluster:  tc.cluster,
				Recalled: true,
			})
			if err != nil {
				t.Fatalf("Curate: %v", err)
			}
			assertCuratorJSONLogCluster(t, buf.String(), "skipping curation of a recalled finding (cache hit, not novel)", tc.cluster)
		})

		t.Run(tc.name+"/below_bar", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			c := &Curator{MinConfidence: 0.8, Log: log}
			_, err := c.Curate(context.Background(), providers.Investigation{
				Title:      "OOMKilled",
				Cluster:    tc.cluster,
				Confidence: 0.3,
			})
			if err != nil {
				t.Fatalf("Curate: %v", err)
			}
			assertCuratorJSONLogCluster(t, buf.String(), "finding below the quality bar; chat-only, no KB artifact", tc.cluster)
		})
	}
}
