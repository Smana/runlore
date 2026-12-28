// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"io"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

const askFindings = `{"confidence":0.6,"verdict":"action_suggested","root_causes":[{"summary":"oom","confidence":0.6,"evidence":["OOMKilled"]}]}`

// spyTool records how often it ran; it stands in for query_logs.
type spyTool struct {
	name  string
	calls *int
}

func (s spyTool) Name() string        { return s.name }
func (s spyTool) Description() string { return "spy" }
func (s spyTool) Schema() string      { return `{"type":"object"}` }
func (s spyTool) Call(context.Context, string) (string, error) {
	*s.calls++
	return "ok", nil
}

type panicTool struct{}

func (panicTool) Name() string                                 { return "query_logs" }
func (panicTool) Description() string                          { return "panics" }
func (panicTool) Schema() string                               { return `{"type":"object"}` }
func (panicTool) Call(context.Context, string) (string, error) { panic("index out of range") }

// repeatModel answers every request past its script with the last reply.
type repeatModel struct {
	responses []providers.CompletionResponse
	reqs      []providers.CompletionRequest
}

func (m *repeatModel) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	req.Messages = slices.Clone(req.Messages)
	m.reqs = append(m.reqs, req)
	return m.responses[min(len(m.reqs), len(m.responses))-1], nil
}

func logsCall() providers.CompletionResponse {
	return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "q", Name: "query_logs", Args: `{}`}}}
}

func investigateWith(t *testing.T, li *LoopInvestigator) providers.Investigation {
	t.Helper()
	li.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	var got []providers.Investigation
	li.OnComplete = func(inv providers.Investigation) { got = append(got, inv) }
	if err := li.Investigate(context.Background(), Request{Title: "x"}); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("delivered %d times, want once", len(got))
	}
	return got[0]
}

func lastMessage(r providers.CompletionRequest) providers.Message {
	return r.Messages[len(r.Messages)-1]
}

func TestLastStepKeepsTheTools(t *testing.T) {
	calls := 0
	m := &repeatModel{responses: []providers.CompletionResponse{logsCall(), logsCall(),
		{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: askFindings}}}}}
	got := investigateWith(t, &LoopInvestigator{Model: m, Tools: []Tool{spyTool{"query_logs", &calls}}, MaxSteps: 3})
	if len(got.RootCauses) != 1 || len(m.reqs) != 3 {
		t.Fatalf("requests=%d findings=%+v", len(m.reqs), got)
	}
	first, last := m.reqs[0], m.reqs[2]
	if !reflect.DeepEqual(first.Tools, last.Tools) || first.System != last.System {
		t.Fatal("the last request must offer the same tools and system prompt as the first")
	}
	if msg := lastMessage(last); msg.Role != "user" || !strings.Contains(msg.Content, "submit_findings") ||
		!strings.Contains(msg.Content, "same JSON object") {
		t.Fatalf("the last request must end with the message that asks for findings: %+v", msg)
	}
	// Only appended to: a changed history loses the newest models' thinking blocks.
	if !reflect.DeepEqual(last.Messages[:len(m.reqs[1].Messages)], m.reqs[1].Messages) {
		t.Fatal("history was rewritten")
	}
}

func TestNoToolRunsAfterTheLastStep(t *testing.T) {
	calls := 0
	m := &repeatModel{responses: []providers.CompletionResponse{logsCall()}}
	got := investigateWith(t, &LoopInvestigator{Model: m, Tools: []Tool{spyTool{"query_logs", &calls}}, MaxSteps: 1})
	if calls != 0 {
		t.Fatalf("query_logs ran %d times after the findings were asked for", calls)
	}
	if len(m.reqs) != 2 {
		t.Fatalf("requests = %d, want the question and one repeat", len(m.reqs))
	}
	notRun := m.reqs[1].Messages[len(m.reqs[1].Messages)-2]
	if notRun.Role != "tool" || notRun.ToolCallID != "q" || !strings.Contains(notRun.Content, "not run: submit your findings") {
		t.Fatalf("the call must be answered as not run: %+v", notRun)
	}
	if got.Verdict != providers.VerdictInconclusive || len(got.RootCauses) != 0 {
		t.Fatalf("want an inconclusive result, got %+v", got)
	}
}

