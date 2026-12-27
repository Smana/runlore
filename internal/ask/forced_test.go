// SPDX-License-Identifier: Apache-2.0

package ask_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/eval"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/kbimport"
	"github.com/Smana/runlore/internal/kbvalidate"
	"github.com/Smana/runlore/internal/model/anthropic"
	"github.com/Smana/runlore/internal/model/gemini"
	"github.com/Smana/runlore/internal/model/mistral"
	"github.com/Smana/runlore/internal/model/openai"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
	"github.com/Smana/runlore/internal/thread"
)

// TestNothingForcesATool runs the callers that offer a tool through every client and
// reads what reaches the server. Current Claude models reject a forced choice
// (https://platform.claude.com/docs/en/agents-and-tools/tool-use/define-tools), and
// GLM 4.6 hangs on one (#391).
func TestNothingForcesATool(t *testing.T) {
	typ := reflect.TypeFor[providers.CompletionRequest]()
	for i := range typ.NumField() {
		if name := typ.Field(i).Name; strings.Contains(strings.ToLower(name), "choice") {
			t.Errorf("CompletionRequest.%s can force a tool", name)
		}
	}

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		http.Error(w, "only the request matters here", http.StatusBadRequest)
	}))
	defer srv.Close()

	clients := map[string]providers.ModelProvider{
		"anthropic": anthropic.New(srv.URL, "claude-test", "k", 1024, "", "adaptive"),
		"openai":    openai.New(srv.URL, "test", "k", 1024, ""),
		"gemini":    gemini.New(srv.URL, "test", "k", 1024, ""),
		"mistral":   mistral.New(srv.URL, "test", "k", 1024, ""),
	}
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	callers := map[string]func(providers.ModelProvider){
		"last step of an investigation": func(m providers.ModelProvider) {
			li := &investigate.LoopInvestigator{Model: m, Log: quiet, MaxSteps: 1}
			_ = li.Investigate(ctx, investigate.Request{Title: "x"})
		},
		"chat": func(m providers.ModelProvider) {
			(&thread.Chat{Model: m, Log: quiet}).Answer(ctx, thread.Context{}, "u", "why?")
		},
		"semantic check": func(m providers.ModelProvider) {
			_, _ = kbvalidate.ReviewSemantic(ctx, catalog.Entry{Title: "x"}, m)
		},
		"import": func(m providers.ModelProvider) { kbimport.Enrich(ctx, kbimport.Result{}, m) },
		"judge": func(m providers.ModelProvider) {
			_, _ = eval.ModelJudge{Model: m}.Grade(ctx, eval.Scenario{}, providers.Investigation{})
		},
		"same cause": func(m providers.ModelProvider) {
			_, _ = samecause.LLM{Model: m}.Compare(ctx, samecause.Finding{Cause: "c"}, []samecause.Candidate{{ID: "r1"}})
		},
	}
	for client, m := range clients {
		for caller, run := range callers {
			before := len(bodies)
			run(m)
			if len(bodies) == before {
				t.Fatalf("%s through %s sent nothing", caller, client)
			}
			for _, b := range bodies[before:] {
				if !strings.Contains(b, `"tools"`) {
					t.Errorf("%s through %s offered no tool: %s", caller, client, b)
				}
				for _, key := range []string{"tool_choice", "toolConfig", "tool_config"} {
					if strings.Contains(b, `"`+key+`"`) {
						t.Errorf("%s through %s sent %s: %s", caller, client, key, b)
					}
				}
			}
		}
	}
}
