// SPDX-License-Identifier: Apache-2.0

// Package gemini implements providers.ModelProvider against the Gemini API
// (streamGenerateContent with native function calling). It maps RunLore's engine-
// agnostic exchange (OpenAI-shaped: assistant tool_calls + separate tool messages)
// onto Gemini's contents/parts form: assistant turns become role "model" with
// functionCall parts, and tool results coalesce into one role "user" turn of
// functionResponse parts. Each call/response carries the originating call id, so
// parallel calls to the same function name correlate by id (Gemini's rule for
// parallel calls); when the model returns no id, correlation falls back to name.
//
// Streaming is internal: callers see the same one-shot Complete interface, but the
// request uses :streamGenerateContent?alt=sse and the SSE chunks are accumulated
// into a single CompletionResponse. Consuming the stream avoids a flat request
// deadline truncating a long completion.
package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Smana/runlore/internal/model/clientcore"
	"github.com/Smana/runlore/internal/providers"
)

// DefaultBaseURL is the public Gemini API.
const DefaultBaseURL = "https://generativelanguage.googleapis.com"

// Caching: RunLore relies on Gemini's automatic IMPLICIT prefix caching (enabled on
// Gemini 2.5+). No explicit CachedContent lifecycle is used. This depends on the request
// prefix (system_instruction + tools + earlier contents) being byte-stable and append-only
// across the loop's steps; TestRequestPrefixStable guards that invariant.

// Client is a Gemini (streamGenerateContent) model provider.
type Client struct {
	clientcore.Base
	effort string
}

// New builds a client. baseURL may be empty (defaults to DefaultBaseURL).
// maxTokens caps output tokens per request; <= 0 falls back to
// clientcore.DefaultMaxTokens. effort is the opt-in reasoning level (empty
// omits thinkingConfig, preserving each model's native default).
func New(baseURL, model, apiKey string, maxTokens int, effort string) *Client {
	return &Client{
		Base:   clientcore.NewBase(baseURL, DefaultBaseURL, model, apiKey, maxTokens),
		effort: effort,
	}
}

var _ providers.ModelProvider = (*Client)(nil)

type genRequest struct {
	SystemInstruction *content          `json:"system_instruction,omitempty"`
	Contents          []content         `json:"contents"`
	Tools             []tool            `json:"tools,omitempty"`
	ToolConfig        *toolConfig       `json:"toolConfig,omitempty"`
	GenerationConfig  *generationConfig `json:"generationConfig,omitempty"`
}

// toolConfig carries Gemini's function-calling controls. RunLore only emits it to
// FORCE a tool: mode ANY restricted to a single allowed function name. Omitted
// (nil) = AUTO: the model chooses freely between prose and any declared function.
// It is only ever set on single-shot structured-output requests, so the loop's
// append-only prefix stability (implicit caching) is unaffected.
type toolConfig struct {
	FunctionCallingConfig functionCallingConfig `json:"functionCallingConfig"`
}

