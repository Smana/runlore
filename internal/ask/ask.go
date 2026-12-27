// SPDX-License-Identifier: Apache-2.0

// Package ask gets a structured answer from a model through one tool, without
// forcing the tool: current Claude models reject a forced choice, and some
// OpenAI-compatible servers hang on it. The same object written as JSON text is
// accepted, and a model that gives neither is asked once more.
package ask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

// Results counted on runlore_model_answers_total.
const (
	ResultTool      = "tool"       // a call to the tool
	ResultJSON      = "json"       // the object written as text
	ResultSecondAsk = "second_ask" // either one, after asking again
	ResultNone      = "none"       // no answer
)

// NoReply stands for an empty reply in a history. An empty turn is skipped by the
// clients, which would leave two user turns in a row.
const NoReply = "(no reply)"

// Request is one question that a model answers through one tool.
type Request struct {
	Call     string // names the caller in the metric, such as "review"
	System   string
	Messages []providers.Message
	Tool     providers.ToolSpec // the only tool offered; its schema's "required" keys define an answer
	// Again reports whether a second request may be paid for. Nil means yes.
	Again func(estimatedTokens int) bool
	// Each, when set, is called after every request and before Again, so that a
	// caller's totals already hold the first request when its limit is consulted.
	Each    func(Exchange)
	Metrics *telemetry.Metrics // optional
}

// Exchange is one request made by Ask and what came back.
type Exchange struct {
	Request  providers.CompletionRequest
	Response providers.CompletionResponse
	Err      error
	Started  time.Time
}

// Answer is what the model replied.
type Answer struct {
	Args     string                       // the JSON object; "" when there was no answer
	Response providers.CompletionResponse // the last reply, with the usage of every request made
	Requests int
}

// ErrNoAnswer means that the model replied, twice when allowed, without an answer.
var ErrNoAnswer = errors.New("the model gave no structured answer")

// First returns the first request Ask sends for r, for a caller that has to size it
// before paying for it.
func First(r Request) providers.CompletionRequest {
	msgs := slices.Clone(r.Messages)
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		msgs[n-1].Content = strings.TrimRight(msgs[n-1].Content, "\n") + "\n\n" + instruction(r.Tool.Name)
	} else {
		msgs = append(msgs, providers.Message{Role: "user", Content: instruction(r.Tool.Name)})
	}
	return providers.CompletionRequest{System: r.System, Messages: msgs, Tools: []providers.ToolSpec{r.Tool}}
}

func instruction(tool string) string {
	return "Call " + tool + " once. If you cannot call tools, reply with only the same JSON object."
}

// Ask asks for an answer without forcing the tool. A refusal, a cut-off reply and a
// failed request are returned at once: the caller decides what they mean.
func Ask(ctx context.Context, m providers.ModelProvider, r Request) (Answer, error) {
	req := First(r)
	var ans Answer
	var spent providers.Usage
	var attempts int
	count := func(result string) { r.Metrics.RecordModelAnswer(ctx, r.Call, result) }
	for {
		started := time.Now()
		resp, err := m.Complete(ctx, req)
		ans.Requests++
		if r.Each != nil {
			r.Each(Exchange{Request: req, Response: resp, Err: err, Started: started})
		}
		spent = sum(spent, resp.Usage)
		attempts += max(resp.Attempts, providers.AttemptsOf(err), 1)
		ans.Response = resp
		ans.Response.Usage, ans.Response.Attempts = spent, attempts
		switch {
		case err != nil:
			// A first request that failed is a model error, not a missing answer.
			if ans.Requests > 1 {
				count(ResultNone)
			}
			return ans, fmt.Errorf("ask %s: %w", r.Call, err)
		case resp.Refused():
			count(ResultNone)
			return ans, fmt.Errorf("%w: refused (%s)", ErrNoAnswer, resp.StopReason)
		case resp.Truncated:
			count(ResultNone)
			return ans, fmt.Errorf("%w: the reply was cut off", ErrNoAnswer)
		}
		if args, how, ok := read(resp, r.Tool); ok {
			if ans.Requests > 1 {
				how = ResultSecondAsk
			}
			count(how)
			ans.Args = args
			return ans, nil
		}
		if ans.Requests > 1 || ctx.Err() != nil {
			break
		}
		next := again(req, resp, r.Tool.Name)
		if r.Again != nil && !r.Again(providers.EstimateTokens(next.System, next.Messages, next.Tools)) {
			break
		}
		req = next
	}
	count(ResultNone)
	return ans, ErrNoAnswer
}

