// SPDX-License-Identifier: Apache-2.0

package ask

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

var tool = providers.ToolSpec{Name: "report", Schema: `{"type":"object","required":["id","score"]}`}

const good = `{"id":"a","score":1}`

type model struct {
	replies []providers.CompletionResponse
	errs    []error
	reqs    []providers.CompletionRequest
}

func (m *model) Complete(_ context.Context, r providers.CompletionRequest) (providers.CompletionResponse, error) {
	i := len(m.reqs)
	m.reqs = append(m.reqs, r)
	var resp providers.CompletionResponse
	var err error
	if i < len(m.replies) {
		resp = m.replies[i]
	}
	if i < len(m.errs) {
		err = m.errs[i]
	}
	return resp, err
}

func call(name, args string) providers.CompletionResponse {
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "1", Name: name, Args: args}}}
}

func text(s string) providers.CompletionResponse { return providers.CompletionResponse{Text: s} }

func meter(t *testing.T) (*telemetry.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(noop.NewMeterProvider()) })
	return telemetry.NewMetrics(), reader
}

// answers returns the results counted on runlore_model_answers_total for call "test".
func answers(t *testing.T, reader *sdkmetric.ManualReader) string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name != "runlore_model_answers_total" {
				continue
			}
			for _, dp := range md.Data.(metricdata.Sum[int64]).DataPoints {
				call, _ := dp.Attributes.Value("call")
				result, _ := dp.Attributes.Value("result")
				if call.AsString() == "test" && dp.Value == 1 {
					out = append(out, result.AsString())
				}
			}
		}
	}
	return strings.Join(out, ",")
}

func request(m *telemetry.Metrics) Request {
	return Request{Call: "test", System: "sys", Tool: tool, Metrics: m,
		Messages: []providers.Message{{Role: "user", Content: "question"}}}
}

// assertAsked checks that no request is empty, forces nothing and offers only the tool.
func assertAsked(t *testing.T, reqs []providers.CompletionRequest) {
	t.Helper()
	for _, r := range reqs {
		if !reflect.DeepEqual(r.Tools, []providers.ToolSpec{tool}) {
			t.Fatalf("tools = %+v", r.Tools)
		}
		if !strings.HasSuffix(r.Messages[len(r.Messages)-1].Content, "reply with only the same JSON object.") {
			t.Fatalf("last message does not end with the instruction: %+v", r.Messages)
		}
		for _, msg := range r.Messages {
			if strings.TrimSpace(msg.Content) == "" || len(msg.ToolCalls) > 0 {
				t.Fatalf("empty or protocol-bearing turn replayed: %+v", msg)
			}
		}
	}
}

