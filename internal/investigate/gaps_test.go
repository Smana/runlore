// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

// funcTool is a Tool whose Call is the test's own function.
type funcTool struct {
	name string
	call func(context.Context, string) (string, error)
}

func (f funcTool) Name() string        { return f.name }
func (f funcTool) Description() string { return "" }
func (f funcTool) Schema() string      { return `{"type":"object"}` }
func (f funcTool) Call(ctx context.Context, args string) (string, error) {
	return f.call(ctx, args)
}

func failing(name, msg string) funcTool {
	return funcTool{name: name, call: func(context.Context, string) (string, error) { return "", errors.New(msg) }}
}

func call(name, args string) providers.ToolCall {
	return providers.ToolCall{ID: name + args, Name: name, Args: args}
}

// investigateGaps runs the loop over the given turns, then a submit_findings turn,
// and returns the delivered finding.
func investigateGaps(t *testing.T, li *LoopInvestigator, turns ...[]providers.ToolCall) providers.Investigation {
	t.Helper()
	model := &scriptModel{}
	for _, calls := range turns {
		model.responses = append(model.responses, providers.CompletionResponse{ToolCalls: calls})
	}
	model.responses = append(model.responses, providers.CompletionResponse{ToolCalls: []providers.ToolCall{
		call(submitFindingsName, `{"confidence":0.7,"root_causes":[{"summary":"done"}]}`)}})
	var got *providers.Investigation
	li.Model = model
	li.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	li.OnComplete = func(inv providers.Investigation) { got = &inv }
	if err := li.Investigate(context.Background(), Request{Title: "gaps"}); err != nil {
		t.Fatalf("Investigate: %v", err)
	}
	if got == nil {
		t.Fatal("nothing delivered")
	}
	return *got
}

func TestGapToolError(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{failing("pod_status", "pods is forbidden")}}
	got := investigateGaps(t, li, []providers.ToolCall{call("pod_status", `{"namespace":"apps","name":"web"}`)})
	want := []string{"pod_status name=web, namespace=apps (pods is forbidden)"}
	if !slices.Equal(got.Unchecked, want) {
		t.Fatalf("Unchecked = %q, want %q", got.Unchecked, want)
	}
}

func TestGapToolTimeout(t *testing.T) {
	li := &LoopInvestigator{
		Tools:       []Tool{&blockingTool{name: "query_logs"}},
		ToolTimeout: 20 * time.Millisecond,
	}
	got := investigateGaps(t, li, []providers.ToolCall{call("query_logs", `{}`)})
	want := []string{"query_logs (timed out after 20ms)"}
	if !slices.Equal(got.Unchecked, want) {
		t.Fatalf("Unchecked = %q, want %q", got.Unchecked, want)
	}
}

func TestGapOutputCut(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{bigTool{size: 500}}, MaxToolOutputBytes: 100}
	got := investigateGaps(t, li, []providers.ToolCall{call("big_tool", `{}`)})
	want := []string{"big_tool (output cut)"}
	if !slices.Equal(got.Unchecked, want) {
		t.Fatalf("Unchecked = %q, want %q", got.Unchecked, want)
	}
}

func TestNoGapOnEmptyResult(t *testing.T) {
	empty := funcTool{name: "kube_events", call: func(context.Context, string) (string, error) { return "no events", nil }}
	got := investigateGaps(t, &LoopInvestigator{Tools: []Tool{empty}},
		[]providers.ToolCall{call("kube_events", `{"namespace":"apps"}`)})
	if len(got.Unchecked) != 0 {
		t.Fatalf("a complete read that found nothing is not a gap, got %q", got.Unchecked)
	}
}

// The tools are the real ones, so a change in how they word a bad argument shows here.
func TestNoGapOnBadArguments(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{
		PodLogsTool{}, ControllerLogsTool{}, AlertRuleTool{}, echoTool{name: "what_changed"},
		failing("mcp_tool", "json: error calling MarshalJSON"),
	}}
	got := investigateGaps(t, li, []providers.ToolCall{
		call("no_such_tool", `{}`),
		call("pod_logs", `{"namespace":`),
		call("pod_logs", `{"namespace":"apps","since_minutes":"ten"}`),
		call("pod_logs", `{}`),
		call("controller_logs", `{}`),
		call("alert_rule", `{}`),
		call("mcp_tool", `not json`),
	})
	if len(got.Unchecked) != 0 {
		t.Fatalf("a wrong argument from the model is not a gap, got %q", got.Unchecked)
	}
}

func TestGapsAreMerged(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{failing("pod_status", "boom")}}
	got := investigateGaps(t, li,
		[]providers.ToolCall{call("pod_status", `{"namespace":"apps","name":"web"}`), call("pod_status", `{"namespace":"apps","name":"web"}`)},
		[]providers.ToolCall{call("pod_status", `{"name":"web","namespace":"apps"}`)})
	if len(got.Unchecked) != 1 {
		t.Fatalf("Unchecked = %q, want one merged gap", got.Unchecked)
	}
}

func TestGapsConcurrent(t *testing.T) {
	names := []string{"d_tool", "b_tool", "a_tool", "c_tool"}
	var first []string
	// Each run makes a different call finish first.
	for run := range len(names) {
		var tools []Tool
		var calls []providers.ToolCall
		for i, n := range names {
			delay := time.Duration((i+run)%len(names)) * 3 * time.Millisecond
			tools = append(tools, funcTool{name: n, call: func(context.Context, string) (string, error) {
				time.Sleep(delay)
				return "", errors.New("boom")
			}})
			calls = append(calls, call(n, `{}`))
		}
		got := investigateGaps(t, &LoopInvestigator{Tools: tools}, calls)
		if len(got.Unchecked) != len(names) {
			t.Fatalf("Unchecked = %q, want %d gaps", got.Unchecked, len(names))
		}
		if first == nil {
			first = got.Unchecked
		} else if !slices.Equal(first, got.Unchecked) {
			t.Fatalf("order depends on which call finished first: %q then %q", first, got.Unchecked)
		}
	}
}

