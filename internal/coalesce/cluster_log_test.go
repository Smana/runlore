// SPDX-License-Identifier: Apache-2.0

package coalesce

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

func TestCoalescerClusterLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			now := time.Unix(1_800_000_000, 0)
			c := New(Config{Cooldown: time.Hour}, func([]investigate.Request) {})
			c.now = func() time.Time { return now }
			c.Log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			req := investigate.Request{
				Title:       "KubePodCrashLooping",
				Severity:    "critical",
				Cluster:     tc.cluster,
				TriggerKey:  "tk-1",
				Fingerprint: "fp-1",
				Workload:    providers.Workload{Namespace: "apps", Name: "web"},
			}
			// First critical flushes immediately and starts cooldown; second is suppressed.
			c.Add(req)
			req.Fingerprint = "fp-2"
			c.Add(req)

			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			found := false
			for _, line := range lines {
				if line == "" {
					continue
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("unmarshal %q: %v", line, err)
				}
				if rec["msg"] != "coalesce cooldown: suppressing alert" {
					continue
				}
				found = true
				count := strings.Count(line, `"cluster":`)
				if tc.cluster == "" {
					if count != 0 {
						t.Errorf("single-cluster emitted cluster key: %s", line)
					}
				} else {
					if count != 1 || rec["cluster"] != tc.cluster {
						t.Errorf("want 1 cluster=%q key, got count=%d line=%s", tc.cluster, count, line)
					}
				}
			}
			if !found {
				t.Fatalf("expected cooldown suppression log, got:\n%s", buf.String())
			}
		})
	}
}