// The call beside the findings is not run either, whichever way the findings come.
func TestNoToolRunsBesideTheLastFindings(t *testing.T) {
	query := logsCall().ToolCalls[0]
	for name, reply := range map[string]providers.CompletionResponse{
		"tool": {ToolCalls: []providers.ToolCall{query, {ID: "f", Name: submitFindingsName, Args: askFindings}}},
		"json": {ToolCalls: []providers.ToolCall{query}, Text: askFindings},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			m := &repeatModel{responses: []providers.CompletionResponse{reply}}
			got := investigateWith(t, &LoopInvestigator{Model: m, Tools: []Tool{spyTool{"query_logs", &calls}}, MaxSteps: 1})
			if calls != 0 || len(m.reqs) != 1 || len(got.RootCauses) != 1 {
				t.Fatalf("query_logs ran %d times, %d requests, %d causes; want 0, 1 and 1", calls, len(m.reqs), len(got.RootCauses))
			}
		})
	}
}

func TestLimitPassedByOneRequestAtMost(t *testing.T) {
	for name, reply := range map[string]providers.CompletionResponse{
		"another tool": logsCall(),
		"prose":        {Text: "still thinking"},
		"cut off":      {Text: "still", Truncated: true},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			m := &repeatModel{responses: []providers.CompletionResponse{reply}}
			got := investigateWith(t, &LoopInvestigator{Model: m, Tools: []Tool{spyTool{"query_logs", &calls}},
				MaxSteps: 10, MaxTokensPerInvestigation: 100})
			// The first request is already over the limit, so it is the one that asks.
			if len(m.reqs) != 2 {
				t.Fatalf("requests = %d, want the question and at most one more", len(m.reqs))
			}
			if !strings.Contains(m.reqs[0].Messages[len(m.reqs[0].Messages)-1].Content, "token budget") {
				t.Fatal("the first request must ask for findings")
			}
			if calls != 0 || got.Verdict != providers.VerdictInconclusive || got.Usage.ModelCalls != 2 {
				t.Fatalf("tool ran %d times, %d calls counted, result %+v", calls, got.Usage.ModelCalls, got)
			}
		})
	}
}

func TestFindingsAsJSON(t *testing.T) {
	for name, steps := range map[string]int{"first step": 10, "last step": 1} {
		t.Run(name, func(t *testing.T) {
			m := &repeatModel{responses: []providers.CompletionResponse{{Text: "Done.\n```json\n" + askFindings + "\n```"}}}
			got := investigateWith(t, &LoopInvestigator{Model: m, MaxSteps: steps})
			if len(m.reqs) != 1 || len(got.RootCauses) != 1 || got.RootCauses[0].Summary != "oom" ||
				got.Verdict != providers.VerdictActionSuggested {
				t.Fatalf("requests=%d findings=%+v", len(m.reqs), got)
			}
		})
	}
}

func TestEmptyTurnKeepsGoing(t *testing.T) {
	for name, empty := range map[string]providers.CompletionResponse{
		"empty": {}, "blank and cut off": {Text: " \n", Truncated: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &repeatModel{responses: []providers.CompletionResponse{empty,
				{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: askFindings}}}}}
			got := investigateWith(t, &LoopInvestigator{Model: m, MaxSteps: 5})
			if len(got.RootCauses) != 1 {
				t.Fatalf("want the findings delivered, got %+v", got)
			}
			for i, msg := range m.reqs[1].Messages {
				if strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0 {
					t.Fatalf("message %d is empty: %+v", i, msg)
				}
				if i > 0 && msg.Role == "user" && m.reqs[1].Messages[i-1].Role == "user" {
					t.Fatal("two user turns in a row")
				}
			}
		})
	}
}

