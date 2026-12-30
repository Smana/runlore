// SPDX-License-Identifier: Apache-2.0

package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

func newScopeTestServer(t *testing.T, onReq func(*http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onReq != nil {
			onReq(r)
		}
		switch {
		case r.URL.Path == "/api/v1/query":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		case r.URL.Path == "/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/label/") && strings.HasSuffix(r.URL.Path, "/values"):
			_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
		case r.URL.Path == "/api/v1/rules":
			_, _ = w.Write([]byte(`{"status":"success","data":{"groups":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestExtraLabelOnEveryRequest(t *testing.T) {
	type captured struct {
		path        string
		extraLabels []string
	}
	var (
		mu   sync.Mutex
		reqs []captured
	)
	srv := newScopeTestServer(t, func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, captured{
			path:        r.URL.Path,
			extraLabels: slices.Clone(r.URL.Query()["extra_label"]),
		})
	})

	c := New(srv.URL).WithScopeEnforcement(true)
	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Metrics: map[string]string{
			"env":     "prd",
			"cluster": "prod-a",
		},
	})
	win := providers.TimeWindow{
		Start: time.Unix(1700000000, 0),
		End:   time.Unix(1700000300, 0),
	}

	if _, err := c.Query(ctx, "up", time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("Query: %v", err)
	}
	if _, err := c.QueryRange(ctx, "rate(up[5m])", win, time.Minute); err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if _, err := c.LabelValues(ctx, "job", []string{"up"}, win); err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if _, err := c.AlertRules(ctx, "HighErrorRate"); err != nil {
		t.Fatalf("AlertRules: %v", err)
	}

	wantPaths := []string{
		"/api/v1/query",
		"/api/v1/query_range",
		"/api/v1/label/job/values",
		"/api/v1/rules",
	}
	wantLabels := []string{"cluster=prod-a", "env=prd"}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != len(wantPaths) {
		t.Fatalf("got %d requests, want %d", len(reqs), len(wantPaths))
	}
	for i, wantPath := range wantPaths {
		if reqs[i].path != wantPath {
			t.Errorf("req[%d] path = %q, want %q", i, reqs[i].path, wantPath)
		}
		if !slices.Equal(reqs[i].extraLabels, wantLabels) {
			t.Errorf("req[%d] (%s) extra_label = %v, want %v", i, reqs[i].path, reqs[i].extraLabels, wantLabels)
		}
	}
}

func TestNoExtraLabelWithoutScopeOrEnforcement(t *testing.T) {
	tests := []struct {
		name    string
		enforce bool
		ctx     context.Context
	}{
		{
			name:    "enforcement off with scope",
			enforce: false,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Metrics: map[string]string{"cluster": "prod-a"},
			}),
		},
		{
			name:    "enforcement on without scope",
			enforce: true,
			ctx:     context.Background(),
		},
		{
			name:    "enforcement on with empty metrics scope",
			enforce: true,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
			}),
		},
	}

	win := providers.TimeWindow{
		Start: time.Unix(1700000000, 0),
		End:   time.Unix(1700000300, 0),
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				found [][]string
			)
			srv := newScopeTestServer(t, func(r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if got := r.URL.Query()["extra_label"]; len(got) > 0 {
					found = append(found, slices.Clone(got))
				}
			})

			c := New(srv.URL).WithScopeEnforcement(tc.enforce)
			if _, err := c.Query(tc.ctx, "up", time.Unix(1700000000, 0)); err != nil {
				t.Fatalf("Query: %v", err)
			}
			if _, err := c.QueryRange(tc.ctx, "up", win, time.Minute); err != nil {
				t.Fatalf("QueryRange: %v", err)
			}
			if _, err := c.LabelValues(tc.ctx, "job", nil, win); err != nil {
				t.Fatalf("LabelValues: %v", err)
			}
			if _, err := c.AlertRules(tc.ctx); err != nil {
				t.Fatalf("AlertRules: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(found) > 0 {
				t.Fatalf("expected no extra_label params, got %v", found)
			}
		})
	}
}

func TestExtraLabelQuotesNothingButEncodes(t *testing.T) {
	var (
		gotRawQuery string
		gotLabels   []string
	)
	srv := newScopeTestServer(t, func(r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		gotLabels = slices.Clone(r.URL.Query()["extra_label"])
	})

	c := New(srv.URL).WithScopeEnforcement(true)
	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: `a"b`,
		Metrics: map[string]string{"cluster": `a"b`},
	})

	if _, err := c.Query(ctx, "up", time.Time{}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := []string{`cluster=a"b`}
	if !slices.Equal(gotLabels, want) {
		t.Fatalf("extra_label = %v, want %v", gotLabels, want)
	}
	if strings.Contains(gotRawQuery, `"`) {
		t.Fatalf("expected quote to be URL-encoded in raw query, got %q", gotRawQuery)
	}
}
