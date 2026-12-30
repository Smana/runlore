// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/signalscope"
)

func findSignalTool(t *testing.T, tools []investigate.Tool, name string) investigate.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("tool %q not registered", name)
	return nil
}

func TestSignalScopeWiring(t *testing.T) {
	scopeModes := []struct {
		name        string
		scope       string
		wantEnforce bool
	}{
		{name: "default", scope: "", wantEnforce: false},
		{name: "hint", scope: config.ScopeHint, wantEnforce: false},
		{name: "enforce", scope: config.ScopeEnforce, wantEnforce: true},
	}

	t.Run("metrics", func(t *testing.T) {
		for _, tc := range scopeModes {
			t.Run(tc.name, func(t *testing.T) {
				var (
					mu          sync.Mutex
					extraLabels []string
					queryCalled bool
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/query" {
						mu.Lock()
						queryCalled = true
						extraLabels = slices.Clone(r.URL.Query()["extra_label"])
						mu.Unlock()
						_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
						return
					}
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()

				cfg := &config.Config{}
				cfg.Metrics.URL = srv.URL
				cfg.Metrics.Flavor = config.MetricsFlavorVictoriaMetric
				cfg.Metrics.Scope = tc.scope

				tools, _, _ := buildSharedTools(context.Background(), cfg, nil, nil, slog.New(slog.DiscardHandler))
				tool := findSignalTool(t, tools, "query_metrics")

				ctx := signalscope.With(context.Background(), signalscope.Scope{
					Cluster: "prod-a",
					Metrics: map[string]string{"cluster": "prod-a"},
				})
				if _, err := tool.Call(ctx, `{"query":"up"}`); err != nil {
					t.Fatalf("query_metrics: %v", err)
				}

				mu.Lock()
				called := queryCalled
				got := slices.Clone(extraLabels)
				mu.Unlock()

				if !called {
					t.Fatalf("/api/v1/query was not called")
				}
				if tc.wantEnforce {
					want := []string{"cluster=prod-a"}
					if !slices.Equal(got, want) {
						t.Fatalf("extra_label = %q, want %q", got, want)
					}
				} else if len(got) != 0 {
					t.Fatalf("extra_label = %q, want empty when scope=%q", got, tc.scope)
				}
			})
		}
	})

	t.Run("logs_victorialogs", func(t *testing.T) {
		for _, tc := range scopeModes {
			t.Run(tc.name, func(t *testing.T) {
				var (
					mu           sync.Mutex
					extraFilters []string
					queryCalled  bool
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/select/logsql/query" {
						body, _ := io.ReadAll(r.Body)
						vals, err := url.ParseQuery(string(body))
						if err != nil {
							t.Errorf("parse form: %v", err)
							return
						}
						mu.Lock()
						queryCalled = true
						extraFilters = slices.Clone(vals["extra_filters"])
						mu.Unlock()
						_, _ = io.WriteString(w, "")
						return
					}
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()

				cfg := &config.Config{}
				cfg.Logs.URL = srv.URL
				cfg.Logs.Provider = config.LogsProviderVictoriaLogs
				cfg.Logs.Scope = tc.scope

				tools, _, _ := buildSharedTools(context.Background(), cfg, nil, nil, slog.New(slog.DiscardHandler))
				tool := findSignalTool(t, tools, "query_logs")

				ctx := signalscope.With(context.Background(), signalscope.Scope{
					Cluster: "prod-a",
					Logs:    map[string]string{"cluster": "prod-a"},
				})
				if _, err := tool.Call(ctx, `{"container":"api"}`); err != nil {
					t.Fatalf("query_logs: %v", err)
				}

				mu.Lock()
				called := queryCalled
				got := slices.Clone(extraFilters)
				mu.Unlock()

				if !called {
					t.Fatalf("/select/logsql/query was not called")
				}
				if tc.wantEnforce {
					want := []string{`{"cluster":"prod-a"}`}
					if !slices.Equal(got, want) {
						t.Fatalf("extra_filters = %q, want %q", got, want)
					}
				} else if len(got) != 0 {
					t.Fatalf("extra_filters = %q, want empty when scope=%q", got, tc.scope)
				}
			})
		}
	})

	t.Run("logs_loki", func(t *testing.T) {
		for _, tc := range scopeModes {
			t.Run(tc.name, func(t *testing.T) {
				var (
					mu          sync.Mutex
					gotQuery    string
					queryCalled bool
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/loki/api/v1/query_range" {
						mu.Lock()
						queryCalled = true
						gotQuery = r.URL.Query().Get("query")
						mu.Unlock()
						_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"streams","result":[]}}`)
						return
					}
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()

				cfg := &config.Config{}
				cfg.Logs.URL = srv.URL
				cfg.Logs.Provider = config.LogsProviderLoki
				cfg.Logs.Scope = tc.scope

				tools, _, _ := buildSharedTools(context.Background(), cfg, nil, nil, slog.New(slog.DiscardHandler))
				tool := findSignalTool(t, tools, "query_logs")

				ctx := signalscope.With(context.Background(), signalscope.Scope{
					Cluster: "prod-a",
					Logs:    map[string]string{"cluster": "prod-a"},
				})
				if _, err := tool.Call(ctx, `{"container":"api"}`); err != nil {
					t.Fatalf("query_logs: %v", err)
				}

				mu.Lock()
				called := queryCalled
				q := gotQuery
				mu.Unlock()

				if !called {
					t.Fatalf("/loki/api/v1/query_range was not called")
				}
				hasScope := strings.Contains(q, `cluster="prod-a"`)
				if tc.wantEnforce && !hasScope {
					t.Fatalf("loki query = %q, want selector matcher cluster=\"prod-a\"", q)
				}
				if !tc.wantEnforce && hasScope {
					t.Fatalf("loki query = %q, unexpected scope matcher when scope=%q", q, tc.scope)
				}
			})
		}
	})

	t.Run("logs_elasticsearch", func(t *testing.T) {
		for _, tc := range scopeModes {
			t.Run(tc.name, func(t *testing.T) {
				var (
					mu             sync.Mutex
					lastSearchBody map[string]any
					searchCalled   bool
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/_field_caps"):
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"fields":{"cluster":{"keyword":{}}}}`)
					case strings.HasSuffix(r.URL.Path, "/_search"):
						raw, err := io.ReadAll(r.Body)
						if err != nil {
							t.Errorf("read search body: %v", err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						var decoded map[string]any
						if err := json.Unmarshal(raw, &decoded); err != nil {
							t.Errorf("unmarshal search body: %v", err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						mu.Lock()
						searchCalled = true
						lastSearchBody = decoded
						mu.Unlock()
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"hits":{"hits":[]}}`)
					default:
						w.WriteHeader(http.StatusOK)
					}
				}))
				defer srv.Close()

				cfg := &config.Config{}
				cfg.Logs.URL = srv.URL
				cfg.Logs.Provider = config.LogsProviderElasticsearch
				cfg.Logs.Index = "logs-*"
				cfg.Logs.Scope = tc.scope

				tools, _, _ := buildSharedTools(context.Background(), cfg, nil, nil, slog.New(slog.DiscardHandler))
				tool := findSignalTool(t, tools, "query_logs")

				ctx := signalscope.With(context.Background(), signalscope.Scope{
					Cluster: "prod-a",
					Logs:    map[string]string{"cluster": "prod-a"},
				})
				if _, err := tool.Call(ctx, `{"container":"api"}`); err != nil {
					t.Fatalf("query_logs: %v", err)
				}

				mu.Lock()
				called := searchCalled
				body := lastSearchBody
				mu.Unlock()

				if !called {
					t.Fatalf("/_search was not called")
				}
				hasScopeTerm := hasElasticsearchTermFilter(body, "cluster", "prod-a")
				if tc.wantEnforce && !hasScopeTerm {
					t.Fatalf("elasticsearch search body = %#v, want bool.filter term cluster=prod-a", body)
				}
				if !tc.wantEnforce && hasScopeTerm {
					t.Fatalf("elasticsearch search body = %#v, unexpected bool.filter term cluster=prod-a when scope=%q", body, tc.scope)
				}
			})
		}
	})
}

func hasElasticsearchTermFilter(body map[string]any, field, value string) bool {
	q, ok := body["query"].(map[string]any)
	if !ok {
		return false
	}
	b, ok := q["bool"].(map[string]any)
	if !ok {
		return false
	}
	filters, ok := b["filter"].([]any)
	if !ok {
		return false
	}
	for _, f := range filters {
		fm, ok := f.(map[string]any)
		if !ok {
			continue
		}
		term, ok := fm["term"].(map[string]any)
		if !ok {
			continue
		}
		if v, ok := term[field].(string); ok && v == value {
			return true
		}
	}
	return false
}