// again adds the first reply and a reminder to the request. The reply goes back as
// plain text: a tool call would need a result, its arguments may not be valid JSON,
// and thinking blocks may be left out of an earlier turn.
func again(req providers.CompletionRequest, resp providers.CompletionResponse, tool string) providers.CompletionRequest {
	reply := []string{strings.TrimSpace(resp.Text)}
	for _, tc := range resp.ToolCalls {
		reply = append(reply, "(called "+tc.Name+" with "+tc.Args+")")
	}
	text := strings.TrimSpace(strings.Join(reply, "\n"))
	if text == "" {
		text = NoReply
	}
	req.Messages = append(slices.Clone(req.Messages),
		providers.Message{Role: "assistant", Content: text},
		providers.Message{Role: "user", Content: "That was not an answer. " + instruction(tool)})
	return req
}

// read returns the answer in resp. A call to the tool with unreadable arguments is
// no answer, whatever the text beside it says.
func read(resp providers.CompletionResponse, tool providers.ToolSpec) (args, how string, ok bool) {
	for _, tc := range resp.ToolCalls {
		if tc.Name == tool.Name {
			args, ok = arguments(tc.Args)
			return args, ResultTool, ok
		}
	}
	args, ok = FromText(resp.Text, tool.Schema)
	return args, ResultJSON, ok
}

// arguments normalizes a tool call's arguments. Some OpenAI-compatible servers
// wrap them in a code fence or encode them twice.
func arguments(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if rest, fenced := strings.CutPrefix(s, "```"); fenced {
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(rest, "json"), "```"))
	}
	var inner string
	if strings.HasPrefix(s, `"`) && json.Unmarshal([]byte(s), &inner) == nil {
		s = strings.TrimSpace(inner)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &obj) != nil || obj == nil {
		return "", false
	}
	return s, true
}

// FromText returns the JSON object in text that has every required key of schema. ok is
// false when there is none, or more than one.
func FromText(text, schema string) (object string, ok bool) {
	var shape struct {
		Required []string `json:"required"`
	}
	if json.Unmarshal([]byte(schema), &shape) != nil {
		return "", false
	}
	var found []string
	for i := 0; i < len(text); {
		c := text[i]
		if c != '{' && c != '[' {
			i++
			continue
		}
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			// Broken JSON is refused as a whole: an object inside it is a fragment,
			// not the answer. Other braces are prose.
			if looksLikeJSON(text[i:]) {
				return "", false
			}
			i++
			continue
		}
		if c == '{' {
			found = append(found, string(raw))
		}
		i += int(dec.InputOffset())
	}
	if len(found) != 1 {
		return "", false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(found[0]), &obj) != nil {
		return "", false
	}
	for _, key := range shape.Required {
		if _, present := obj[key]; !present {
			return "", false
		}
	}
	return found[0], true
}

// looksLikeJSON reports whether s, which starts with a brace or a bracket, opens
// the way a JSON object or array of them does.
func looksLikeJSON(s string) bool {
	rest := strings.TrimLeft(s[1:], " \t\r\n")
	if rest == "" {
		return false
	}
	if s[0] == '{' {
		return rest[0] == '"'
	}
	return rest[0] == '"' || rest[0] == '{' || rest[0] == '['
}

func sum(a, b providers.Usage) providers.Usage {
	return providers.Usage{
		InputTokens:       a.InputTokens + b.InputTokens,
		OutputTokens:      a.OutputTokens + b.OutputTokens,
		CachedInputTokens: a.CachedInputTokens + b.CachedInputTokens,
		CacheWriteTokens:  a.CacheWriteTokens + b.CacheWriteTokens,
	}
}
