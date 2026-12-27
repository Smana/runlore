// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

// captureServer records the request body and answers with one short reply.
func captureServer(t *testing.T, body *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*body = string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`+"\n\n")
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
			srv := captureServer(t, &body)
			if _, err := New(srv.URL, "m", "k", 0, "").Complete(context.Background(), providers.CompletionRequest{Messages: history}); err != nil {
				t.Fatal(err)
			}
			var req struct {
				Contents []struct {
					Parts []map[string]any `json:"parts"`
				} `json:"contents"`
			}
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(body, "null") || len(req.Contents) == 0 {
				t.Fatalf("body = %s", body)
			}
			for _, c := range req.Contents {
				if len(c.Parts) == 0 {
					t.Fatalf("empty parts: %s", body)
				}
				for _, p := range c.Parts {
					if len(p) == 0 {
						t.Fatalf("empty part: %s", body)
					}
				}
			}
		})
	}
}

// Gemini validates the signatures of the current turn and requires them back
// unchanged (https://ai.google.dev/gemini-api/docs/thought-signatures), so a
// shortened history must keep them.
func TestGeminiKeepsItsSignatures(t *testing.T) {
	var body string
	srv := captureServer(t, &body)
	c := New(srv.URL, "m", "k", 0, "")
	if _, ok := providers.ModelProvider(c).(providers.HistoryEditor); ok {
		t.Fatal("the Gemini client must not edit history")
	}
	history := providers.AfterEdit(c, []providers.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []providers.ToolCall{{ID: "c1", Name: "f", Args: "{}"}},
			Opaque: json.RawMessage(`{"v":1,"provider":"gemini","parts":[{"functionCall":{"id":"c1","name":"f","args":{}},"thoughtSignature":"SIG"}]}`)},
		{Role: "tool", ToolCallID: "c1", Content: "[earlier f output elided to bound context]"},
	})
	if _, err := c.Complete(context.Background(), providers.CompletionRequest{Messages: history}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"thoughtSignature":"SIG"`) {
		t.Fatalf("signature dropped: %s", body)
	}
}

// A blocked prompt has promptFeedback.blockReason and no candidate
// (https://ai.google.dev/api/generate-content#PromptFeedback).
func TestGeminiBlockedPrompt(t *testing.T) {
	for _, reason := range []string{"SAFETY", "PROHIBITED_CONTENT", "BLOCKLIST", "OTHER", "IMAGE_SAFETY"} {
		t.Run(reason, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"promptFeedback":{"blockReason":"`+reason+`"},"usageMetadata":{"promptTokenCount":7}}`+"\n\n")
			}))
			defer srv.Close()
			resp, err := New(srv.URL, "m", "k", 0, "").Complete(context.Background(),
				providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}})
			if err != nil {
				t.Fatalf("a blocked prompt is a refusal, not an error: %v", err)
			}
			if !resp.Refused() || requests != 1 || resp.Usage.InputTokens != 7 {
				t.Fatalf("refused=%v requests=%d response=%+v", resp.Refused(), requests, resp)
			}
		})
	}
}
