// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

type scopeTestServer struct {
	mu             sync.Mutex
	capsResp       string
	fieldCapsCalls int
	lastCapsFields string
	searchCalls    int
	lastSearchBody map[string]any
}

func newScopeTestServer(t *testing.T, capsResp string) (*scopeTestServer, *httptest.Server) {
	t.Helper()
	st := &scopeTestServer{capsResp: capsResp}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/_field_caps"):
			st.fieldCapsCalls++
			st.lastCapsFields = r.URL.Query().Get("fields")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, st.capsResp)
		case strings.HasSuffix(r.URL.Path, "/_search"):
			st.searchCalls++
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
			st.lastSearchBody = decoded
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"hits":{"hits":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return st, srv
}

func extractBoolFilters(t *testing.T, body map[string]any) []any {
	t.Helper()
	q, ok := body["query"].(map[string]any)
	if !ok {
		t.Fatalf("missing query object: %#v", body)
	}
	b, ok := q["bool"].(map[string]any)
	if !ok {
		t.Fatalf("missing query.bool object: %#v", q)
	}
	filters, ok := b["filter"].([]any)
	if !ok {
		t.Fatalf("missing query.bool.filter slice: %#v", b)
	}
	return filters
}

func TestElasticsearchAddsScopeTerms(t *testing.T) {
	caps := `{"fields":{"cluster":{"keyword":{}},"kubernetes.namespace":{"keyword":{}}}}`
	st, srv := newScopeTestServer(t, caps)

	c := New(srv.URL, "logs-*").
		WithNamespaceLimit("kubernetes.namespace", []string{"apps"}).
		WithScopeEnforcement(true)

	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Logs:    map[string]string{"cluster": "prod-a"},
	})
	if _, err := c.Query(ctx, "error", providers.TimeWindow{}); err != nil {
		t.Fatalf("Query failed: %v", err)
	}

	if st.fieldCapsCalls != 1 {
		t.Fatalf("_field_caps calls = %d, want 1 (batched)", st.fieldCapsCalls)
	}
	wantCapsFields := "cluster,cluster.keyword,kubernetes.namespace,kubernetes.namespace.keyword"
	if st.lastCapsFields != wantCapsFields {
		t.Errorf("_field_caps fields = %q, want %q", st.lastCapsFields, wantCapsFields)
	}
	if st.searchCalls != 1 {
		t.Fatalf("_search calls = %d, want 1", st.searchCalls)
	}

	filters := extractBoolFilters(t, st.lastSearchBody)
	want := []any{
		map[string]any{"terms": map[string]any{"kubernetes.namespace": []any{"apps"}}},
		map[string]any{"term": map[string]any{"cluster": "prod-a"}},
	}
	if !reflect.DeepEqual(filters, want) {
		t.Errorf("bool.filter = %#v, want %#v", filters, want)
	}
}

func TestElasticsearchScopeKeywordSubfield(t *testing.T) {
	t.Run("text plus keyword resolves to .keyword", func(t *testing.T) {
		caps := `{"fields":{"cluster":{"text":{}},"cluster.keyword":{"keyword":{}}}}`
		st, srv := newScopeTestServer(t, caps)

		c := New(srv.URL, "logs-*").WithScopeEnforcement(true)
		ctx := signalscope.With(context.Background(), signalscope.Scope{
			Cluster: "prod-a",
			Logs:    map[string]string{"cluster": "prod-a"},
		})
		if _, err := c.Query(ctx, "error", providers.TimeWindow{}); err != nil {
			t.Fatalf("Query failed: %v", err)
		}
		if st.fieldCapsCalls != 1 {
			t.Fatalf("_field_caps calls = %d, want 1", st.fieldCapsCalls)
		}
		filters := extractBoolFilters(t, st.lastSearchBody)
		want := []any{
			map[string]any{"term": map[string]any{"cluster.keyword": "prod-a"}},
		}
		if !reflect.DeepEqual(filters, want) {
			t.Errorf("bool.filter = %#v, want %#v", filters, want)
		}
	})

	t.Run("text only refuses search", func(t *testing.T) {
		caps := `{"fields":{"cluster":{"text":{}}}}`
		st, srv := newScopeTestServer(t, caps)

		c := New(srv.URL, "logs-*").WithScopeEnforcement(true)
		ctx := signalscope.With(context.Background(), signalscope.Scope{
			Cluster: "prod-a",
			Logs:    map[string]string{"cluster": "prod-a"},
		})
		_, err := c.Query(ctx, "error", providers.TimeWindow{})
		if err == nil {
			t.Fatal("expected refusal error for text-only scope field, got nil")
		}
		if !strings.Contains(err.Error(), `field "cluster" is not a keyword field`) {
			t.Errorf("unexpected error: %v", err)
		}
		if st.searchCalls != 0 {
			t.Errorf("_search calls = %d, want 0", st.searchCalls)
		}
	})

	t.Run("cluster-scope-only refusal does not mention namespace limit when nsField matches", func(t *testing.T) {
		caps := `{"fields":{"cluster":{"text":{}}}}`
		st, srv := newScopeTestServer(t, caps)

		c := New(srv.URL, "logs-*").
			WithNamespaceLimit("cluster", nil).
			WithScopeEnforcement(true)
		ctx := signalscope.With(context.Background(), signalscope.Scope{
			Cluster: "prod-a",
			Logs:    map[string]string{"cluster": "prod-a"},
		})
		_, err := c.Query(ctx, "error", providers.TimeWindow{})
		if err == nil {
			t.Fatal("expected refusal error for text-only scope field, got nil")
		}
		if strings.Contains(err.Error(), "namespace limit") {
			t.Errorf("cluster-scope-only refusal unexpectedly mentioned namespace limit: %v", err)
		}
		if !strings.Contains(err.Error(), "exact filtering cannot be enforced") {
			t.Errorf("unexpected error: %v", err)
		}
		if st.searchCalls != 0 {
			t.Errorf("_search calls = %d, want 0", st.searchCalls)
		}
	})
}

