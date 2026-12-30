// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/signalscope"
)

func TestQueryMetricsFlagsMixedClusters(t *testing.T) {
	scopedCtx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Metrics: map[string]string{"cluster": "prod-a"},
	})
	wantFlag := "Note: these results cover cluster=prod-a, prod-b; this incident is on cluster=prod-a."

	t.Run("instant query flags mixed clusters", func(t *testing.T) {
		tool := QueryMetricsTool{Metrics: fakeMetrics{samples: providers.Samples{
			{Metric: map[string]string{"__name__": "up", "cluster": "prod-a", "pod": "api-1"}, Value: 1},
			{Metric: map[string]string{"__name__": "up", "cluster": "prod-b", "pod": "api-2"}, Value: 2},
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"up"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !strings.Contains(out, wantFlag+"\n") {
			t.Fatalf("instant output missing mixed-cluster flag:\nwant: %s\ngot:\n%s", wantFlag, out)
		}
	})

	t.Run("instant query checks rows beyond 50-row display cap", func(t *testing.T) {
		samples := make(providers.Samples, maxToolRows+5)
		for i := range maxToolRows + 4 {
			samples[i] = providers.Sample{
				Metric: map[string]string{"__name__": "up", "cluster": "prod-a", "pod": "p-" + strconvItoa(i)},
				Value:  float64(1000 - i),
			}
		}
		// Lowest |value| so it sorts past the 50-row display cap.
		samples[maxToolRows+4] = providers.Sample{
			Metric: map[string]string{"__name__": "up", "cluster": "prod-b", "pod": "hidden"},
			Value:  0.1,
		}
		tool := QueryMetricsTool{Metrics: fakeMetrics{samples: samples}}
		out, err := tool.Call(scopedCtx, `{"query":"up"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !strings.Contains(out, wantFlag+"\n") {
			t.Fatalf("instant output must flag mixed cluster past display cap:\nwant: %s\ngot:\n%s", wantFlag, out)
		}
	})

	t.Run("instant query single matching cluster emits no Note", func(t *testing.T) {
		tool := QueryMetricsTool{Metrics: fakeMetrics{samples: providers.Samples{
			{Metric: map[string]string{"__name__": "up", "cluster": "prod-a"}, Value: 1},
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"up"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("unexpected Note for matching cluster:\n%s", out)
		}
	})

	t.Run("instant query without scope in context emits no Note", func(t *testing.T) {
		tool := QueryMetricsTool{Metrics: fakeMetrics{samples: providers.Samples{
			{Metric: map[string]string{"__name__": "up", "cluster": "prod-a"}, Value: 1},
			{Metric: map[string]string{"__name__": "up", "cluster": "prod-b"}, Value: 2},
		}}}
		out, err := tool.Call(context.Background(), `{"query":"up"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("unexpected Note without scope in ctx:\n%s", out)
		}
	})

	t.Run("range query flags mixed clusters", func(t *testing.T) {
		now := time.Unix(1700000000, 0).UTC()
		fm := &fakeRangeMetrics{matrix: providers.Matrix{
			{
				Metric: map[string]string{"__name__": "cpu", "cluster": "prod-a"},
				Points: []providers.Point{{Time: now, Value: 1}, {Time: now.Add(time.Minute), Value: 2}},
			},
			{
				Metric: map[string]string{"__name__": "cpu", "cluster": "prod-b"},
				Points: []providers.Point{{Time: now, Value: 3}, {Time: now.Add(time.Minute), Value: 4}},
			},
		}}
		tool := QueryMetricsRangeTool{Metrics: fm}
		out, err := tool.Call(scopedCtx, `{"query":"cpu"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !strings.Contains(out, wantFlag+"\n") {
			t.Fatalf("range output missing mixed-cluster flag:\nwant: %s\ngot:\n%s", wantFlag, out)
		}
	})

	t.Run("range query checks series beyond 50-row display cap", func(t *testing.T) {
		now := time.Unix(1700000000, 0).UTC()
		matrix := make(providers.Matrix, maxToolRows+2)
		for i := range maxToolRows + 1 {
			matrix[i] = providers.Series{
				Metric: map[string]string{"__name__": "cpu", "cluster": "prod-a", "pod": "p-" + strconvItoa(i)},
				Points: []providers.Point{{Time: now, Value: 1}},
			}
		}
		matrix[maxToolRows+1] = providers.Series{
			Metric: map[string]string{"__name__": "cpu", "cluster": "prod-b", "pod": "hidden"},
			Points: []providers.Point{{Time: now, Value: 2}},
		}
		tool := QueryMetricsRangeTool{Metrics: &fakeRangeMetrics{matrix: matrix}}
		out, err := tool.Call(scopedCtx, `{"query":"cpu"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !strings.Contains(out, wantFlag+"\n") {
			t.Fatalf("range output must flag mixed cluster past display cap:\nwant: %s\ngot:\n%s", wantFlag, out)
		}
	})
}

func TestQueryMetricsNoFlagForScalarOrUnlabeledSeries(t *testing.T) {
	scopedCtx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Metrics: map[string]string{"cluster": "prod-a"},
	})

	t.Run("instant scalar and sum-by-pod without cluster label", func(t *testing.T) {
		tool := QueryMetricsTool{Metrics: fakeMetrics{samples: providers.Samples{
			{Metric: nil, Value: 42},
			{Metric: map[string]string{}, Value: 17},
			{Metric: map[string]string{"pod": "api-0"}, Value: 5},
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"sum by(pod)(rate(http_requests_total[5m]))"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("scalar/unlabeled instant query must not emit false Note:\n%s", out)
		}
	})

	t.Run("range scalar and sum-by-pod without cluster label", func(t *testing.T) {
		now := time.Unix(1700000000, 0).UTC()
		tool := QueryMetricsRangeTool{Metrics: &fakeRangeMetrics{matrix: providers.Matrix{
			{Metric: nil, Points: []providers.Point{{Time: now, Value: 42}}},
			{Metric: map[string]string{"pod": "api-0"}, Points: []providers.Point{{Time: now, Value: 5}}},
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"sum by(pod)(rate(http_requests_total[5m]))"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("scalar/unlabeled range query must not emit false Note:\n%s", out)
		}
	})
}

func TestQueryLogsFlagsMixedClusters(t *testing.T) {
	scopedCtx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Logs:    map[string]string{"cluster": "prod-a"},
	})
	ts := time.Unix(1700000000, 0).UTC()
	wantFlag := "Note: these results cover cluster=prod-a, prod-b; this incident is on cluster=prod-a."

	t.Run("mixed clusters emit Note", func(t *testing.T) {
		tool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Time: ts, Message: "err a", Fields: map[string]string{"cluster": "prod-a"}},
			{Time: ts, Message: "err b", Fields: map[string]string{"cluster": "prod-b"}},
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"error"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !strings.Contains(out, wantFlag+"\n") {
			t.Fatalf("logs output missing mixed-cluster flag:\nwant: %s\ngot:\n%s", wantFlag, out)
		}
	})

	t.Run("checks log lines beyond 50-row display cap", func(t *testing.T) {
		lines := make(providers.LogResult, maxToolRows+2)
		for i := range maxToolRows + 1 {
			lines[i] = providers.LogLine{
				Time:    ts,
				Message: "err a",
				Fields:  map[string]string{"cluster": "prod-a"},
			}
		}
		lines[maxToolRows+1] = providers.LogLine{
			Time:    ts,
			Message: "err b",
			Fields:  map[string]string{"cluster": "prod-b"},
		}
		tool := QueryLogsTool{Logs: fakeLogs{lines: lines}}
		out, err := tool.Call(scopedCtx, `{"query":"error"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if !strings.Contains(out, wantFlag+"\n") {
			t.Fatalf("logs output must flag mixed cluster past display cap:\nwant: %s\ngot:\n%s", wantFlag, out)
		}
	})

	t.Run("single matching cluster emits no Note", func(t *testing.T) {
		tool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Time: ts, Message: "err a", Fields: map[string]string{"cluster": "prod-a"}},
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"error"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("unexpected Note for matching cluster:\n%s", out)
		}
	})

	t.Run("without scope in context emits no Note", func(t *testing.T) {
		tool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Time: ts, Message: "err a", Fields: map[string]string{"cluster": "prod-a"}},
			{Time: ts, Message: "err b", Fields: map[string]string{"cluster": "prod-b"}},
		}}}
		out, err := tool.Call(context.Background(), `{"query":"error"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("unexpected Note without scope in ctx:\n%s", out)
		}
	})
}

func TestQueryLogsNoFlagWithTruncationLine(t *testing.T) {
	scopedCtx := signalscope.With(context.Background(), signalscope.Scope{
		Cluster: "prod-a",
		Logs:    map[string]string{"cluster": "prod-a"},
	})
	ts := time.Unix(1700000000, 0).UTC()

	t.Run("matching lines plus TruncationLine emit no Note", func(t *testing.T) {
		tool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			{Time: ts, Message: "err a", Fields: map[string]string{"cluster": "prod-a"}},
			providers.TruncationLine(200),
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"error"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("TruncationLine with nil Fields must not trigger false Note:\n%s", out)
		}
	})

	t.Run("TruncationLine alone emits no Note", func(t *testing.T) {
		tool := QueryLogsTool{Logs: fakeLogs{lines: providers.LogResult{
			providers.TruncationLine(200),
		}}}
		out, err := tool.Call(scopedCtx, `{"query":"error"}`)
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if strings.Contains(out, "Note:") {
			t.Fatalf("TruncationLine alone must not trigger false Note:\n%s", out)
		}
	})
}
