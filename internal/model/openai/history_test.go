// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

const okStream = `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"

func captureServer(t *testing.T, body *string, stream string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if body != nil {
			*body = string(b)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEmptyAssistantTurn(t *testing.T) {
	user := providers.Message{Role: "user", Content: "q"}
	empty := providers.Message{Role: "assistant"}
	for name, history := range map[string][]providers.Message{
		"first":           {empty, user},
		"middle":          {user, empty, user},
		"last":            {user, empty},
		"empty user turn": {user, {Role: "user"}},
	} {
		t.Run(name, func(t *testing.T) {
			var body string
			srv := captureServer(t, &body, okStream)
			if _, err := New(srv.URL, "m", "", 0, "").Complete(context.Background(), providers.CompletionRequest{Messages: history}); err != nil {
				t.Fatal(err)
			}
			var req struct {
				Messages []map[string]any `json:"messages"`
			}
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(body, "null") || len(req.Messages) == 0 {
				t.Fatalf("body = %s", body)
			}
			for _, m := range req.Messages {
				if m["content"] == nil && m["tool_calls"] == nil {
					t.Fatalf("empty message: %s", body)
				}
			}
		})
	}
}

func TestStreamError(t *testing.T) {
	done := "data: [DONE]\n\n"
	for name, tc := range map[string]struct{ stream, want string }{
		"error object then DONE":   {`data: {"error":{"message":"upstream overloaded","type":"server_error","code":502}}` + "\n\n" + done, "upstream overloaded"},
		"error string then DONE":   {`data: {"error":"model not loaded"}` + "\n\n" + done, "model not loaded"},
		"DONE alone":               {done, "no reply"},
		"no end, no DONE":          {`data: {"choices":[{"delta":{"content":"par"}}]}` + "\n\n", "stream ended before"},
		"text then DONE":           {`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n" + done, ""},
		"end reason, no text":      {`data: {"choices":[{"delta":{"reasoning_content":"hm"},"finish_reason":"stop"}]}` + "\n\n" + done, ""},
		"error as the end reason":  {`data: {"choices":[{"delta":{"content":"par"},"finish_reason":"error"}]}` + "\n\n" + done, "ended the reply with an error"},
		"null error on each chunk": {`data: {"error":null,"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" + done, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := captureServer(t, nil, tc.stream)
			_, err := New(srv.URL, "m", "", 0, "").Complete(context.Background(),
				providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}})
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// https://docs.mistral.ai/inference/conversations/reasoning
func TestMistralReasoningStream(t *testing.T) {
	srv := captureServer(t, nil, `data: {"choices":[{"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"secret"}]}]}}]}

data: {"choices":[{"delta":{"content":[{"type":"thinking","thinking":[]},{"type":"text","text":"The "}]}}]}

data: {"choices":[{"delta":{"content":null}}]}

data: {"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`)
	resp, err := New(srv.URL, "m", "", 0, "").Complete(context.Background(),
		providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}})
	if err != nil || resp.Text != "The answer" {
		t.Fatalf("text = %q, err = %v; want only the text parts", resp.Text, err)
	}
}

// redirect sends every request to the test server, so a client can keep the real
// host in its base_url.
type redirect struct{ to *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

// max_tokens is deprecated on OpenAI and rejected by its reasoning models
// (https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create);
// compatible servers keep it.
func TestMaxTokensField(t *testing.T) {
	for base, want := range map[string]string{
		"https://api.openai.com/v1":         "max_completion_tokens",
		"https://API.OpenAI.com:443/v1":     "max_completion_tokens",
		"https://eu.api.openai.com/v1":      "max_completion_tokens",
		"https://openrouter.ai/api/v1":      "max_tokens",
		"http://vllm.llm.svc:8000/v1":       "max_tokens",
		"https://api.openai.com.example/v1": "max_tokens",
	} {
		t.Run(base, func(t *testing.T) {
			var body string
			srv := captureServer(t, &body, okStream)
			to, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			c := New(base, "m", "", 512, "")
			c.HTTP = &http.Client{Transport: redirect{to}}
			if _, err := c.Complete(context.Background(),
				providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}}); err != nil {
				t.Fatal(err)
			}
			var req map[string]any
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				t.Fatal(err)
			}
			other := map[string]string{"max_tokens": "max_completion_tokens", "max_completion_tokens": "max_tokens"}[want]
			if req[want] != float64(512) || req[other] != nil {
				t.Fatalf("want %s only: %s", want, body)
			}
		})
	}
}