func TestPanickingToolIsAnError(t *testing.T) {
	m := &repeatModel{responses: []providers.CompletionResponse{logsCall(),
		{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: askFindings}}}}}
	got := investigateWith(t, &LoopInvestigator{Model: m, Tools: []Tool{panicTool{}}, MaxSteps: 5})
	result := lastMessage(m.reqs[1])
	if result.Role != "tool" || !strings.Contains(result.Content, "error: tool panicked: index out of range") {
		t.Fatalf("want an error result, got %+v", result)
	}
	if len(got.RootCauses) != 1 {
		t.Fatalf("the investigation must end normally, got %+v", got)
	}
}

func TestConfidenceAboveOne(t *testing.T) {
	inv, err := parseFindings(`{"confidence":85,"root_causes":[{"summary":"x","confidence":85}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Confidence != 0 || inv.RootCauses[0].Confidence != 0 {
		t.Fatalf("85 must be invalid, got %v / %v", inv.Confidence, inv.RootCauses[0].Confidence)
	}
	if got := clamp01(math.Inf(1)); got != 0 {
		t.Fatalf("+Inf = %v", got)
	}
	// A reviewer's 85 must neither raise nor erase the score.
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	out := applyVerdicts(li, Request{}, providers.Investigation{Confidence: 0.6,
		RootCauses: []providers.Hypothesis{{Summary: "x", Confidence: 0.6}}},
		[]verdict{{Index: 0, Verdict: "keep", Confidence: 85}}, false, reviewContext{})
	if out.Confidence != 0.6 {
		t.Fatalf("overall = %v, want 0.6", out.Confidence)
	}
	fake := &countingReranker{resp: rerankResp(`{"match":true,"entry_id":"web.md","confidence":85}`)}
	r := rerankRecall(fake, []catalog.ScoredEntry{webHit("web.md", 0.9)})
	if e, _ := r.lookup(context.Background(), okReq()); e != nil {
		t.Fatal("a match with confidence 85 must not fire")
	}
}

func TestReviewWithoutForcing(t *testing.T) {
	const verdicts = `{"verdicts":[{"index":0,"verdict":"downgrade","confidence":0.2,"failure_seen":true,"link_seen":false}]}`
	review := func(reply providers.CompletionResponse) providers.Investigation {
		m := &repeatModel{responses: []providers.CompletionResponse{
			{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: askFindings}}}, reply}}
		got := investigateWith(t, &LoopInvestigator{Model: m, Verify: true})
		got.Usage, got.InvestigationStartedAt = providers.UsageTotals{}, got.InvestigationStartedAt.Truncate(0)
		return got
	}
	byTool := review(providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "v", Name: submitVerdictsName, Args: verdicts}}})
	byText := review(providers.CompletionResponse{Text: verdicts})
	byTool.InvestigationStartedAt = byText.InvestigationStartedAt
	if !byText.Reviewed || byText.Confidence != 0.2 || !reflect.DeepEqual(byTool, byText) {
		t.Fatalf("a review in JSON text must count like a tool call:\ntool %+v\ntext %+v", byTool, byText)
	}
}

// A review makes two requests at most, whether its own retry or the second ask spends them.
func TestReviewMakesTwoRequestsAtMost(t *testing.T) {
	prose := providers.CompletionResponse{Text: "looks fine"}
	badIndex := providers.CompletionResponse{ToolCalls: []providers.ToolCall{{Name: submitVerdictsName, Args: `{"verdicts":[{"index":7}]}`}}}
	for name, replies := range map[string][]providers.CompletionResponse{
		"prose":                {prose},
		"refused":              {{StopReason: "refusal"}},
		"bad index":            {badIndex},
		"bad index then prose": {badIndex, prose},
	} {
		t.Run(name, func(t *testing.T) {
			m := &repeatModel{responses: replies}
			li := &LoopInvestigator{Model: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			var totals providers.UsageTotals
			out, verified := li.verifyFindings(context.Background(), Request{},
				providers.Investigation{RootCauses: []providers.Hypothesis{{Summary: "x"}}}, nil, &totals, reviewContext{})
			if verified || !out.RootCauses[0].Unreviewed || len(m.reqs) != 2 || totals.ModelCalls != 2 {
				t.Fatalf("verified=%v requests=%d counted=%d", verified, len(m.reqs), totals.ModelCalls)
			}
			m.reqs = nil
			_, _ = li.verifyFindings(context.Background(), Request{},
				providers.Investigation{RootCauses: []providers.Hypothesis{{Summary: "x"}}}, nil, nil,
				reviewContext{afford: func(int) bool { return false }})
			if len(m.reqs) != 1 {
				t.Fatalf("over the limit: requests = %d, want 1", len(m.reqs))
			}
		})
	}
}

func TestKnownAnswerWithoutForcing(t *testing.T) {
	const match = `{"match":true,"entry_id":"web.md","confidence":0.85}`
	for name, reply := range map[string]providers.CompletionResponse{"tool": rerankResp(match), "text": {Text: match}} {
		t.Run(name, func(t *testing.T) {
			fake := &countingReranker{resp: reply}
			e, conf := rerankRecall(fake, []catalog.ScoredEntry{webHit("web.md", 0.6)}).lookup(context.Background(), okReq())
			if e == nil || e.Path != "web.md" || conf != 0.85 || fake.calls != 1 {
				t.Fatalf("entry=%+v conf=%v calls=%d", e, conf, fake.calls)
			}
		})
	}
}

func TestFindingsAnswerIsCounted(t *testing.T) {
	call := providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: askFindings}}}
	for result, replies := range map[string][]providers.CompletionResponse{
		"tool":       {call},
		"json":       {{Text: askFindings}},
		"second_ask": {{Text: "hm"}, call},
		"none":       {{Text: "hm"}},
	} {
		t.Run(result, func(t *testing.T) {
			t.Cleanup(func() { otel.SetMeterProvider(noop.NewMeterProvider()) })
			h, shutdown, err := telemetry.Setup(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = shutdown(context.Background()) })
			investigateWith(t, &LoopInvestigator{Model: &repeatModel{responses: replies}, MaxSteps: 1, Metrics: telemetry.NewMetrics()})
			body := scrapeMetrics(t, h)
			counted := false
			for _, line := range strings.Split(body, "\n") {
				counted = counted || strings.HasPrefix(line, "runlore_model_answers_total{") &&
					strings.Contains(line, `call="findings"`) && strings.Contains(line, `result="`+result+`"`)
			}
			if !counted {
				t.Fatalf("no %q answer counted:\n%s", result, body)
			}
		})
	}
}

// A small local model called submit_findings with another tool's arguments. That is an
// error it can read and correct, not a finished investigation with nothing in it.
func TestSubmissionWithoutFindingsGoesOn(t *testing.T) {
	submit := func(args string) providers.CompletionResponse {
		return providers.CompletionResponse{ToolCalls: []providers.ToolCall{{ID: "f", Name: submitFindingsName, Args: args}}}
	}
	for _, args := range []string{`{"namespace":"flux-system","pod_name":"source-controller-0"}`, `{}`, `null`} {
		m := &repeatModel{responses: []providers.CompletionResponse{submit(args), submit(askFindings)}}
		got := investigateWith(t, &LoopInvestigator{Model: m, MaxSteps: 5})
		if len(m.reqs) != 2 || len(got.RootCauses) != 1 {
			t.Fatalf("%s: %d requests and %d causes, want 2 and 1", args, len(m.reqs), len(got.RootCauses))
		}
		if last := lastMessage(m.reqs[1]); last.Role != "tool" || !strings.Contains(last.Content, "root_causes") {
			t.Errorf("%s: the reply must say what is missing: %+v", args, last)
		}
	}
	// A thin answer is still an answer.
	for _, args := range []string{`{"verdict":"no_action"}`, `{"data_gaps":["no logs"]}`, `{"unresolved":["who?"]}`, `{"root_causes":[]}`} {
		m := &repeatModel{responses: []providers.CompletionResponse{submit(args)}}
		investigateWith(t, &LoopInvestigator{Model: m, MaxSteps: 5})
		if len(m.reqs) != 1 {
			t.Errorf("%s: %d requests, want it delivered at once", args, len(m.reqs))
		}
	}
}