func TestGapsRedacted(t *testing.T) {
	const token = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	li := &LoopInvestigator{Tools: []Tool{failing("source_diff",
		"clone https://git.example.com/x?token="+token+"\nforged line")}}
	got := investigateGaps(t, li, []providers.ToolCall{
		call("source_diff", `{"repo":"`+strings.Repeat("r", 140)+` `+token+`"}`)})
	if len(got.Unchecked) != 1 {
		t.Fatalf("Unchecked = %q, want one gap", got.Unchecked)
	}
	line := got.Unchecked[0]
	if strings.Contains(line, "ghp_") || !strings.Contains(line, "[REDACTED]") {
		t.Fatalf("token not masked: %q", line)
	}
	if strings.ContainsAny(line, "\n\r") {
		t.Fatalf("a gap must stay one line: %q", line)
	}
	if len(line) > 2*maxGapRunes+10 {
		t.Fatalf("gap is not bounded: %d bytes", len(line))
	}
}

// flakyTool fails until ok is true in its arguments' call order.
func flakyTool(results ...error) funcTool {
	var n int
	return funcTool{name: "pod_status", call: func(context.Context, string) (string, error) {
		err := results[n]
		n++
		return "ok", err
	}}
}

func TestGapRemovedByLaterSuccess(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{flakyTool(errors.New("boom"), nil)}}
	got := investigateGaps(t, li,
		[]providers.ToolCall{call("pod_status", `{"namespace":"apps"}`)},
		[]providers.ToolCall{call("pod_status", `{"namespace":"apps"}`)})
	if len(got.Unchecked) != 0 {
		t.Fatalf("a later success of the same call removes its gap, got %q", got.Unchecked)
	}
}

func TestGapKeptWhenAnotherCallSucceeds(t *testing.T) {
	li := &LoopInvestigator{Tools: []Tool{flakyTool(errors.New("boom"), nil)}}
	got := investigateGaps(t, li,
		[]providers.ToolCall{call("pod_status", `{"namespace":"apps"}`)},
		[]providers.ToolCall{call("pod_status", `{"namespace":"web"}`)})
	if len(got.Unchecked) != 1 {
		t.Fatalf("another call's success must not remove the gap, got %q", got.Unchecked)
	}
}

// A tool that succeeds with a hole records it itself; only a later complete read of
// the same call removes it.
func TestGapRecordedByTool(t *testing.T) {
	holes := func(n int) funcTool {
		var i int
		return funcTool{name: "gitops_tree", call: func(ctx context.Context, _ string) (string, error) {
			if i++; i <= n {
				recordGap(ctx, "gitops_tree", "Flux status of apps/web", "access denied")
			}
			return "partial", nil
		}}
	}
	turn := []providers.ToolCall{call("gitops_tree", `{}`)}
	got := investigateGaps(t, &LoopInvestigator{Tools: []Tool{holes(2)}}, turn, turn)
	if want := []string{"Flux status of apps/web (access denied)"}; !slices.Equal(got.Unchecked, want) {
		t.Fatalf("Unchecked = %q, want %q", got.Unchecked, want)
	}
	got = investigateGaps(t, &LoopInvestigator{Tools: []Tool{holes(1)}}, turn, turn)
	if len(got.Unchecked) != 0 {
		t.Fatalf("a later complete read removes the gap, got %q", got.Unchecked)
	}
}

// A call cut off by the investigation's own deadline says nothing about the source.
func TestNoGapOnInvestigationDeadline(t *testing.T) {
	li := &LoopInvestigator{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), ToolTimeout: time.Second}
	tool := &blockingTool{name: "query_logs"}
	ctx, cancel := context.WithTimeout(WithGaps(context.Background()), 20*time.Millisecond)
	defer cancel()
	li.dispatchTools(ctx, map[string]Tool{tool.name: tool}, []providers.ToolCall{call("query_logs", `{}`)})
	if gaps := gapsFrom(ctx); len(gaps) != 0 {
		t.Fatalf("the parent deadline is not a gap, got %+v", gaps)
	}
}

func TestGapRecallConfirm(t *testing.T) {
	li := &LoopInvestigator{MaxToolOutputBytes: 100, Tools: []Tool{
		&fakeConfirmTool{name: "pod_status", err: errors.New("forbidden")},
		&fakeConfirmTool{name: "kube_events", out: strings.Repeat("e", 500)},
	}}
	ctx := WithGaps(context.Background())
	li.confirmRecall(ctx, Request{Workload: providers.Workload{Namespace: "apps"}}, recalledInv())
	var got []string
	for _, g := range gapsFrom(ctx) {
		got = append(got, fmt.Sprintf("%s|%s|%s", g.Tool, g.What, g.Why))
	}
	want := []string{"kube_events|kube_events namespace=apps|output cut", "pod_status|pod_status namespace=apps|forbidden"}
	if !slices.Equal(got, want) {
		t.Fatalf("gaps = %q, want %q", got, want)
	}
}

// The review reads the gaps before the finding is delivered, so they must be masked when
// they are recorded and not only on delivery.
func TestGapMaskedWhenRecorded(t *testing.T) {
	ctx := WithGaps(t.Context())
	const token = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	recordGap(ctx, "source_diff", "history of the repository "+token, "refused for "+token)
	got := gapsFrom(ctx)
	if len(got) != 1 || strings.Contains(got[0].What+got[0].Why, "ghp_") {
		t.Fatalf("gaps = %+v, want one, masked", got)
	}
}
