// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/providers"
)

// fakeInternalErrorLogs simulates a non-RBAC Kubernetes API 500 error from PodLogs.
type fakeInternalErrorLogs struct{}

func (fakeInternalErrorLogs) Query(context.Context, string, providers.TimeWindow) (providers.LogResult, error) {
	return nil, nil
}

func (fakeInternalErrorLogs) PodLogs(_ context.Context, _ providers.PodLogQuery) (providers.LogResult, error) {
	return nil, apierrors.NewInternalError(errors.New("kubelet unreachable: 500 Internal Server Error"))
}

// fakeErrorLogs fails Query with an error.
type fakeErrorLogs struct{ err error }

func (f fakeErrorLogs) Query(context.Context, string, providers.TimeWindow) (providers.LogResult, error) {
	return nil, f.err
}

// fakeLogFieldsProvider implements LogsProvider + LogFieldsProvider for DiscoverLogFieldsTool tests.
type fakeLogFieldsProvider struct {
	fields []providers.FieldCount
}

func (fakeLogFieldsProvider) Query(context.Context, string, providers.TimeWindow) (providers.LogResult, error) {
	return nil, nil
}

func (f fakeLogFieldsProvider) FieldNames(context.Context, string, providers.TimeWindow) ([]providers.FieldCount, error) {
	return f.fields, nil
}

func TestPodLogsRBACSuppressedWhenQueryLogsSucceedsAfter(t *testing.T) {
	ctx := WithGaps(t.Context())
	podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
	if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
		t.Fatalf("pod_logs Call: %v", err)
	}
	if len(gapsFrom(ctx)) != 1 {
		t.Fatalf("before query_logs, expected 1 gap, got %+v", gapsFrom(ctx))
	}

	qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
		{Time: time.Unix(1700000000, 0).UTC(), Message: "payment gateway timeout"},
	}}}
	if _, err := qTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
		t.Fatalf("query_logs Call: %v", err)
	}
	if !collectorLogsCovered(ctx, "payments") {
		t.Fatal("expected payments to be recorded as collector-log covered")
	}
	if gaps := gapsFrom(ctx); len(gaps) != 0 {
		t.Fatalf("pod_logs 403 gap should be suppressed once query_logs returns lines for payments, got %+v", gaps)
	}
}

