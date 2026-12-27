// SPDX-License-Identifier: Apache-2.0

// Package openai implements providers.ModelProvider against an OpenAI-compatible
// /chat/completions endpoint (OpenAI, in-cluster vLLM, Ollama, OpenRouter).
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Smana/runlore/internal/httpx"
	"github.com/Smana/runlore/internal/model/clientcore"
	"github.com/Smana/runlore/internal/providers"
)

// Client is an OpenAI-compatible model provider.
type Client struct {
	clientcore.Base
	effort string
	// NoStreamOptions leaves stream_options out, for a server that refuses unknown
	// fields and reports usage without being asked.
	NoStreamOptions bool
}

// New builds a client. apiKey may be empty (keyless vLLM/Ollama). maxTokens caps
// output tokens per request; <= 0 falls back to clientcore.DefaultMaxTokens.
// effort opts into deeper reasoning (reasoning_effort: minimal|low|medium|high,
// validated in config); empty omits the field entirely.
func New(baseURL, model, apiKey string, maxTokens int, effort string) *Client {
	return &Client{
		// No public default base URL: an OpenAI-compatible endpoint is always
		// operator-configured, so an empty baseURL stays empty.
		Base:   clientcore.NewBase(baseURL, "", model, apiKey, maxTokens),
		effort: effort,
	}
}

var _ providers.ModelProvider = (*Client)(nil)

