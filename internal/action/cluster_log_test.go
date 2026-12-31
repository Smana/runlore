// SPDX-License-Identifier: Apache-2.0

package action

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

func assertActionJSONLogCluster(t *testing.T, raw string, wantMsg, wantCluster string) {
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

type failAudit struct{}

func (failAudit) Log(audit.Record) error { return errors.New("disk full") }

func TestApprovalsClusterLog(t *testing.T) {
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
			pol := New(config.ActionPolicy{
				Mode:  config.ActionApprove,
				Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}},
			})
			ap := NewApprovals(&fakeExec{}, pol, audit.Nop{}, log)
			id := ap.Register(providers.Action{
				Op:      "suspend",
				Cluster: tc.cluster,
				Target:  providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
			})
			if _, err := ap.Approve(context.Background(), id, "tester"); err != nil {
				t.Fatalf("Approve: %v", err)
			}
			assertActionJSONLogCluster(t, buf.String(), "executing approved action", tc.cluster)
			assertActionJSONLogCluster(t, buf.String(), "approved action executed", tc.cluster)
		})
	}
}

func TestAutoClusterLog(t *testing.T) {
	t.Run("cluster_not_allowed_no_duplicate_cluster_key", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		au := NewAuto(&fakeExec{}, config.AutoPolicy{MinConfidence: 0.8}, autoPolicy(), nil, log)
		au.Resume()
		au.SetClusterAllowed(func(string) bool { return false })
		au.Run(context.Background(), providers.Investigation{
			Confidence:       0.95,
			ActionConfidence: 0.95,
			Cluster:          "prod-eu",
			Actions: []providers.Action{{
				Op:         "suspend",
				Cluster:    "prod-eu",
				Reversible: true,
				Target:     providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
			}},
		})
		assertActionJSONLogCluster(t, buf.String(), "auto skipped: actions not enabled for cluster", "prod-eu")
	})

	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{name: "multi-cluster", cluster: "prod-eu"},
		{name: "single-cluster", cluster: ""},
	} {
		t.Run(tc.name+"/executed", func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			au := NewAuto(&fakeExec{}, config.AutoPolicy{MinConfidence: 0.8}, autoPolicy(), nil, log)
			au.Resume()
			au.Run(context.Background(), providers.Investigation{
				Confidence:       0.95,
				ActionConfidence: 0.95,
				Cluster:          tc.cluster,
				Actions: []providers.Action{{
					Op:         "suspend",
					Cluster:    tc.cluster,
					Reversible: true,
					Target:     providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
				}},
			})
			assertActionJSONLogCluster(t, buf.String(), "auto-executed", tc.cluster)
		})
	}
}

func TestAuditedExecutorClusterLog(t *testing.T) {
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
			ex := NewAuditedExecutor(&fakeExec{}, failAudit{}, WithExecutorLogger(log))
			_ = ex.Execute(ContextWithActor(context.Background(), "tester"), providers.Action{
				Op:      "suspend",
				Cluster: tc.cluster,
				Target:  providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
			})
			assertActionJSONLogCluster(t, buf.String(), "action refused: it cannot be recorded", tc.cluster)
		})
	}
}
