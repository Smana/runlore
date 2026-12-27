// SPDX-License-Identifier: Apache-2.0

package investigate_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/metrics/prometheus"
	"github.com/Smana/runlore/internal/providers"
)

type turns []providers.ToolCall

func (m *turns) Complete(context.Context, providers.CompletionRequest) (providers.CompletionResponse, error) {
	tc := (*m)[0]
	*m = (*m)[1:]
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{tc}}, nil
}

// A query the backend refuses as invalid is the model's mistake, which it can correct in its
// next call. A backend that is down is a gap. The real client is used, so that a change in how
// it words an error is caught here.
func TestGapRefusedQueryVersusBackendDown(t *testing.T) {
	for _, tc := range []struct {
		status int
		gaps   int
	}{{http.StatusBadRequest, 0}, {http.StatusUnprocessableEntity, 0}, {http.StatusForbidden, 1}, {http.StatusBadGateway, 1}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"status":"error","error":"nope"}`)
			}))
			defer srv.Close()
			var got providers.Investigation
			li := &investigate.LoopInvestigator{
				Model: &turns{
					{ID: "1", Name: "query_metrics", Args: `{"query":"rate(x[5m]"}`},
					{ID: "2", Name: "submit_findings", Args: `{"confidence":0.7,"root_causes":[{"summary":"x","evidence":["y"]}]}`},
				},
				Tools:      []investigate.Tool{investigate.QueryMetricsTool{Metrics: prometheus.New(srv.URL)}},
				Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnComplete: func(inv providers.Investigation) { got = inv },
			}
			if err := li.Investigate(t.Context(), investigate.Request{Title: "t"}); err != nil {
				t.Fatal(err)
			}
			if len(got.Unchecked) != tc.gaps {
				t.Fatalf("Unchecked = %q, want %d", got.Unchecked, tc.gaps)
			}
			if tc.gaps == 1 && !strings.Contains(got.Unchecked[0], "query_metrics") {
				t.Fatalf("Unchecked = %q, want the tool named", got.Unchecked)
			}
		})
	}
}