func TestPodLogsRBACAndAllowlistSuppressedWhenQueryLogsSucceedsBefore(t *testing.T) {
	cases := []struct {
		name     string
		podTool  PodLogsTool
		podArgs  string
		queryArg string
	}{
		{
			name:     "403 forbidden after query_logs",
			podTool:  PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"},
			podArgs:  `{"namespace":"payments"}`,
			queryArg: `{"namespace":"payments"}`,
		},
		{
			name:     "allowlist refusal after query_logs",
			podTool:  PodLogsTool{Logs: &fakeWorkloadLogs{}, IncidentNamespace: "apps", AllowedNamespaces: []string{"flux-system"}},
			podArgs:  `{"namespace":"payments"}`,
			queryArg: `{"namespace":"payments"}`,
		},
		{
			name:     "case-insensitive namespace matching",
			podTool:  PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "Payments"},
			podArgs:  `{"namespace":"Payments"}`,
			queryArg: `{"namespace":"payments"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithGaps(t.Context())
			qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
				{Message: "error connecting to stripe"},
			}}}
			if _, err := qTool.Call(ctx, tc.queryArg); err != nil {
				t.Fatalf("query_logs Call: %v", err)
			}
			if _, err := tc.podTool.Call(ctx, tc.podArgs); err != nil {
				t.Fatalf("pod_logs Call: %v", err)
			}
			if gaps := gapsFrom(ctx); len(gaps) != 0 {
				t.Fatalf("pod_logs refusal should be suppressed when query_logs already covered the namespace, got %+v", gaps)
			}
		})
	}
}

func TestQueryLogsRecordsNamespaceFromReturnedLogFields(t *testing.T) {
	cases := []struct {
		name      string
		logFields LogFields
		fieldKey  string
	}{
		{name: "default LogsQL namespace field", fieldKey: "kubernetes.pod_namespace"},
		{name: "Loki namespace field", logFields: LogFields{Dialect: DialectLogQL}, fieldKey: "namespace"},
		{name: "Elastic namespace field", logFields: LogFields{Dialect: DialectElastic}, fieldKey: "kubernetes.namespace"},
		{name: "otel k8s_namespace_name field", fieldKey: "k8s_namespace_name"},
		{name: "kubernetes_namespace field", fieldKey: "kubernetes_namespace"},
		{name: "custom configured namespace field", logFields: LogFields{NamespaceField: "custom_ns"}, fieldKey: "custom_ns"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithGaps(t.Context())
			podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
			if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
				t.Fatalf("pod_logs Call: %v", err)
			}
			// Raw query without structured in.Namespace; coverage comes from returned log line fields.
			qTool := QueryLogsTool{
				Fields: tc.logFields,
				Logs: fakeLogs{lines: providers.LogResult{
					{
						Message: "checkout failed",
						Fields:  map[string]string{tc.fieldKey: "payments"},
					},
				}},
			}
			rawQuery := `{"query":"{app=\"checkout\"}"}`
			if tc.logFields.Dialect == DialectElastic {
				rawQuery = `{"query":"app:\"checkout\""}`
			}
			if _, err := qTool.Call(ctx, rawQuery); err != nil {
				t.Fatalf("query_logs Call: %v", err)
			}
			if !collectorLogsCovered(ctx, "payments") {
				t.Fatalf("expected payments to be covered from returned line field %q", tc.fieldKey)
			}
			if gaps := gapsFrom(ctx); len(gaps) != 0 {
				t.Fatalf("expected pod_logs gap suppressed via returned field %q, got %+v", tc.fieldKey, gaps)
			}
		})
	}
}

func TestLogsErrorSummarySuppressesPodLogsRBACGap(t *testing.T) {
	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	t.Run("non-empty buckets suppress gap", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		summaryTool := LogsErrorSummaryTool{Logs: &fakeLogStats{
			buckets: []providers.Bucket{{Time: base, Level: "error", Count: 12}},
		}}
		if _, err := summaryTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("logs_error_summary Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 0 {
			t.Fatalf("expected pod_logs gap suppressed after logs_error_summary hits, got %+v", gaps)
		}
	})

	t.Run("non-empty top messages suppress gap", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		summaryTool := LogsErrorSummaryTool{Logs: &fakeLogStats{
			msgs: []providers.MsgCount{{Message: "db timeout", Count: 5, First: base, Last: base}},
		}}
		if _, err := summaryTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("logs_error_summary Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 0 {
			t.Fatalf("expected pod_logs gap suppressed after logs_error_summary messages, got %+v", gaps)
		}
	})

	t.Run("empty summary keeps gap", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		summaryTool := LogsErrorSummaryTool{Logs: &fakeLogStats{}}
		if _, err := summaryTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("logs_error_summary Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("empty logs_error_summary must NOT suppress gap, got %+v", gaps)
		}
	})

	t.Run("zero-count buckets only keeps gap", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		summaryTool := LogsErrorSummaryTool{Logs: &fakeLogStats{
			buckets: []providers.Bucket{{Time: base, Level: "error", Count: 0}},
		}}
		if _, err := summaryTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("logs_error_summary Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("zero-count buckets must NOT suppress gap, got %+v", gaps)
		}
	})

	t.Run("raw query ignores structured namespace param for coverage", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		summaryTool := LogsErrorSummaryTool{Logs: &fakeLogStats{
			buckets: []providers.Bucket{{Time: base, Level: "error", Count: 7}},
		}}
		if _, err := summaryTool.Call(ctx, `{"query":"{kubernetes.pod_namespace=\"other-ns\"}","namespace":"payments"}`); err != nil {
			t.Fatalf("logs_error_summary Call: %v", err)
		}
		if collectorLogsCovered(ctx, "payments") {
			t.Fatal("raw query must NOT mark ignored structured namespace as covered")
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("raw query logs_error_summary must NOT suppress gap for ignored namespace, got %+v", gaps)
		}
	})

	t.Run("summary error keeps gap", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		summaryTool := LogsErrorSummaryTool{Logs: &fakeLogStats{
			hitsErr: errors.New("backend down"),
			msgsErr: errors.New("backend down"),
		}}
		if _, err := summaryTool.Call(ctx, `{"namespace":"payments"}`); err == nil {
			t.Fatal("expected error from logs_error_summary")
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("failing logs_error_summary must NOT suppress gap, got %+v", gaps)
		}
	})
}

func TestQueryLogsEmptyOrErrorKeepsPodLogsRBACGap(t *testing.T) {
	t.Run("0 lines returned", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		qTool := QueryLogsTool{Logs: fakeLogs{}}
		if _, err := qTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("query_logs Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("0-line query_logs must NOT suppress pod_logs gap, got %+v", gaps)
		}
	})

	t.Run("query_logs error", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		qTool := QueryLogsTool{Logs: fakeErrorLogs{err: errors.New("logs status 502: bad gateway")}}
		if _, err := qTool.Call(ctx, `{"namespace":"payments"}`); err == nil {
			t.Fatal("expected error from query_logs")
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("errored query_logs must NOT suppress pod_logs gap, got %+v", gaps)
		}
	})

	t.Run("discover_log_fields does not record coverage", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		dTool := DiscoverLogFieldsTool{Logs: fakeLogFieldsProvider{
			fields: []providers.FieldCount{{Name: "kubernetes.pod_namespace", Hits: 100}},
		}}
		if _, err := dTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("discover_log_fields Call: %v", err)
		}
		if collectorLogsCovered(ctx, "payments") {
			t.Fatal("discover_log_fields must NOT mark a namespace as collector-log covered")
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("discover_log_fields must NOT suppress pod_logs gap, got %+v", gaps)
		}
	})
}

func TestQueryLogsOtherNamespaceKeepsPodLogsRBACGap(t *testing.T) {
	t.Run("structured other namespace", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Message: "unrelated log", Fields: map[string]string{"kubernetes.pod_namespace": "other-ns"}},
		}}}
		if _, err := qTool.Call(ctx, `{"namespace":"other-ns"}`); err != nil {
			t.Fatalf("query_logs Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("coverage of other-ns must NOT suppress gap for payments, got %+v", gaps)
		}
	})

	t.Run("raw query ignores structured namespace param for coverage", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		podTool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Message: "unrelated log", Fields: map[string]string{"kubernetes.pod_namespace": "other-ns"}},
		}}}
		if _, err := qTool.Call(ctx, `{"query":"{kubernetes.pod_namespace=\"other-ns\"}","namespace":"payments"}`); err != nil {
			t.Fatalf("query_logs Call: %v", err)
		}
		if collectorLogsCovered(ctx, "payments") {
			t.Fatal("raw query must NOT mark ignored structured namespace as covered")
		}
		if !collectorLogsCovered(ctx, "other-ns") {
			t.Fatal("expected returned log line namespace other-ns to be covered")
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("raw query for other-ns must NOT suppress gap for payments, got %+v", gaps)
		}
	})
}

func TestPodLogsNonRBACFailuresNeverSuppressed(t *testing.T) {
	t.Run("500 Internal Server Error through loop", func(t *testing.T) {
		qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Message: "error line", Fields: map[string]string{"kubernetes.pod_namespace": "payments"}},
		}}}
		podTool := PodLogsTool{Logs: fakeInternalErrorLogs{}, AllowedNamespaces: []string{"payments"}}
		li := &LoopInvestigator{Tools: []Tool{podTool, qTool}}
		got := investigateGaps(t, li,
			[]providers.ToolCall{call("pod_logs", `{"namespace":"payments"}`)},
			[]providers.ToolCall{call("query_logs", `{"namespace":"payments"}`)},
		)
		if len(got.Unchecked) != 1 {
			t.Fatalf("500 Internal Server Error from pod_logs must remain in Unchecked, got %q", got.Unchecked)
		}
		if !strings.Contains(got.Unchecked[0], "pod_logs") || !strings.Contains(got.Unchecked[0], "500 Internal Server Error") {
			t.Fatalf("Unchecked = %q, want pod_logs 500 Internal Server Error", got.Unchecked)
		}
	})

	t.Run("fan-out unread container gap preserved", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{{Message: "ok"}}}}
		if _, err := qTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("query_logs Call: %v", err)
		}
		podTool := PodLogsTool{
			Logs: &fakeWorkloadLogs{lines: providers.LogResult{
				{Message: "web/app: log stream failed", Gap: "log of web/app unread"},
			}},
			IncidentNamespace: "payments",
		}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("fan-out unread gap must NOT be suppressed, got %+v", gaps)
		}
	})

	t.Run("truncation gap preserved", func(t *testing.T) {
		ctx := WithGaps(t.Context())
		qTool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{{Message: "ok"}}}}
		if _, err := qTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("query_logs Call: %v", err)
		}
		var lines providers.LogResult
		base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		for i := range maxToolRows + 10 {
			lines = append(lines, providers.LogLine{
				Time:    base.Add(time.Duration(i) * time.Second),
				Message: "unique line " + string(rune('a'+i/26)) + string(rune('a'+i%26)),
			})
		}
		podTool := PodLogsTool{Logs: &fakeWorkloadLogs{lines: lines}, IncidentNamespace: "payments"}
		if _, err := podTool.Call(ctx, `{"namespace":"payments"}`); err != nil {
			t.Fatalf("pod_logs Call: %v", err)
		}
		if gaps := gapsFrom(ctx); len(gaps) != 1 {
			t.Fatalf("truncation gap must NOT be suppressed, got %+v", gaps)
		}
	})
}

func TestDropCoveredPodLogDataGaps(t *testing.T) {
	ctxCovered := func(incidentNS string, covered ...string) context.Context {
		ctx := logs.WithIncidentNamespace(WithGaps(t.Context()), incidentNS)
		recordCollectorLogsOK(ctx, covered...)
		return ctx
	}

	cases := []struct {
		name string
		ctx  context.Context
		in   []string
		want []string
	}{
		{
			name: "strips explicit covered namespace RBAC gap",
			ctx:  ctxCovered("payments", "payments"),
			in: []string{
				`pod_logs for namespace "payments" denied: pods/log RBAC forbidden`,
				`query_metrics: no series matched for custom_metric`,
			},
			want: []string{`query_metrics: no series matched for custom_metric`},
		},
		{
			name: "strips generic pod_logs RBAC gap via incident namespace",
			ctx:  ctxCovered("payments", "payments"),
			in: []string{
				`pod_logs: RBAC access denied (pods/log forbidden)`,
				`pod_logs: namespace not permitted by pod_log_namespaces allowlist`,
			},
			want: nil,
		},
		{
			name: "strips slash-form workload reference in covered namespace",
			ctx:  ctxCovered("apps", "payments"),
			in: []string{
				`pod_logs for payments/checkout-api returned 403 Forbidden`,
			},
			want: nil,
		},
		{
			name: "preserves uncovered namespace explicitly named",
			ctx:  ctxCovered("payments", "payments"),
			in: []string{
				`pod_logs for namespace "kube-system" is not permitted by allowlist`,
				`pod_logs for billing: 403 Forbidden`,
				`pod_logs in other-ns namespace: access denied`,
			},
			want: []string{
				`pod_logs for namespace "kube-system" is not permitted by allowlist`,
				`pod_logs for billing: 403 Forbidden`,
				`pod_logs in other-ns namespace: access denied`,
			},
		},
		{
			name: "preserves generic pod_logs gap when an uncovered pod_logs denial exists",
			ctx: func() context.Context {
				ctx := ctxCovered("payments", "payments")
				recordPodLogDeniedGap(ctx, "pod_logs", "pod logs of namespace kube-system", "kube-system", "namespace not permitted")
				return ctx
			}(),
			in: []string{
				`pod_logs: namespace not permitted`,
			},
			want: []string{
				`pod_logs: namespace not permitted`,
			},
		},
		{
			name: "preserves non-RBAC pod_logs errors even for covered namespace",
			ctx:  ctxCovered("payments", "payments"),
			in: []string{
				`pod_logs for namespace payments returned 500 Internal Server Error`,
				`pod_logs for payments timed out after 30s`,
				`pod_logs in payments: kubelet unreachable`,
				`pod_logs for payments: dial tcp 10.0.0.2:10250: connection refused`,
				`pod_logs for namespace payments truncated (only the newest 50 messages shown)`,
				`pod_logs for payments: fan-out error reading 2 pods`,
			},
			want: []string{
				`pod_logs for namespace payments returned 500 Internal Server Error`,
				`pod_logs for payments timed out after 30s`,
				`pod_logs in payments: kubelet unreachable`,
				`pod_logs for payments: dial tcp 10.0.0.2:10250: connection refused`,
				`pod_logs for namespace payments truncated (only the newest 50 messages shown)`,
				`pod_logs for payments: fan-out error reading 2 pods`,
			},
		},
		{
			name: "preserves non-pod_logs gaps",
			ctx:  ctxCovered("payments", "payments"),
			in: []string{
				`controller_logs for payments: access denied`,
				`kube_events in payments: forbidden`,
				`pod_status in payments: 403 forbidden`,
				`query_metrics: 502 bad gateway`,
				`pod_logs RBAC denied and query_metrics failed`,
			},
			want: []string{
				`controller_logs for payments: access denied`,
				`kube_events in payments: forbidden`,
				`pod_status in payments: 403 forbidden`,
				`query_metrics: 502 bad gateway`,
				`pod_logs RBAC denied and query_metrics failed`,
			},
		},
		{
			name: "no-op when no collector logs covered",
			ctx:  logs.WithIncidentNamespace(WithGaps(t.Context()), "payments"),
			in:   []string{`pod_logs for payments: RBAC forbidden`},
			want: []string{`pod_logs for payments: RBAC forbidden`},
		},
		{
			name: "no-op on unarmed context",
			ctx:  t.Context(),
			in:   []string{`pod_logs for payments: RBAC forbidden`},
			want: []string{`pod_logs for payments: RBAC forbidden`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dropCoveredPodLogDataGaps(tc.ctx, tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("dropCoveredPodLogDataGaps =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

func TestPodLogsRefusalAndSchemaGuideDataGapsSuppression(t *testing.T) {
	t.Run("403 refusal message guides data_gaps suppression", func(t *testing.T) {
		tool := PodLogsTool{Logs: fakeForbiddenLogs{}, IncidentNamespace: "payments"}
		out, err := tool.Call(t.Context(), `{"namespace":"payments"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		for _, want := range []string{"query_logs", "logs_error_summary", "data_gaps"} {
			if !strings.Contains(out, want) {
				t.Errorf("403 refusal message should mention %q:\n%s", want, out)
			}
		}
	})

	t.Run("allowlist refusal message guides data_gaps suppression", func(t *testing.T) {
		tool := PodLogsTool{Logs: &fakeWorkloadLogs{}, IncidentNamespace: "apps", AllowedNamespaces: []string{"flux-system"}}
		out, err := tool.Call(t.Context(), `{"namespace":"payments"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		for _, want := range []string{"query_logs", "logs_error_summary", "data_gaps"} {
			if !strings.Contains(out, want) {
				t.Errorf("allowlist refusal message should mention %q:\n%s", want, out)
			}
		}
	})

	t.Run("submit_findings data_gaps schema mentions pod_logs rule and keeps anti-speculation words", func(t *testing.T) {
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal([]byte(submitFindingsSpec().Schema), &schema); err != nil {
			t.Fatalf("unmarshal schema: %v", err)
		}
		desc := schema.Properties["data_gaps"].Description
		for _, want := range []string{"pod_logs", "query_logs", "logs_error_summary", "discover_metrics", "discover_log_fields", "speculate"} {
			if !strings.Contains(desc, want) {
				t.Errorf("data_gaps schema description must mention %q:\n%s", want, desc)
			}
		}
	})
}

func TestLoopSuppressesCoveredPodLogsGapEndToEnd(t *testing.T) {
	// Capture the reviewer request so we can assert the suppressed pod_logs RBAC gap
	// never enters verifyFindings' Gaps section (avoiding any DependsOnGap -20 penalty).
	var reviewerPrompt string
	verifier := &funcModel{complete: func(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
		if len(req.Messages) > 0 {
			reviewerPrompt = req.Messages[0].Content
		}
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{{
				ID:   "v1",
				Name: submitVerdictsName,
				Args: `{"verdicts":[{"index":0,"verdict":"keep","confidence":0.9,"failure_seen":true,"link_seen":true,"depends_on_gaps":[],"ungrounded_evidence":[],"reason":"verified via query_logs"}]}`,
			}},
		}, nil
	}}

	mainModel := &scriptModel{responses: []providers.CompletionResponse{
		{ToolCalls: []providers.ToolCall{call("pod_logs", `{"namespace":"payments"}`)}},
		{ToolCalls: []providers.ToolCall{call("query_logs", `{"namespace":"payments"}`)}},
		{ToolCalls: []providers.ToolCall{call(submitFindingsName, `{
			"title":"PaymentsErrorSpike",
			"verdict":"action_required",
			"confidence":0.9,
			"root_causes":[{
				"summary":"checkout-api fails connecting to postgres-primary in payments",
				"confidence":0.9,
				"evidence":["query_logs: dial tcp postgres-primary:5432: connection refused"],
				"suggested_action":"restore postgres-primary connectivity"
			}],
			"data_gaps":[
				"pod_logs for namespace payments denied by RBAC (pods/log forbidden)",
				"query_metrics: backend returned 502 bad gateway"
			]
		}`)}},
	}}

	var got *providers.Investigation
	li := &LoopInvestigator{
		Model:           mainModel,
		Verifier:        VerifyOn(verifier, nil),
		Verify:          true,
		RulesConfidence: true,
		Tools: []Tool{
			PodLogsTool{Logs: fakeForbiddenLogs{}},
			QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
				{
					Time:    time.Unix(1700000000, 0).UTC(),
					Message: "dial tcp postgres-primary:5432: connection refused",
					Fields:  map[string]string{"kubernetes.pod_namespace": "payments"},
				},
			}}},
		},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnComplete: func(inv providers.Investigation) { got = &inv },
	}

	req := Request{
		Title:    "PaymentsErrorSpike",
		Workload: providers.Workload{Kind: "Deployment", Name: "checkout-api", Namespace: "payments"},
	}
	if err := li.Investigate(t.Context(), req); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if got == nil {
		t.Fatal("OnComplete not called")
	}

	// 1. Unchecked must NOT contain the covered pod_logs RBAC gap.
	if len(got.Unchecked) != 0 {
		t.Fatalf("Unchecked = %q, want empty (covered pod_logs RBAC gap must be suppressed)", got.Unchecked)
	}
	// 2. Reviewer prompt must NOT list the covered pod_logs gap.
	if strings.Contains(reviewerPrompt, "pod logs of namespace payments") {
		t.Fatalf("verifyFindings saw suppressed pod_logs gap in reviewer prompt:\n%s", reviewerPrompt)
	}
	// 3. DataGaps must strip the covered pod_logs RBAC item while keeping query_metrics.
	wantDataGaps := []string{"query_metrics: backend returned 502 bad gateway"}
	if !slices.Equal(got.DataGaps, wantDataGaps) {
		t.Fatalf("DataGaps = %q, want %q", got.DataGaps, wantDataGaps)
	}
	// 4. Evidence must NOT gain artificial synthesized bullets.
	wantEvidence := []string{"query_logs: dial tcp postgres-primary:5432: connection refused"}
	if len(got.RootCauses) != 1 || !slices.Equal(got.RootCauses[0].Evidence, wantEvidence) {
		t.Fatalf("RootCauses[0].Evidence = %q, want untouched %q", got.RootCauses[0].Evidence, wantEvidence)
	}
	// 5. RuleConfidence must stay 0.90 (no -0.20 DependsOnGap penalty).
	if got.RootCauses[0].RuleConfidence != 0.9 {
		t.Fatalf("RuleConfidence = %v, want 0.9 (no DependsOnGap penalty); facts=%q", got.RootCauses[0].RuleConfidence, got.RootCauses[0].Facts)
	}
	if strings.Contains(got.RootCauses[0].Facts, "depends on a gap") {
		t.Fatalf("Facts unexpectedly contains depends on a gap: %q", got.RootCauses[0].Facts)
	}
}

// funcModel is a minimal ModelProvider backed by a function for test assertions.
type funcModel struct {
	complete func(context.Context, providers.CompletionRequest) (providers.CompletionResponse, error)
}

func (m *funcModel) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	return m.complete(ctx, req)
}
