// SPDX-License-Identifier: Apache-2.0

package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/providers"
)

func captureServer(t *testing.T, body *string, stopReason string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*body = string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"message_delta","delta":{"stop_reason":"`+stopReason+`"}}`+"\n\n"+
			`data: {"type":"message_stop"}`+"\n\n")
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
			srv := captureServer(t, &body, "end_turn")
			if _, err := New(srv.URL, "m", "k", 0, "", "").Complete(context.Background(), providers.CompletionRequest{Messages: history}); err != nil {
				t.Fatal(err)
			}
			var req struct {
				Messages []struct {
					Content []map[string]any `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(body, "null") || len(req.Messages) == 0 {
				t.Fatalf("body = %s", body)
			}
			for _, m := range req.Messages {
				if len(m.Content) == 0 {
					t.Fatalf("empty content: %s", body)
				}
				for _, b := range m.Content {
					if b["type"] == "text" && b["text"] == nil {
						t.Fatalf("empty text block: %s", body)
					}
				}
			}
		})
	}
}

// model_context_window_exceeded: "Treat the response as truncated"
// (https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons).
func TestContextWindowExceeded(t *testing.T) {
	var body string
	srv := captureServer(t, &body, "model_context_window_exceeded")
	resp, err := New(srv.URL, "m", "k", 0, "", "").Complete(context.Background(),
		providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Truncated {
		t.Fatalf("not truncated: %+v", resp)
	}
}

// xhigh is an effort level of the Messages API
// (https://platform.claude.com/docs/en/build-with-claude/effort).
func TestAnthropicXHigh(t *testing.T) {
	if err := config.ValidateEffort("model.effort", "anthropic", "xhigh"); err != nil {
		t.Fatal(err)
	}
	var body string
	srv := captureServer(t, &body, "end_turn")
	if _, err := New(srv.URL, "m", "k", 0, "xhigh", "").Complete(context.Background(),
		providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"output_config":{"effort":"xhigh"}`) {
		t.Fatalf("body = %s", body)
	}
}