func TestAsk(t *testing.T) {
	cases := []struct {
		name     string
		replies  []providers.CompletionResponse
		requests int
		result   string
	}{
		{"tool call", []providers.CompletionResponse{call("report", good)}, 1, "tool"},
		{"bare JSON", []providers.CompletionResponse{text(good)}, 1, "json"},
		{"fenced after a sentence", []providers.CompletionResponse{text("Here it is.\n```json\n" + good + "\n```")}, 1, "json"},
		{"prose, then a tool call", []providers.CompletionResponse{text("Hm."), call("report", good)}, 2, "second_ask"},
		{"empty, then JSON", []providers.CompletionResponse{{}, text(good)}, 2, "second_ask"},
		{"prose twice", []providers.CompletionResponse{text("Hm."), text("Hm.")}, 2, "none"},
		{"another tool", []providers.CompletionResponse{call("other", good), call("report", good)}, 2, "second_ask"},
		{"malformed arguments, then good ones", []providers.CompletionResponse{call("report", `{`), call("report", good)}, 2, "second_ask"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			metrics, reader := meter(t)
			m := &model{replies: c.replies}
			got, err := Ask(context.Background(), m, request(metrics))
			want := good
			if c.result == "none" {
				want = ""
				if !errors.Is(err, ErrNoAnswer) {
					t.Fatalf("err = %v, want ErrNoAnswer", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got.Args != want || got.Requests != c.requests || len(m.reqs) != c.requests {
				t.Fatalf("got %q after %d requests, want %q after %d", got.Args, got.Requests, want, c.requests)
			}
			if r := answers(t, reader); r != c.result {
				t.Fatalf("metric result = %q, want %q", r, c.result)
			}
			assertAsked(t, m.reqs)
		})
	}
}

func TestAskIgnoresAmbiguousText(t *testing.T) {
	for name, reply := range map[string]string{
		"two objects":            good + "\n" + good,
		"a missing required key": `{"id":"a"}`,
		"a key in another case":  `{"ID":"a","score":1}`,
		"an array":               "[" + good + "]",
		"quoted from the evidence, then answered": `The log says {"level":"error"}. ` + good,
		"a broken object around a valid one":      `{"note": "x", ` + good,
		"an object inside another":                `{"answer":` + good + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := FromText(reply, tool.Schema); ok {
				t.Fatalf("FromText accepted %q as %q", reply, got)
			}
			m := &model{replies: []providers.CompletionResponse{text(reply), text(reply)}}
			if got, err := Ask(context.Background(), m, request(nil)); got.Args != "" || !errors.Is(err, ErrNoAnswer) {
				t.Fatalf("got %q err=%v", got.Args, err)
			}
		})
	}
	if _, ok := FromText(`Pods match {app="x"} [1]: `+good, tool.Schema); !ok {
		t.Fatal("braces in prose that are not JSON must not hide the answer")
	}
}

func TestAskStopsAtOnce(t *testing.T) {
	boom := errors.New("boom")
	for name, c := range map[string]struct {
		m    *model
		want error
	}{
		"a refusal":       {&model{replies: []providers.CompletionResponse{{Text: good, StopReason: "refusal"}}}, ErrNoAnswer},
		"a cut-off reply": {&model{replies: []providers.CompletionResponse{{ToolCalls: call("report", good).ToolCalls, Truncated: true}}}, ErrNoAnswer},
		"an error":        {&model{errs: []error{boom}}, boom},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Ask(context.Background(), c.m, request(nil))
			if !errors.Is(err, c.want) || got.Args != "" || len(c.m.reqs) != 1 {
				t.Fatalf("got %q err=%v requests=%d", got.Args, err, len(c.m.reqs))
			}
		})
	}
}

func TestAskObeysTheLimit(t *testing.T) {
	m := &model{replies: []providers.CompletionResponse{text("Hm.")}}
	r := request(nil)
	var estimate int
	r.Again = func(n int) bool { estimate = n; return false }
	got, err := Ask(context.Background(), m, r)
	if !errors.Is(err, ErrNoAnswer) || got.Requests != 1 || len(m.reqs) != 1 || estimate <= 0 {
		t.Fatalf("requests=%d err=%v estimate=%d", len(m.reqs), err, estimate)
	}
}

func TestAskCountsBothRequests(t *testing.T) {
	first, second := text("Hm."), text(good)
	first.Usage, first.Attempts = providers.Usage{InputTokens: 10, OutputTokens: 1, CachedInputTokens: 2, CacheWriteTokens: 3}, 1
	second.Usage, second.Attempts = providers.Usage{InputTokens: 20, OutputTokens: 2, CachedInputTokens: 4, CacheWriteTokens: 5}, 2
	r := request(nil)
	var seen int
	r.Each = func(Exchange) { seen++ }
	r.Again = func(int) bool {
		if seen != 1 {
			t.Fatalf("the first request must be counted before the limit is consulted, seen=%d", seen)
		}
		return true
	}
	got, err := Ask(context.Background(), &model{replies: []providers.CompletionResponse{first, second}}, r)
	if err != nil {
		t.Fatal(err)
	}
	want := providers.Usage{InputTokens: 30, OutputTokens: 3, CachedInputTokens: 6, CacheWriteTokens: 8}
	if got.Response.Usage != want || got.Response.Attempts != 3 || seen != 2 {
		t.Fatalf("usage=%+v attempts=%d seen=%d", got.Response.Usage, got.Response.Attempts, seen)
	}
}