type chatRequest struct {
	Model     string     `json:"model"`
	Messages  []any      `json:"messages"` // chatMessage | toolMessage
	Tools     []chatTool `json:"tools,omitempty"`
	MaxTokens int        `json:"max_tokens,omitempty"`
	// MaxCompletionTokens replaces MaxTokens on OpenAI's own API, which deprecates
	// max_tokens and whose reasoning models reject it.
	MaxCompletionTokens int  `json:"max_completion_tokens,omitempty"`
	Stream              bool `json:"stream"`
	// ToolChoice forces the model to call one named function this turn
	// ({"type":"function","function":{"name":...}}). Omitted (nil) = auto.
	ToolChoice *toolChoice `json:"tool_choice,omitempty"`
	// ReasoningEffort opts into deeper reasoning on models that support it
	// (minimal|low|medium|high). Empty = omitted; a model that rejects the knob
	// returns a 400, which Complete classifies permanent.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// StreamOptions asks the server to emit a trailing usage-only chunk on a streamed
	// response (omitted otherwise, since a non-streaming request rejects it).
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

// toolChoice is the forced-function form of the chat-completions tool_choice.
type toolChoice struct {
	Type     string             `json:"type"` // "function"
	Function toolChoiceFunction `json:"function"`
}

type toolChoiceFunction struct {
	Name string `json:"name"`
}

// streamOptions toggles streaming extras; include_usage adds a final chunk whose
// choices array is empty and whose usage block carries the per-request token counts.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// toolMessage is the tool-role result. Its content has no omitempty: the OpenAI
// chat-completions schema (and strict OpenAI-compatible servers — vLLM, Ollama)
// require a "content" field on a tool message, so an empty tool result must still
// serialize "content":"" rather than be elided.
type toolMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// chatChunk is one parsed chat/completions SSE event (the `data:` JSON payload). The
// stream interleaves: content/tool_call delta chunks (choices[0].delta), a final
// finish_reason chunk (choices[0].finish_reason), and — with stream_options.
// include_usage — a trailing usage-only chunk (empty choices, populated usage),
// followed by a literal `[DONE]` sentinel. Only the accumulated fields are decoded.
type chatChunk struct {
	Choices []chunkChoice `json:"choices"`
	// Error is how a server reports a failure once the stream has started: an object,
	// or a bare string on some servers.
	Error json.RawMessage `json:"error"`
	// Usage is the per-request token count, present only on the trailing usage chunk;
	// a pointer so an absent block parses to nil (unknown) rather than a misleading {0,0}.
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

type chunkChoice struct {
	Delta chunkDelta `json:"delta"`
	// FinishReason is the choice-termination reason, non-empty only on the final
	// content chunk; "length" marks an output cut off at the token ceiling.
	FinishReason string `json:"finish_reason"`
}

type chunkDelta struct {
	Content   contentText     `json:"content"`
	ToolCalls []chunkToolCall `json:"tool_calls"`
}

// contentText is a delta's visible text. Mistral's reasoning models send a list of
// typed parts while they think, and a plain string afterwards; only text parts count.
type contentText string

// UnmarshalJSON accepts a string, null or a list of parts.
func (c *contentText) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '[' {
		return json.Unmarshal(b, (*string)(c))
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(b, &parts); err != nil {
		return err
	}
	for _, p := range parts {
		if p.Type == "text" {
			*c += contentText(p.Text)
		}
	}
	return nil
}

// chunkToolCall is one tool-call fragment. Fragments are keyed by Index: the first
// fragment for an index carries ID and Function.Name, later fragments carry
// Function.Arguments string fragments that concatenate into the full JSON args.
type chunkToolCall struct {
	Index    int               `json:"index"`
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Function chunkFunctionCall `json:"function"`
}

type chunkFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Complete sends a streaming chat completion with tools and accumulates the full SSE
// response into a single CompletionResponse. Streaming is internal — callers see the
// same one-shot interface; consuming the stream avoids the flat request deadline
// truncating a long completion and lets per-index argument fragments reassemble each
// tool call's JSON args incrementally.
func (c *Client) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	msgs := make([]any, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, chatMessage{Role: "system", Content: req.System})
	}
	for _, m := range req.Messages {
		if m.Role == "tool" {
			// Tool results use a shape that always emits "content" (see toolMessage).
			msgs = append(msgs, toolMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID})
			continue
		}
		// A message with neither text nor a tool call is rejected: skip it.
		if m.Content == "" && len(m.ToolCalls) == 0 {
			continue
		}
		cm := chatMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			cm.ToolCalls = append(cm.ToolCalls, chatToolCall{
				ID: tc.ID, Type: "function",
				Function: chatFunctionCall{Name: tc.Name, Arguments: tc.Args},
			})
		}
		msgs = append(msgs, cm)
	}
	tools := make([]chatTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, chatTool{Type: "function", Function: chatFunction{
			Name: t.Name, Description: t.Description, Parameters: json.RawMessage(t.Schema),
		}})
	}

	creq := chatRequest{
		Model:           c.Model,
		Messages:        msgs,
		Tools:           tools,
		Stream:          true,
		ReasoningEffort: c.effort,
	}
	if isOpenAI(c.BaseURL) {
		creq.MaxCompletionTokens = c.MaxTokens
	} else {
		creq.MaxTokens = c.MaxTokens
	}
	if !c.NoStreamOptions {
		creq.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if req.ToolChoice != "" {
		creq.ToolChoice = &toolChoice{Type: "function", Function: toolChoiceFunction{Name: req.ToolChoice}}
	}
	return c.Stream(ctx, clientcore.Request{
		Op:   "chat",
		URL:  c.BaseURL + "/chat/completions",
		Body: creq,
		SetHeaders: func(r *http.Request) {
			r.Header.Set("Content-Type", "application/json")
			if c.APIKey != "" {
				r.Header.Set("Authorization", "Bearer "+c.APIKey)
			}
		},
		ErrorDetail: openaiErrorDetail,
	}, accumulate)
}

// isOpenAI reports whether baseURL is OpenAI's own API, a regional host included.
func isOpenAI(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "api.openai.com" || strings.HasSuffix(host, ".api.openai.com")
}

// streamError turns the error a chunk carries into an error, or nil when it has none.
func streamError(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		_ = json.Unmarshal(raw, &e.Message)
	}
	return fmt.Errorf("server reported an error in the stream%s", clientcore.Detail(e.Type, e.Message))
}

