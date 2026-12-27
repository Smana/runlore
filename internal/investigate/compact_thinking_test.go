// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Smana/runlore/internal/model/anthropic"
	"github.com/Smana/runlore/internal/providers"
)

// prefixServer is a fake Messages API that applies the vendor's prefix check on
// thinking blocks, as documented at
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks
// Each block is checked against system, tools and every earlier message, and every
// block sent but the first must follow the same block as when it was produced, so
// the oldest, the newest or all of them may be left out, never one in between.
type prefixServer struct {
	t       *testing.T
	queries []string // the argument of the tool call of each turn

	mu       sync.Mutex
	records  map[string]thinkingRecord // by signature
	rejected []string
	sent     [][]string // signatures carried by each request
}

type thinkingRecord struct{ prefix, previous string }

// canonical is the content the check compares: parsed JSON without thinking blocks
// (they are not compared as content) and without cache_control markers.
func canonical(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if k != "cache_control" {
				out[k] = canonical(e)
			}
		}
		return out
	case []any:
		out := []any{}
		for _, e := range x {
			if m, ok := e.(map[string]any); ok && m["type"] == "thinking" {
				continue
			}
			out = append(out, canonical(e))
		}
		return out
	default:
		return v
	}
}

func (s *prefixServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		System   any              `json:"system"`
		Tools    any              `json:"tools"`
		Messages []map[string]any `json:"messages"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		s.t.Errorf("decode request: %v", err)
	}
	prefix := func(messages []map[string]any) string {
		all := make([]any, 0, len(messages))
		for _, m := range messages {
			all = append(all, m)
		}
		b, _ := json.Marshal(canonical(map[string]any{"system": req.System, "tools": req.Tools, "messages": all}))
		return string(b)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var sigs []string
	for i, m := range req.Messages {
		content, _ := m["content"].([]any)
		for _, c := range content {
			b, _ := c.(map[string]any)
			if b["type"] != "thinking" {
				continue
			}
			sig, _ := b["signature"].(string)
			rec := s.records[sig]
			if rec.prefix != prefix(req.Messages[:i]) || (len(sigs) > 0 && rec.previous != sigs[len(sigs)-1]) {
				s.rejected = append(s.rejected, sig)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"The block is bound to a different conversation."}}`)
				return
			}
			sigs = append(sigs, sig)
		}
	}
	s.sent = append(s.sent, sigs)

	turn := len(s.sent)
	sig := fmt.Sprintf("sig-%d", turn)
	rec := thinkingRecord{prefix: prefix(req.Messages)}
	if len(sigs) > 0 {
		rec.previous = sigs[len(sigs)-1]
	}
	s.records[sig] = rec
	name, args := "submit_findings", `{"root_causes":[{"summary":"x","confidence":0.5,"evidence":["e"]}]}`
	if turn <= len(s.queries) {
		name, args = "query_logs", fmt.Sprintf(`{"query":%q}`, s.queries[turn-1])
	}
	partial, _ := json.Marshal(args)
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []string{
		`{"type":"message_start","message":{"usage":{}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, sig),
		fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call-%d","name":%q}}`, turn, name),
		fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":%s}}`, partial),
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`,
	} {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
	}
}

// sizedTool answers a query with as many bytes as sizes gives it.
type sizedTool struct{ sizes map[string]int }

func (sizedTool) Name() string        { return "query_logs" }
func (sizedTool) Description() string { return "logs" }
func (sizedTool) Schema() string      { return `{"type":"object"}` }
func (s sizedTool) Call(_ context.Context, args string) (string, error) {
	var q struct{ Query string }
	_ = json.Unmarshal([]byte(args), &q)
	return strings.Repeat("x", max(s.sizes[q.Query], 100)), nil
}

func investigateWithThinking(t *testing.T, sizes map[string]int) *prefixServer {
	t.Helper()
	fake := &prefixServer{t: t, queries: []string{"a", "b", "c", "d", "e", "f"}, records: map[string]thinkingRecord{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	var got *providers.Investigation
	li := &LoopInvestigator{
		Model:                     anthropic.New(srv.URL, "claude-opus-5-6", "k", 0, "", "adaptive"),
		Tools:                     []Tool{sizedTool{sizes}},
		Log:                       slog.New(slog.DiscardHandler),
		MaxSteps:                  10,
		MaxTokensPerInvestigation: 200_000, // one request: 50 000, compaction above 35 000
		OnComplete:                func(inv providers.Investigation) { got = &inv },
	}
	if err := li.Investigate(context.Background(), Request{Title: "t"}); err != nil {
		t.Fatalf("investigate: %v (rejected blocks: %v)", err, fake.rejected)
	}
	if len(fake.rejected) != 0 || got == nil {
		t.Fatalf("rejected blocks %v, delivered %v", fake.rejected, got != nil)
	}
	return fake
}

func TestThinkingAfterCompaction(t *testing.T) {
	// The first result alone pushes the history over the target once it leaves the
	// three most recent ones: one shortening, at the fifth request.
	fake := investigateWithThinking(t, map[string]int{"a": 80_000, "b": 70_000})
	if len(fake.sent) != 7 {
		t.Fatalf("requests = %d, want 7", len(fake.sent))
	}
	last := fake.sent[len(fake.sent)-1]
	if want := []string{"sig-5", "sig-6"}; !slices.Equal(last, want) {
		t.Fatalf("thinking in the last request = %v, want only that produced after the edit %v", last, want)
	}
}

func TestThinkingWithoutCompaction(t *testing.T) {
	fake := investigateWithThinking(t, nil)
	for i, sigs := range fake.sent {
		if len(sigs) != i {
			t.Fatalf("request %d carries %v, want every earlier block", i+1, sigs)
		}
	}
}
