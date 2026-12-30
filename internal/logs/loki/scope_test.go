// SPDX-License-Identifier: Apache-2.0

package loki

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

func newCapturingServer(t *testing.T, gotQuery *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotQuery = r.URL.Query().Get("query")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"streams","result":[]}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLokiAddsScopeToEverySelector(t *testing.T) {
	var gotQuery string
	srv := newCapturingServer(t, &gotQuery)

	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Logs:    map[string]string{"cluster": "prod-a"},
	})
	c := New(srv.URL).WithScopeEnforcement(true)
	if _, err := c.Query(ctx, `{app="x"} or {app="y"}`, providers.TimeWindow{}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := `{app="x", cluster="prod-a"} or {app="y", cluster="prod-a"}`
	if gotQuery != want {
		t.Fatalf("query = %q, want %q", gotQuery, want)
	}
}

func TestLokiCombinesNamespaceAndScope(t *testing.T) {
	var gotQuery string
	srv := newCapturingServer(t, &gotQuery)

	ctx := logs.WithIncidentNamespace(context.Background(), "payments")
	ctx = signalscope.With(ctx, signalscope.Scope{
		Cluster: "prod-a",
		Logs: map[string]string{
			"cluster": "prod-a",
			"region":  "eu-west-1",
		},
	})
	c := New(srv.URL).
		WithNamespaceLimit("namespace", []string{}).
		WithScopeEnforcement(true)
	if _, err := c.Query(ctx, `{app="x"} or {app="y"}`, providers.TimeWindow{}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := `{app="x", namespace="payments", cluster="prod-a", region="eu-west-1"} or {app="y", namespace="payments", cluster="prod-a", region="eu-west-1"}`
	if gotQuery != want {
		t.Fatalf("query = %q, want %q", gotQuery, want)
	}
}

func TestLokiRejectsInvalidScopeLabelName(t *testing.T) {
	tests := []struct {
		name  string
		label string
	}{
		{name: "dotted", label: "kubernetes.cluster"},
		{name: "hyphenated", label: "cluster-name"},
		{name: "leading_digit", label: "1cluster"},
		{name: "empty", label: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"streams","result":[]}}`)
			}))
			defer srv.Close()

			ctx := signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Logs:    map[string]string{tc.label: "prod-a"},
			})
			c := New(srv.URL).WithScopeEnforcement(true)
			_, err := c.Query(ctx, `{app="x"}`, providers.TimeWindow{})
			if err == nil {
				t.Fatalf("expected error for invalid scope label %q", tc.label)
			}
			if !strings.Contains(err.Error(), "not a Loki label") || !strings.Contains(err.Error(), "cluster scope") {
				t.Fatalf("unexpected error: %v", err)
			}
			if called {
				t.Fatal("backend must not be called when scope label is invalid")
			}
		})
	}
}

func TestLokiScopeQuoting(t *testing.T) {
	var gotQuery string
	srv := newCapturingServer(t, &gotQuery)

	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: `a"b\c`,
		Logs:    map[string]string{"cluster": `a"b\c`},
	})
	c := New(srv.URL).WithScopeEnforcement(true)
	if _, err := c.Query(ctx, `{app="x"}`, providers.TimeWindow{}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	want := `{app="x", cluster="a\"b\\c"}`
	if gotQuery != want {
		t.Fatalf("query = %q, want %q", gotQuery, want)
	}
}

func TestLokiNoScopeOrEnforcementUnchanged(t *testing.T) {
	tests := []struct {
		name    string
		enforce bool
		ctx     context.Context
	}{
		{
			name:    "enforcement_off_with_scope",
			enforce: false,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Logs:    map[string]string{"cluster": "prod-a"},
			}),
		},
		{
			name:    "enforcement_on_without_scope",
			enforce: true,
			ctx:     context.Background(),
		},
		{
			name:    "enforcement_on_with_empty_logs_map",
			enforce: true,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Metrics: map[string]string{"cluster": "prod-a"},
			}),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotQuery string
			srv := newCapturingServer(t, &gotQuery)

			c := New(srv.URL).WithScopeEnforcement(tc.enforce)
			in := `{app="x"} or {app="y"}`
			if _, err := c.Query(tc.ctx, in, providers.TimeWindow{}); err != nil {
				t.Fatalf("Query: %v", err)
			}
			if gotQuery != in {
				t.Fatalf("query = %q, want unchanged %q", gotQuery, in)
			}
		})
	}
}