// openaiErrorDetail extracts a sanitized ": type: message" suffix from an
// OpenAI-compatible error response body ({"error":{"message","type","code"}}), or
// "" if the body can't be parsed as one. Only the structured error.type /
// error.message fields are surfaced (never the raw bytes); sanitization and
// truncation live in clientcore.Detail.
func openaiErrorDetail(body []byte) string {
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil || (e.Error.Type == "" && e.Error.Message == "") {
		return ""
	}
	return clientcore.Detail(e.Error.Type, e.Error.Message)
}

// accumulate consumes an OpenAI chat/completions SSE stream and folds it into one
// CompletionResponse: content deltas concatenate into Text, tool-call fragments per
// choice index reassemble each tool call's JSON args (first fragment carries id/name,
// later carry arguments fragments), the choice finish_reason maps to StopReason (and
// Truncated when "length"), and the trailing usage-only chunk fills Usage. A read
// error, or a stream that ends with no finish_reason and no [DONE] (a mid-stream
// drop), is an error rather than a silently-truncated success.
//
// Every error return carries out.CostOnly() rather than a zero response: once
// the usage chunk has been folded, the tokens the provider generated and billed
// are known even if the stream then dies, garbles, or never terminates. Zero
// until then, which is the honest answer. See providers.CompletionResponse.
func accumulate(r io.Reader) (providers.CompletionResponse, error) {
	var out providers.CompletionResponse
	type toolAcc struct {
		id, name string
		args     strings.Builder
	}
	toolByIndex := map[int]*toolAcc{}
	var order []int // tool-call indices, in first-seen order
	done := false   // saw the finish_reason and/or the [DONE] terminator

	for payload, err := range httpx.SSEData(r) {
		if err != nil {
			return out.CostOnly(), fmt.Errorf("read stream: %w", err)
		}
		if string(bytes.TrimSpace(payload)) == "[DONE]" {
			done = true
			break
		}
		var ck chatChunk
		if err := json.Unmarshal(payload, &ck); err != nil {
			return out.CostOnly(), fmt.Errorf("decode sse event: %w", err)
		}
		if ck.Usage != nil {
			u := providers.Usage{InputTokens: ck.Usage.PromptTokens, OutputTokens: ck.Usage.CompletionTokens}
			if ck.Usage.PromptTokensDetails != nil {
				u.CachedInputTokens = ck.Usage.PromptTokensDetails.CachedTokens
			}
			out.Usage = u
		}
		// After the usage, so that a failed call is still billed.
		if err := streamError(ck.Error); err != nil {
			return out.CostOnly(), err
		}
		if len(ck.Choices) == 0 {
			continue // usage-only (or empty) chunk: no delta to fold
		}
		choice := ck.Choices[0]
		out.Text += string(choice.Delta.Content)
		for _, tc := range choice.Delta.ToolCalls {
			acc := toolByIndex[tc.Index]
			if acc == nil {
				acc = &toolAcc{}
				toolByIndex[tc.Index] = acc
				order = append(order, tc.Index)
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function.Name != "" {
				acc.name = tc.Function.Name
			}
			acc.args.WriteString(tc.Function.Arguments)
		}
		if choice.FinishReason != "" {
			if choice.FinishReason == "error" {
				return out.CostOnly(), fmt.Errorf("the server ended the reply with an error")
			}
			out.StopReason = choice.FinishReason
			out.Truncated = choice.FinishReason == "length"
			done = true
		}
	}
	if !done {
		return out.CostOnly(), fmt.Errorf("stream ended before finish_reason or [DONE] (truncated upstream)")
	}
	// [DONE] with no end reason and nothing else is a failure that was not reported.
	if out.StopReason == "" && out.Text == "" && len(order) == 0 {
		return out.CostOnly(), fmt.Errorf("stream ended with no reply and no finish_reason")
	}
	for _, idx := range order {
		acc := toolByIndex[idx]
		out.ToolCalls = append(out.ToolCalls, providers.ToolCall{ID: acc.id, Name: acc.name, Args: acc.args.String()})
	}
	return out, nil
}
