// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

func TestServerApproveClusterLog(t *testing.T) {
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
			pol := action.New(config.ActionPolicy{
				Mode:  config.ActionApprove,
				Allow: config.ActionAllow{ReversibleOnly: true, Namespaces: []string{"apps"}},
			})
			ap := action.NewApprovals(&slowExec{}, pol, audit.Nop{}, log)
			id := ap.Register(providers.Action{
				Op:      "suspend",
				Cluster: tc.cluster,
				Target:  providers.Workload{Namespace: "apps", Kind: "Kustomization", Name: "web"},
			})

			srv := New(nil, Actions{Approvals: ap, Token: "secret-token"}, nil, nil, nil, nil, log)
			req := httptest.NewRequest(http.MethodPost, "/actions/"+id+"/approve", nil)
			req.Header.Set("X-Approval-Token", "secret-token")
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
			}

			found := false
			for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
				if line == "" {
					continue
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("unmarshal %q: %v", line, err)
				}
				if rec["msg"] != "action approved and executed" {
					continue
				}
				found = true
				count := strings.Count(line, `"cluster":`)
				if tc.cluster == "" {
					if count != 0 {
						t.Errorf("single-cluster emitted cluster key: %s", line)
					}
				} else if count != 1 || rec["cluster"] != tc.cluster {
					t.Errorf("want 1 cluster=%q key, got count=%d line=%s", tc.cluster, count, line)
				}
			}
			if !found {
				t.Fatalf("expected 'action approved and executed' log line in:\n%s", buf.String())
			}
		})
	}
}