type functionCallingConfig struct {
	Mode                 string   `json:"mode"` // "ANY" = the model MUST call a function
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// generationConfig carries per-request decoding controls. MaxOutputTokens caps the
// output tokens; without it Gemini applies the model's (often small) default and a
// long completion is silently cut off (a MAX_TOKENS truncation). ThinkingConfig is
// omitted when effort is unset so each model uses its native default.
type generationConfig struct {
	MaxOutputTokens int             `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text             string            `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
}

const (
	opaqueVersion  = 1
	opaqueProvider = "gemini"
)

// opaqueEnvelope stores the exact Gemini response parts (including opaque
// thoughtSignature fields required by Gemini 3/4) in providers.Message.Opaque.
// Version and provider tags prevent misparsing foreign opaque payloads (such as
// Anthropic's signed thinking-block array).
type opaqueEnvelope struct {
	Version  int    `json:"v"`
	Provider string `json:"provider"`
	Parts    []part `json:"parts"`
}

func decodeOpaqueParts(raw json.RawMessage) ([]part, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var env opaqueEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	if env.Version != opaqueVersion || env.Provider != opaqueProvider || len(env.Parts) == 0 {
		return nil, false
	}
	return env.Parts, true
}

type functionCall struct {
	ID   string          `json:"id,omitempty"` // call id; correlates parallel same-name calls
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type functionResponse struct {
	ID       string          `json:"id,omitempty"` // echoes the originating functionCall id
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type tool struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// genResponse is one GenerateContentResponse — the shape of both a full response and
// each SSE stream chunk (?alt=sse emits one per data: event). Only the fields RunLore
// accumulates are decoded.
type genResponse struct {
	Candidates []struct {
		Content content `json:"content"`
		// FinishReason is the candidate-termination reason; "MAX_TOKENS" marks an output
		// cut off at the token ceiling (a truncated, not complete, answer). Safety stops
		// (SAFETY, PROHIBITED_CONTENT, BLOCKLIST, SPII) surface raw via StopReason, which
		// providers.Refused recognizes. It is empty on intermediate stream chunks.
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	// UsageMetadata carries the per-request token counts; a pointer so an absent block
	// parses to nil (unknown) rather than a misleading {0,0}.
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	// PromptFeedback carries a block reason when the prompt itself was refused; there
	// is then no candidate.
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Complete sends a streaming streamGenerateContent request with tools and accumulates
// the full SSE response into a single CompletionResponse. Streaming is internal —
// callers see the same one-shot interface; consuming the stream avoids the flat
// request deadline truncating a long completion.
func (c *Client) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	genCfg := &generationConfig{MaxOutputTokens: c.MaxTokens}
	if c.effort != "" {
		genCfg.ThinkingConfig = &thinkingConfig{ThinkingLevel: strings.ToUpper(c.effort)}
	}
	greq := genRequest{
		Contents:         toContents(req.Messages),
		GenerationConfig: genCfg,
	}
	if req.System != "" {
		greq.SystemInstruction = &content{Parts: []part{{Text: req.System}}}
	}
	if len(req.Tools) > 0 {
		decls := make([]functionDeclaration, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, functionDeclaration{Name: t.Name, Description: t.Description, Parameters: json.RawMessage(t.Schema)})
		}
		greq.Tools = []tool{{FunctionDeclarations: decls}}
	}
	if req.ToolChoice != "" {
		greq.ToolConfig = &toolConfig{FunctionCallingConfig: functionCallingConfig{
			Mode: "ANY", AllowedFunctionNames: []string{req.ToolChoice},
		}}
	}
	return c.Stream(ctx, clientcore.Request{
		Op: "streamGenerateContent",
		// ?alt=sse switches streamGenerateContent from a JSON array to a Server-Sent
		// Events stream: one GenerateContentResponse per data: event, ending at EOF.
		URL:  fmt.Sprintf("%s/v1beta/models/%s:streamGenerateContent?alt=sse", c.BaseURL, c.Model),
		Body: greq,
		SetHeaders: func(r *http.Request) {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("x-goog-api-key", c.APIKey)
		},
		ErrorDetail: geminiErrorDetail,
	}, accumulate)
}

// geminiErrorDetail extracts a sanitized ": status: message" suffix from a Gemini
// error response body ({"error":{"code","message","status"}}), or "" if the body
// can't be parsed as one. Only the structured error.status / error.message fields
// are surfaced (never the raw bytes); sanitization and truncation live in
// clientcore.Detail.
func geminiErrorDetail(body []byte) string {
	var e struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil || (e.Error.Status == "" && e.Error.Message == "") {
		return ""
	}
	return clientcore.Detail(e.Error.Status, e.Error.Message)
}

// accumulate consumes a Gemini SSE stream and folds it into one CompletionResponse:
// text parts concatenate into Text, functionCall parts become ToolCalls (id-correlated,
// name fallback), usageMetadata is taken last-one-wins, and a candidate finishReason
// maps to StopReason (and Truncated when "MAX_TOKENS"; safety reasons like "SAFETY"
// surface raw so providers.Refused recognizes them). A read error, or a stream that
// ends before any finishReason (a mid-stream drop), is an error.
func accumulate(r io.Reader) (providers.CompletionResponse, error) {
	var out providers.CompletionResponse
	var replayParts []part
	hasSignature := false
	sawFinish := false

	for gr, err := range clientcore.SSEEvents[genResponse](r) {
		if err != nil {
			return out.CostOnly(), fmt.Errorf("read stream: %w", err)
		}
		if gr.Error != nil {
			return out.CostOnly(), fmt.Errorf("gemini error: %s", gr.Error.Message)
		}
		// usageMetadata accumulates across chunks (last non-nil block wins; Gemini
		// resends the running totals, so the final chunk carries the full count).
		// ThoughtsTokenCount bills at the output token rate and is folded into
		// OutputTokens to match Anthropic and OpenAI accounting.
		if gr.UsageMetadata != nil {
			out.Usage = providers.Usage{
				InputTokens:       gr.UsageMetadata.PromptTokenCount,
				OutputTokens:      gr.UsageMetadata.CandidatesTokenCount + gr.UsageMetadata.ThoughtsTokenCount,
				CachedInputTokens: gr.UsageMetadata.CachedContentTokenCount,
			}
		}
		if len(gr.Candidates) == 0 {
			// A blocked prompt is a complete answer, a refusal: retrying it is useless.
			if pf := gr.PromptFeedback; pf != nil && pf.BlockReason != "" {
				sawFinish = true
				out.StopReason = blockedStopReason(pf.BlockReason)
			}
			continue
		}
		cand := gr.Candidates[0]
		if cand.FinishReason != "" {
			sawFinish = true
			out.StopReason = cand.FinishReason
			out.Truncated = cand.FinishReason == "MAX_TOKENS"
		}
		for _, p := range cand.Content.Parts {
			if p.ThoughtSignature != "" {
				hasSignature = true
			}
			switch {
			case p.FunctionCall != nil:
				// Newer Gemini responses carry a call id that correlates parallel calls
				// to the same function; fall back to the name when the id is absent.
				id := p.FunctionCall.ID
				if id == "" {
					id = p.FunctionCall.Name
				}
				args := argString(p.FunctionCall.Args)
				out.ToolCalls = append(out.ToolCalls, providers.ToolCall{
					ID:   id,
					Name: p.FunctionCall.Name,
					Args: args,
				})
				replayParts = append(replayParts, part{
					FunctionCall: &functionCall{
						ID:   wireID(id, p.FunctionCall.Name),
						Name: p.FunctionCall.Name,
						Args: clientcore.RawObject(args),
					},
					ThoughtSignature: p.ThoughtSignature,
				})
			case p.Thought:
				// Never leak thought-summary text into visible output; keep signed
				// thought parts for verbatim replay and drop unsigned ones.
				if p.ThoughtSignature != "" {
					replayParts = append(replayParts, part{
						Text:             p.Text,
						Thought:          true,
						ThoughtSignature: p.ThoughtSignature,
					})
				}
			default:
				if p.Text != "" {
					out.Text += p.Text
				}
				if p.ThoughtSignature != "" {
					replayParts = append(replayParts, part{
						Text:             p.Text,
						ThoughtSignature: p.ThoughtSignature,
					})
				} else if p.Text != "" {
					if n := len(replayParts); n > 0 &&
						replayParts[n-1].FunctionCall == nil &&
						!replayParts[n-1].Thought &&
						replayParts[n-1].ThoughtSignature == "" {
						replayParts[n-1].Text += p.Text
					} else {
						replayParts = append(replayParts, part{Text: p.Text})
					}
				}
			}
		}
	}
	// A stream that ends before any finishReason is a mid-stream drop, not a clean
	// completion — surface it as an error rather than a silently-truncated success.
	if !sawFinish {
		return out.CostOnly(), fmt.Errorf("stream ended before a finishReason (truncated upstream)")
	}
	if hasSignature && len(replayParts) > 0 {
		if b, err := json.Marshal(opaqueEnvelope{
			Version:  opaqueVersion,
			Provider: opaqueProvider,
			Parts:    replayParts,
		}); err == nil {
			out.Opaque = b
		}
	}
	return out, nil
}

// blockedStopReason keeps Gemini's reason when Refused() knows it, so it shows in
// logs; any other block is still a refusal.
func blockedStopReason(reason string) string {
	if (providers.CompletionResponse{StopReason: reason}).Refused() {
		return reason
	}
	return "PROMPT_BLOCKED"
}

// toContents maps engine-agnostic messages to Gemini contents. Assistant turns
// become role "model" (text + functionCall parts); consecutive tool results are
// coalesced into a single role "user" turn of functionResponse parts. Each call/
// response carries the originating call id so parallel calls to the SAME function
// name correlate correctly; the name resolves from the id and is kept as a label.
//
// A call id equal to its function name is a fallback (older Gemini API responses
// without a real id): that id is not emitted on the wire, preserving name-only
// behavior for single calls and matching what the model itself sent.
func toContents(in []providers.Message) []content {
	idToName := map[string]string{}
	for _, m := range in {
		for _, tc := range m.ToolCalls {
			idToName[tc.ID] = tc.Name
		}
		if len(m.ToolCalls) == 0 && len(m.Opaque) > 0 {
			if parts, ok := decodeOpaqueParts(m.Opaque); ok {
				for _, p := range parts {
					if p.FunctionCall != nil {
						id := p.FunctionCall.ID
						if id == "" {
							id = p.FunctionCall.Name
						}
						idToName[id] = p.FunctionCall.Name
					}
				}
			}
		}
	}
	var out []content
	for i := 0; i < len(in); i++ {
		m := in[i]
		switch m.Role {
		case "assistant":
			if parts, ok := decodeOpaqueParts(m.Opaque); ok {
				out = append(out, content{Role: "model", Parts: parts})
				continue
			}
			var parts []part
			if m.Content != "" {
				parts = append(parts, part{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				parts = append(parts, part{FunctionCall: &functionCall{
					ID:   wireID(tc.ID, tc.Name),
					Name: tc.Name,
					Args: clientcore.RawObject(tc.Args),
				}})
			}
			// A turn with nothing to send is skipped: the API rejects a turn without parts.
			if len(parts) > 0 {
				out = append(out, content{Role: "model", Parts: parts})
			}
		case "tool":
			var parts []part
			for i < len(in) && in[i].Role == "tool" {
				id := in[i].ToolCallID
				name := idToName[id]
				if name == "" {
					name = id
				}
				parts = append(parts, part{FunctionResponse: &functionResponse{
					ID:       wireID(id, name),
					Name:     name,
					Response: resultObject(in[i].Content),
				}})
				i++
			}
			i-- // outer loop will increment
			out = append(out, content{Role: "user", Parts: parts})
		default: // user (and any other) → a text part
			if m.Content == "" {
				continue
			}
			out = append(out, content{Role: "user", Parts: []part{{Text: m.Content}}})
		}
	}
	return out
}

// wireID returns the call id to send on the wire, or "" when the id is just the
// function name (our fallback for older API responses with no real id) — in which
// case Gemini correlates by name as before.
func wireID(id, name string) string {
	if id == name {
		return ""
	}
	return id
}

// argString renders a response functionCall's args (a JSON object) as the string
// RunLore's ToolCall carries; empty/null becomes "{}".
func argString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "{}"
	}
	return s
}

// resultObject wraps a tool's string output as Gemini's functionResponse.response
// object (Gemini requires an object, not a bare string).
func resultObject(out string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"result": out})
	return b
}
