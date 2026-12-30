// SPDX-License-Identifier: Apache-2.0

package victorialogs

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

func TestVictoriaLogsSendsBothFilters(t *testing.T) {
	var gotFilters []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		vals, err := url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("parse form: %v", err)
			return
		}
		gotFilters = vals["extra_filters"]
		_, _ = io.WriteString(w, "")
	}))
	defer srv.Close()

	ctx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Logs:    map[string]string{"cluster": "prod-a"},
	})
	c := New(srv.URL).
		WithNamespaceLimit("namespace", []string{"apps"}).
		WithScopeEnforcement(true)
	if _, err := c.Query(ctx, "error", providers.TimeWindow{}); err != nil {
		t.Fatalf("Query: %v", err)
	}

	want := []string{`"namespace":in("apps")`, `{"cluster":"prod-a"}`}
	if !slices.Equal(gotFilters, want) {
		t.Fatalf("extra_filters = %q, want %q", gotFilters, want)
	}
}

func TestVictoriaLogsNamespaceOnlyUnchanged(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_, _ = io.WriteString(w, "")
	}))
	defer srv.Close()

	c := New(srv.URL).
		WithNamespaceLimit("namespace", []string{"apps"}).
		WithScopeEnforcement(true)
	if _, err := c.Query(context.Background(), "error", providers.TimeWindow{}); err != nil {
		t.Fatalf("Query: %v", err)
	}

	wantForm := url.Values{
		"query":  {"error"},
		"limit":  {"100"},
		"offset": {"0"},
	}
	wantForm.Set("extra_filters", `"namespace":in("apps")`)
	wantBody := wantForm.Encode()
	if gotBody != wantBody {
		t.Fatalf("form body = %q, want byte-identical %q", gotBody, wantBody)
	}
}

func TestVictoriaLogsStreamContextRefusedUnderScopeOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Errorf("request must not be sent when stream_context is refused")
	}))
	defer srv.Close()

	scopeCtx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Logs:    map[string]string{"cluster": "prod-a"},
	})

	tests := []struct {
		name       string
		namespaces []string
		query      string
		wantErr    string
	}{
		{
			name:    "scope only refuses stream_context",
			query:   `error | stream_context before 5`,
			wantErr: "log search refused: the stream_context pipe cannot be used under a cluster scope",
		},
		{
			name:    "scope only refuses uppercase STREAM_CONTEXT",
			query:   `error | STREAM_CONTEXT before 5`,
			wantErr: "log search refused: the stream_context pipe cannot be used under a cluster scope",
		},
		{
			name:       "namespace limit takes precedence when both are active",
			namespaces: []string{"apps"},
			query:      `error | stream_context before 5`,
			wantErr:    "log search refused: the stream_context pipe cannot be used under a namespace limit",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(srv.URL).WithScopeEnforcement(true)
			if tc.namespaces != nil {
				c.WithNamespaceLimit("namespace", tc.namespaces)
			}
			_, err := c.Query(scopeCtx, tc.query, providers.TimeWindow{})
			if err == nil {
				t.Fatalf("expected error %q, got nil", tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Fatalf("error = %q, want %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestVictoriaLogsScopeQuoting(t *testing.T) {
	tests := []struct {
		name        string
		enforce     bool
		ctx         context.Context
		wantFilters []string
	}{
		{
			name:    "escapes quotes and backslashes with deterministic key order",
			enforce: true,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Logs: map[string]string{
					"env":     "prod",
					"cluster": `a"b\c`,
				},
			}),
			wantFilters: []string{`{"cluster":"a\"b\\c","env":"prod"}`},
		},
		{
			name:    "enforcement off sends no scope filter",
			enforce: false,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
				Logs:    map[string]string{"cluster": "prod-a"},
			}),
			wantFilters: nil,
		},
		{
			name:        "no ctx scope sends no scope filter",
			enforce:     true,
			ctx:         context.Background(),
			wantFilters: nil,
		},
		{
			name:    "empty scope logs map sends no scope filter",
			enforce: true,
			ctx: signalscope.With(context.Background(), signalscope.Scope{
				Cluster: "prod-a",
			}),
			wantFilters: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotFilters []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				vals, err := url.ParseQuery(string(body))
				if err != nil {
					t.Errorf("parse form: %v", err)
					return
				}
				gotFilters = vals["extra_filters"]
				_, _ = io.WriteString(w, "")
			}))
			defer srv.Close()

			c := New(srv.URL).WithScopeEnforcement(tc.enforce)
			if _, err := c.Query(tc.ctx, "error", providers.TimeWindow{}); err != nil {
				t.Fatalf("Query: %v", err)
			}
			if !slices.Equal(gotFilters, tc.wantFilters) {
				t.Fatalf("extra_filters = %q, want %q", gotFilters, tc.wantFilters)
			}
		})
	}
}