func TestElasticsearchScopeQuoting(t *testing.T) {
	caps := `{"fields":{"cluster":{"keyword":{}}}}`
	st, srv := newScopeTestServer(t, caps)

	c := New(srv.URL, "logs-*").WithScopeEnforcement(true)
	rawVal := `a"b\c`
	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: rawVal,
		Logs:    map[string]string{"cluster": rawVal},
	})
	if _, err := c.Query(ctx, "error", providers.TimeWindow{}); err != nil {
		t.Fatalf("Query failed: %v", err)
	}

	filters := extractBoolFilters(t, st.lastSearchBody)
	want := []any{
		map[string]any{"term": map[string]any{"cluster": rawVal}},
	}
	if !reflect.DeepEqual(filters, want) {
		t.Errorf("bool.filter = %#v, want %#v", filters, want)
	}
}

func TestElasticsearchNoScopeOrEnforcementUnchanged(t *testing.T) {
	cases := []struct {
		name    string
		enforce bool
		ctx     context.Context
	}{
		{
			name:    "enforcement off with scope",
			enforce: false,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Logs:    map[string]string{"cluster": "prod-a"},
			}),
		},
		{
			name:    "enforcement on without scope",
			enforce: true,
			ctx:     context.Background(),
		},
		{
			name:    "enforcement on with empty logs scope",
			enforce: true,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, srv := newScopeTestServer(t, `{}`)
			c := New(srv.URL, "logs-*").WithScopeEnforcement(tc.enforce)

			if _, err := c.Query(tc.ctx, "error", providers.TimeWindow{}); err != nil {
				t.Fatalf("Query failed: %v", err)
			}
			if st.fieldCapsCalls != 0 {
				t.Errorf("_field_caps calls = %d, want 0", st.fieldCapsCalls)
			}
			if st.searchCalls != 1 {
				t.Fatalf("_search calls = %d, want 1", st.searchCalls)
			}
			q, ok := st.lastSearchBody["query"].(map[string]any)
			if !ok {
				t.Fatalf("missing query: %#v", st.lastSearchBody)
			}
			b, ok := q["bool"].(map[string]any)
			if !ok {
				t.Fatalf("missing query.bool: %#v", q)
			}
			if _, hasFilter := b["filter"]; hasFilter {
				t.Errorf("unexpected bool.filter when unenforced/unscoped: %#v", b["filter"])
			}
		})
	}
}

func TestElasticsearchFieldNamesRefusedUnderClusterScope(t *testing.T) {
	caps := `{"fields":{"cluster":{"keyword":{}},"message":{"text":{}}}}`

	t.Run("refused when enforceScope active with logs scope", func(t *testing.T) {
		st, srv := newScopeTestServer(t, caps)
		c := New(srv.URL, "logs-*").WithScopeEnforcement(true)
		ctx := signalscope.With(context.Background(), signalscope.Scope{
			Cluster: "prod-a",
			Logs:    map[string]string{"cluster": "prod-a"},
		})

		_, err := c.FieldNames(ctx, "", providers.TimeWindow{})
		if err == nil {
			t.Fatal("FieldNames() = nil, want refusal error")
		}
		if !strings.Contains(err.Error(), "field discovery is disabled under a cluster scope (use query_logs directly)") {
			t.Errorf("unexpected error: %v", err)
		}
		if st.fieldCapsCalls != 0 {
			t.Errorf("_field_caps calls = %d, want 0", st.fieldCapsCalls)
		}
	})

	t.Run("allowed when enforceScope is false", func(t *testing.T) {
		st, srv := newScopeTestServer(t, caps)
		c := New(srv.URL, "logs-*").WithScopeEnforcement(false)
		ctx := signalscope.With(context.Background(), signalscope.Scope{
			Cluster: "prod-a",
			Logs:    map[string]string{"cluster": "prod-a"},
		})

		fields, err := c.FieldNames(ctx, "", providers.TimeWindow{})
		if err != nil {
			t.Fatalf("FieldNames() unexpected error: %v", err)
		}
		if len(fields) == 0 {
			t.Fatal("FieldNames() returned no fields")
		}
		if st.fieldCapsCalls != 1 {
			t.Errorf("_field_caps calls = %d, want 1", st.fieldCapsCalls)
		}
	})

	t.Run("allowed when enforceScope active without logs scope", func(t *testing.T) {
		st, srv := newScopeTestServer(t, caps)
		c := New(srv.URL, "logs-*").WithScopeEnforcement(true)
		ctx := signalscope.With(context.Background(), signalscope.Scope{
			Cluster: "prod-a",
		})

		fields, err := c.FieldNames(ctx, "", providers.TimeWindow{})
		if err != nil {
			t.Fatalf("FieldNames() unexpected error: %v", err)
		}
		if len(fields) == 0 {
			t.Fatal("FieldNames() returned no fields")
		}
		if st.fieldCapsCalls != 1 {
			t.Errorf("_field_caps calls = %d, want 1", st.fieldCapsCalls)
		}
	})
}
