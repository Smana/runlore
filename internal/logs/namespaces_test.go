// SPDX-License-Identifier: Apache-2.0

package logs_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/logs/elasticsearch"
	"github.com/Smana/runlore/internal/logs/loki"
	"github.com/Smana/runlore/internal/logs/victorialogs"
	"github.com/Smana/runlore/internal/providers"
)

type request struct {
	path string
	form url.Values // query string and form body
	body string     // JSON body
}

type recorder struct {
	mu   sync.Mutex
	reqs []request
	// caps answers _field_caps; empty means the field is a plain keyword.
	caps string
}

func (r *recorder) all() []request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

func (r *recorder) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body string
		if strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
			b, _ := io.ReadAll(req.Body)
			body = string(b)
		}
		_ = req.ParseForm()
		r.mu.Lock()
		r.reqs = append(r.reqs, request{path: req.URL.Path, form: req.Form, body: body})
		caps := r.caps
		r.mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/_field_caps"):
			if caps == "" {
				caps = `{"fields":{"kubernetes.namespace":{"keyword":{}}}}`
			}
			_, _ = io.WriteString(w, caps)
		case strings.HasSuffix(req.URL.Path, "/_search"):
			_, _ = io.WriteString(w, `{"hits":{"hits":[]}}`)
		case req.URL.Path == "/loki/api/v1/query_range" && strings.HasPrefix(req.Form.Get("query"), "sum by"):
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
		case req.URL.Path == "/loki/api/v1/query_range":
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"streams","result":[]}}`)
		case req.URL.Path == "/loki/api/v1/labels":
			_, _ = io.WriteString(w, `{"status":"success","data":["pod"]}`)
		case req.URL.Path == "/loki/api/v1/detected_fields":
			_, _ = io.WriteString(w, `{"fields":[]}`)
		case req.URL.Path == "/select/logsql/hits":
			_, _ = io.WriteString(w, `{"hits":[]}`)
		case req.URL.Path == "/select/logsql/field_names":
			_, _ = io.WriteString(w, `{"values":[]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type backend struct {
	name    string
	fields  investigate.LogFields
	client  func(url string, limit []string) providers.LogsProvider
	rawArgs string // a raw query for another namespace
	// check fails unless the request can only read apps and flux-system.
	check func(t *testing.T, r request)
}

func backends() []backend {
	return []backend{
		{
			name: "victorialogs",
			client: func(u string, limit []string) providers.LogsProvider {
				return victorialogs.New(u).WithNamespaceLimit("kubernetes.pod_namespace", limit)
			},
			rawArgs: `{"query":"{kubernetes.pod_namespace=\"payments\"}"}`,
			check: func(t *testing.T, r request) {
				t.Helper()
				want := []string{`"kubernetes.pod_namespace":in("apps","flux-system")`}
				if got := r.form["extra_filters"]; !slices.Equal(got, want) {
					t.Errorf("%s: extra_filters=%q, want %q", r.path, got, want)
				}
			},
		},
		{
			name:   "loki",
			fields: investigate.LogFields{Dialect: investigate.DialectLogQL, ContainerField: "container", NamespaceField: "namespace"},
			client: func(u string, limit []string) providers.LogsProvider {
				return loki.New(u).WithNamespaceLimit("namespace", limit)
			},
			rawArgs: `{"query":"{namespace=\"payments\"}"}`,
			check: func(t *testing.T, r request) {
				t.Helper()
				q := r.form.Get("query")
				if n := strings.Count(q, `namespace=~"apps|flux-system"}`); n == 0 || n != strings.Count(q, "{") {
					t.Errorf("%s: query not limited: %q", r.path, q)
				}
			},
		},
		{
			name:   "elasticsearch",
			fields: investigate.LogFields{Dialect: investigate.DialectElastic, ContainerField: "kubernetes.container.name", NamespaceField: "kubernetes.namespace"},
			client: func(u string, limit []string) providers.LogsProvider {
				return elasticsearch.New(u, "logs-*").WithNamespaceLimit("kubernetes.namespace", limit)
			},
			rawArgs: `{"query":"kubernetes.namespace:\"payments\""}`,
			check: func(t *testing.T, r request) {
				t.Helper()
				if strings.HasSuffix(r.path, "/_field_caps") {
					if f := r.form.Get("fields"); f != "kubernetes.namespace,kubernetes.namespace.keyword" {
						t.Errorf("field_caps reads more than the namespace field: %q", f)
					}
					return
				}
				var body struct {
					Query struct {
						Bool struct {
							Filter []struct {
								Terms map[string][]string `json:"terms"`
							} `json:"filter"`
						} `json:"bool"`
					} `json:"query"`
				}
				if err := json.Unmarshal([]byte(r.body), &body); err != nil {
					t.Fatalf("%s: %v", r.path, err)
				}
				f := body.Query.Bool.Filter
				if len(f) != 1 || !slices.Equal(f[0].Terms["kubernetes.namespace"], []string{"apps", "flux-system"}) {
					t.Errorf("%s: no namespace filter around the query: %s", r.path, r.body)
				}
			},
		},
	}
}

func logTools(l providers.LogsProvider, f investigate.LogFields, limit []string) []investigate.Tool {
	return []investigate.Tool{
		investigate.QueryLogsTool{Logs: l, Fields: f, Namespaces: limit},
		investigate.LogsErrorSummaryTool{Logs: l, Fields: f, Namespaces: limit},
		investigate.DiscoverLogFieldsTool{Logs: l, Fields: f, Namespaces: limit},
	}
}

func TestLimitCannotBeBypassed(t *testing.T) {
	limit := []string{"flux-system"}
	for _, b := range backends() {
		calls := map[string]string{
			"raw query":    b.rawArgs,
			"no namespace": `{"container":"api"}`,
			"namespace":    `{"namespace":"payments"}`,
		}
		for i := range 3 {
			name := logTools(nil, b.fields, limit)[i].Name()
			for call, args := range calls {
				t.Run(b.name+"/"+name+"/"+call, func(t *testing.T) {
					rec := &recorder{}
					tool := logTools(b.client(rec.server(t).URL, limit), b.fields, limit)[i]
					ctx := logs.WithIncidentNamespace(context.Background(), "apps")
					_, err := tool.Call(ctx, args)
					// Elasticsearch field discovery reads the mapping, which no filter limits.
					if b.name == "elasticsearch" && name == "discover_log_fields" {
						if err == nil || len(rec.all()) != 0 {
							t.Fatalf("must be refused without a request, err=%v requests=%d", err, len(rec.all()))
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if len(rec.all()) == 0 {
						t.Fatal("no request sent")
					}
					for _, r := range rec.all() {
						b.check(t, r)
					}
				})
			}
		}
	}
}

func TestLimitedEmptyAnswerSaysSo(t *testing.T) {
	rec := &recorder{}
	b := backends()[0]
	limit := []string{"flux-system"}
	tools := logTools(b.client(rec.server(t).URL, limit), b.fields, limit)
	ctx := logs.WithIncidentNamespace(context.Background(), "apps")
	for _, tool := range tools[:2] {
		out, err := tool.Call(ctx, `{"namespace":"payments"}`)
		if err != nil || !strings.Contains(out, "apps, flux-system") {
			t.Errorf("%s: an empty answer must name the limit, out=%q err=%v", tool.Name(), out, err)
		}
		if !strings.Contains(tool.Description(), "flux-system") {
			t.Errorf("%s: description does not name the limit", tool.Name())
		}
	}
	for _, tool := range logTools(nil, b.fields, nil) {
		if strings.Contains(tool.Description(), "limited to") {
			t.Errorf("%s: description announces a limit that is not set", tool.Name())
		}
	}
}

func TestLokiEverySelector(t *testing.T) {
	const m = `namespace=~"apps|flux-system"`
	for _, tc := range []struct{ in, want string }{
		{`{}`, `{` + m + `}`},
		{`{pod="a}{"} |= "{namespace=\"payments\"}"`, `{pod="a}{", ` + m + `} |= "{namespace=\"payments\"}"`},
		{"{app=`x}`} |~ `\\d{3}` or {app!~\"y\",namespace=\"payments\"}",
			"{app=`x}`, " + m + "} |~ `\\d{3}` or {app!~\"y\",namespace=\"payments\", " + m + "}"},
		{"{a=\"1\"} # \" } {\n| json", "{a=\"1\", " + m + "} # \" } {\n| json"},
		{"{a=\"1\" # }\n}", "{a=\"1\" # }\n, " + m + "}"},
		{`count_over_time({a="1"}[5m]) / count_over_time({b="2"}[5m])`, ""}, // division reads like a comment
		{`{a="1"} | line_format "{{.pod}}"`, `{a="1", ` + m + `} | line_format "{{.pod}}"`},
	} {
		rec := &recorder{}
		c := loki.New(rec.server(t).URL).WithNamespaceLimit("namespace", []string{"flux-system"})
		ctx := logs.WithIncidentNamespace(context.Background(), "apps")
		_, err := c.Query(ctx, tc.in, providers.TimeWindow{})
		if tc.want == "" {
			if err == nil || len(rec.all()) != 0 {
				t.Errorf("%q: want a refusal and no request, err=%v", tc.in, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if got := rec.all()[0].form.Get("query"); got != tc.want {
			t.Errorf("%q:\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

func TestLokiUnreadableRefused(t *testing.T) {
	rec := &recorder{}
	c := loki.New(rec.server(t).URL).WithNamespaceLimit("namespace", []string{"apps"})
	for _, q := range []string{
		``, `error`, `{a="1"`, `a="1"}`, `{a="1"} }`, `{a="1" {b="2"}}`, `{a="1}`, "{a=\"1\n\"}", "{a=`1}",
		`{a="1",}`, `{a="1" b="2"}`, `{a}`, `{a=1}`,
		// Loki reads these as comments, characters or raw text; a quote in them would hide a selector.
		`{a="1"} /* " */ or {b="2"}`, `{a="1"} // "`, `{a="1"} '"' {b="2"}`, `rate({a="1"}["{b="2"}])`,
		"{a=\"1\"} \x00", "{a=\"\xff\"}",
	} {
		ctx := context.Background()
		if _, err := c.Query(ctx, q, providers.TimeWindow{}); err == nil {
			t.Errorf("Query(%q) accepted", q)
		}
		if _, err := c.Hits(ctx, q, providers.TimeWindow{}, 0); err == nil {
			t.Errorf("Hits(%q) accepted", q)
		}
		if _, err := c.FieldNames(ctx, q, providers.TimeWindow{}); err == nil {
			t.Errorf("FieldNames(%q) accepted", q)
		}
	}
	if n := len(rec.all()); n != 0 {
		t.Fatalf("%d requests sent for unreadable queries", n)
	}
}

func TestVictoriaLogsSubquery(t *testing.T) {
	rec := &recorder{}
	c := victorialogs.New(rec.server(t).URL).WithNamespaceLimit("kubernetes.pod_namespace", []string{"apps"})
	q := `trace_id:in(kubernetes.pod_namespace:="payments" | fields trace_id)`
	if _, err := c.Query(context.Background(), q, providers.TimeWindow{}); err != nil {
		t.Fatal(err)
	}
	got := rec.all()[0].form
	if got.Get("query") != q || got.Get("extra_filters") != `"kubernetes.pod_namespace":in("apps")` {
		t.Fatalf("form=%v", got)
	}
	// stream_context re-reads whole streams without the extra filters.
	if _, err := c.Query(context.Background(), `error | Stream_Context before 100`, providers.TimeWindow{}); err == nil {
		t.Fatal("stream_context accepted under a limit")
	}
}

func TestElasticsearchTextNamespaceField(t *testing.T) {
	for name, tc := range map[string]struct{ caps, field string }{
		"keyword sub-field": {`{"fields":{"kubernetes.namespace":{"text":{}},"kubernetes.namespace.keyword":{"keyword":{}}}}`, "kubernetes.namespace.keyword"},
		"mixed mappings":    {`{"fields":{"kubernetes.namespace":{"text":{},"keyword":{}},"kubernetes.namespace.keyword":{"keyword":{}}}}`, "kubernetes.namespace.keyword"},
		"text only":         {`{"fields":{"kubernetes.namespace":{"text":{}}}}`, ""},
	} {
		rec := &recorder{caps: tc.caps}
		c := elasticsearch.New(rec.server(t).URL, "logs-*").WithNamespaceLimit("kubernetes.namespace", []string{"apps"})
		_, err := c.Query(context.Background(), "", providers.TimeWindow{})
		last := rec.all()[len(rec.all())-1]
		if tc.field == "" {
			// A terms filter on analysed text would let "apps" match "team-apps".
			if err == nil || strings.HasSuffix(last.path, "/_search") {
				t.Errorf("%s: want a refusal and no search, err=%v", name, err)
			}
			continue
		}
		if err != nil || !strings.Contains(last.body, `"terms":{"`+tc.field+`":["apps"]}`) {
			t.Errorf("%s: err=%v body=%s", name, err, last.body)
		}
	}
}

func TestNoLimitByDefault(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			rec := &recorder{}
			tool := logTools(b.client(rec.server(t).URL, nil), b.fields, nil)[0]
			ctx := logs.WithIncidentNamespace(context.Background(), "apps")
			if _, err := tool.Call(ctx, `{"namespace":"payments"}`); err != nil {
				t.Fatal(err)
			}
			reqs := rec.all()
			if len(reqs) != 1 {
				t.Fatalf("requests=%d, want 1", len(reqs))
			}
			r := reqs[0]
			sent := r.form.Get("query") + r.body
			if !strings.Contains(sent, "payments") || strings.Contains(sent, "apps") ||
				r.form.Has("extra_filters") || strings.Contains(sent, `"terms"`) {
				t.Errorf("request was changed: %v %s", r.form, r.body)
			}
		})
	}
}

type fakePodLogs struct{ providers.LogReader }

func TestPodLogsStillLimited(t *testing.T) {
	tool := investigate.PodLogsTool{Logs: fakePodLogs{}, AllowedNamespaces: []string{"flux-system"}, IncidentNamespace: "apps"}
	out, err := tool.Call(context.Background(), `{"namespace":"payments","name":"api"}`)
	if err != nil || !strings.Contains(out, "not permitted") {
		t.Fatalf("pod_logs must refuse as before, out=%q err=%v", out, err)
	}
}

func TestIncidentWithoutNamespace(t *testing.T) {
	ctx := logs.WithIncidentNamespace(context.Background(), "")
	if ns, limited := logs.Allowed(ctx, []string{"flux-system"}); !limited || !slices.Equal(ns, []string{"flux-system"}) {
		t.Fatalf("allowed=%v limited=%v", ns, limited)
	}
	// An alert label that is no namespace name must not widen the limit.
	ctx = logs.WithIncidentNamespace(context.Background(), ".*")
	if ns, _ := logs.Allowed(ctx, []string{"flux-system", ""}); !slices.Equal(ns, []string{"flux-system"}) {
		t.Fatalf("allowed=%v", ns)
	}
	// Nothing to read at all: refused, never "everything".
	for _, b := range backends() {
		rec := &recorder{}
		c := b.client(rec.server(t).URL, []string{})
		if _, err := c.Query(context.Background(), `{a="1"}`, providers.TimeWindow{}); err == nil || len(rec.all()) != 0 {
			t.Errorf("%s: want a refusal and no request, err=%v", b.name, err)
		}
	}
}

func TestLimitedClientWithoutFieldRefuses(t *testing.T) {
	for name, c := range map[string]providers.LogsProvider{
		"victorialogs":  victorialogs.New("http://127.0.0.1:0").WithNamespaceLimit("", []string{"apps"}),
		"loki":          loki.New("http://127.0.0.1:0").WithNamespaceLimit("", []string{"apps"}),
		"loki-dotted":   loki.New("http://127.0.0.1:0").WithNamespaceLimit("kubernetes.namespace", []string{"apps"}),
		"elasticsearch": elasticsearch.New("http://127.0.0.1:0", "").WithNamespaceLimit("", []string{"apps"}),
	} {
		_, err := c.Query(context.Background(), `{a="1"}`, providers.TimeWindow{})
		if err == nil || !strings.Contains(err.Error(), "namespace field") {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}
