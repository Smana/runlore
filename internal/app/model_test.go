// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/config"
	anthropic "github.com/Smana/runlore/internal/model/anthropic"
	"github.com/Smana/runlore/internal/providers"
)

// TestEffectiveMaxTokens locks in the output-token defaulting: an unset (0)
// model.max_tokens resolves to the 8192 default; an explicit value is used as-is.
func TestEffectiveMaxTokens(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want int
	}{
		{"unset uses default", 0, defaultMaxTokens},
		{"explicit value", 16384, 16384},
		{"small explicit value", 256, 256},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveMaxTokens(tc.in); got != tc.want {
				t.Fatalf("effectiveMaxTokens(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// TestVerifyMaxTokensInherits verifies the verify pass inherits the parent's
// EFFECTIVE max_tokens when its own override is unset (0), but uses its own value
// when set.
func TestVerifyMaxTokensInherits(t *testing.T) {
	// Parent 16384, verify unset ⇒ verify inherits 16384.
	cfg := &config.Config{Model: config.Model{
		Provider: "anthropic", Model: "claude-x", MaxTokens: 16384,
		Verify: &config.ModelOverride{Model: "claude-cheap"},
	}}
	if got := verifyMaxTokens(cfg); got != 16384 {
		t.Fatalf("verify inherits parent effective: got %d, want 16384", got)
	}

	// Parent unset (⇒ default 8192), verify unset ⇒ verify inherits the default.
	cfgDefault := &config.Config{Model: config.Model{
		Provider: "anthropic", Model: "claude-x",
		Verify: &config.ModelOverride{Model: "claude-cheap"},
	}}
	if got := verifyMaxTokens(cfgDefault); got != defaultMaxTokens {
		t.Fatalf("verify inherits parent default: got %d, want %d", got, defaultMaxTokens)
	}

	// Verify override set ⇒ used as-is regardless of the parent.
	cfgOverride := &config.Config{Model: config.Model{
		Provider: "anthropic", Model: "claude-x", MaxTokens: 16384,
		Verify: &config.ModelOverride{Model: "claude-cheap", MaxTokens: 2048},
	}}
	if got := verifyMaxTokens(cfgOverride); got != 2048 {
		t.Fatalf("verify override: got %d, want 2048", got)
	}
}

// TestBuildChatModel mirrors BuildVerifyModel's nil-means-off contract for
// model.chat: an absent block returns nil (the block's presence IS the feature
// switch), and a configured block returns a non-nil provider whose unset fields
// (provider, base_url, api_key_env) inherit from the parent model — the same
// cmp.Or inheritance BuildVerifyModel uses — while the chat-specific max_tokens
// ceiling (chatMaxTokens, not the parent's) is applied.
func TestBuildChatModel(t *testing.T) {
	off := &config.Config{Model: config.Model{Provider: "anthropic", Model: "claude-big"}}
	if got := BuildChatModel(off); got != nil {
		t.Fatalf("BuildChatModel with no model.chat block = %v, want nil (feature off)", got)
	}

	t.Setenv("PARENT_KEY", "shh")
	cfg := &config.Config{Model: config.Model{
		Provider:  "anthropic",
		BaseURL:   "https://parent.example/v1",
		Model:     "claude-big",
		APIKeyEnv: "PARENT_KEY",
		Chat:      &config.ModelOverride{Model: "claude-cheap"}, // everything else inherited
	}}
	got := BuildChatModel(cfg)
	client, ok := got.(*anthropic.Client)
	if !ok {
		t.Fatalf("BuildChatModel returned %T, want *anthropic.Client (provider inherited)", got)
	}
	if client.BaseURL != "https://parent.example/v1" {
		t.Fatalf("base_url not inherited: got %q", client.BaseURL)
	}
	if client.Model != "claude-cheap" {
		t.Fatalf("chat's own model must be used, got %q", client.Model)
	}
	if client.APIKey != "shh" {
		t.Fatalf("api_key_env not inherited: got %q", client.APIKey)
	}
	if client.MaxTokens != chatDefaultMaxTokens {
		t.Fatalf("max_tokens: got %d, want the chat default %d", client.MaxTokens, chatDefaultMaxTokens)
	}
}

// Chat's small default cap has no room for thinking, so only its own setting turns it on.
func TestChatDoesNotInheritThinking(t *testing.T) {
	for own, want := range map[string]bool{"": false, "adaptive": true} {
		var body string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
			w.WriteHeader(http.StatusBadRequest)
		}))
		m := BuildChatModel(&config.Config{Model: config.Model{
			Provider: "anthropic", BaseURL: srv.URL, Model: "claude-big", Thinking: "adaptive",
			Chat: &config.ModelOverride{Model: "claude-cheap", Thinking: own},
		}})
		_, _ = m.Complete(context.Background(), providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "hi"}}})
		srv.Close()
		if !strings.Contains(body, "claude-cheap") || strings.Contains(body, `"thinking"`) != want {
			t.Errorf("model.chat.thinking %q: want thinking sent = %v, request was %s", own, want, body)
		}
	}
}

// TestNewModelClient locks in provider selection: each provider name maps to its
// concrete client type, and any unknown/empty provider falls back to the OpenAI
// (vLLM-compatible) client.
func TestNewModelClient(t *testing.T) {
	tests := []struct {
		provider string
		wantType string
	}{
		{"anthropic", "*anthropic.Client"},
		{"gemini", "*gemini.Client"},
		{"openai", "*openai.Client"},
		{"", "*openai.Client"},
		{"vllm", "*openai.Client"},
	}
	for _, tc := range tests {
		t.Run(tc.provider, func(t *testing.T) {
			client := NewModelClient(tc.provider, "http://endpoint/v1", "test-model", "key", defaultMaxTokens, "", "")
			if client == nil {
				t.Fatalf("NewModelClient(%q) returned nil", tc.provider)
			}
			if got := fmt.Sprintf("%T", client); got != tc.wantType {
				t.Fatalf("NewModelClient(%q) type = %s, want %s", tc.provider, got, tc.wantType)
			}
		})
	}
}

// TestNewModelClientGeminiEffort asserts NewModelClient passes effort through
// to the Gemini client, emitting generationConfig.thinkingConfig.thinkingLevel.
func TestNewModelClientGeminiEffort(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`+"\n\n")
	}))
	defer srv.Close()

	client := NewModelClient("gemini", srv.URL, "gemini-4-neon", "k", 8192, "xhigh", "")
	if _, err := client.Complete(context.Background(), providers.CompletionRequest{
		Messages: []providers.Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	var got struct {
		GenerationConfig struct {
			ThinkingConfig *struct {
				ThinkingLevel string `json:"thinkingLevel"`
			} `json:"thinkingConfig"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if got.GenerationConfig.ThinkingConfig == nil || got.GenerationConfig.ThinkingConfig.ThinkingLevel != "XHIGH" {
		t.Fatalf("thinkingConfig = %+v, want XHIGH (body: %s)", got.GenerationConfig.ThinkingConfig, body)
	}
}

// TestBuildDeciderIsNilUnlessUsable pins the kill-switch contract: "absent" and
// "configured but disabled" must build the same nil, and only an enabled block with
// an endpoint builds a real decider.
func TestBuildDeciderIsNilUnlessUsable(t *testing.T) {
	for _, tc := range []struct {
		name string
		dm   config.DecisionModel
		want bool
	}{
		{"absent", config.DecisionModel{}, false},
		{"configured but disabled", config.DecisionModel{Provider: "typesafe", BaseURL: "https://x", Model: "jev-latest"}, false},
		{"enabled", config.DecisionModel{Enabled: true, Provider: "typesafe", BaseURL: "https://x", Model: "jev-latest"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{DecisionModel: tc.dm}
			got := BuildDecider(cfg)
			if (got != nil) != tc.want {
				t.Fatalf("want built=%v, got %v", tc.want, got != nil)
			}
		})
	}
}
