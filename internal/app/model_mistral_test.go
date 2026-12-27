// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/eval"
	"github.com/Smana/runlore/internal/model/openai"
	"github.com/Smana/runlore/internal/model/replay"
	"github.com/Smana/runlore/internal/providers"
)

type toServer struct{ to *url.URL }

func (r toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

// The acceptance check of issue #616.
func TestMistral(t *testing.T) {
	cfg := &config.Config{Model: config.Model{Provider: "mistral", Model: "mistral-large-latest"}}
	if !ModelConfigured(cfg) {
		t.Error("mistral has a built-in endpoint: base_url is optional")
	}
	if got := ModelProvider(cfg); got != "mistral" {
		t.Errorf("ModelProvider = %q", got)
	}

	var host, path, auth, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, auth, body = r.URL.Path, r.Header.Get("Authorization"), string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	to, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := NewModelClient("mistral", "", "mistral-large-latest", "key", 0, "", "").(*openai.Client)
	if !ok {
		t.Fatal("mistral must use the OpenAI-compatible client")
	}
	host = m.BaseURL
	m.HTTP = &http.Client{Transport: toServer{to}}
	if _, err := m.Complete(context.Background(), providers.CompletionRequest{Messages: []providers.Message{{Role: "user", Content: "q"}}}); err != nil {
		t.Fatal(err)
	}
	if host != "https://api.mistral.ai/v1" || path != "/v1/chat/completions" || auth != "Bearer key" {
		t.Errorf("base=%q path=%q auth=%q", host, path, auth)
	}
	// Mistral refuses fields its API does not list (422), and reports usage without it.
	if strings.Contains(body, "stream_options") {
		t.Errorf("body = %s", body)
	}

	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("model:\n  provider: mistral\n  model: m\n  effort: high\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(file); err == nil || !strings.Contains(err.Error(), "model.effort") {
		t.Errorf("Load = %v, want effort refused for mistral", err)
	}
}

// Every wrapper around a model client must pass a history edit on to it.
func TestWrappersKeepHistoryEditor(t *testing.T) {
	inner := NewModelClient("anthropic", "", "m", "k", 0, "", "adaptive")
	for name, m := range map[string]providers.ModelProvider{
		"counting":        &providers.CountingModel{Inner: inner},
		"recorder":        replay.NewRecorder(inner, replay.Recorded{}, "s"),
		"campaign budget": (&eval.CampaignBudget{}).Wrap(inner),
	} {
		got := providers.AfterEdit(m, []providers.Message{{Role: "assistant", Opaque: []byte(`[{}]`)}})
		if got[0].Opaque != nil {
			t.Errorf("%s hides the history edit", name)
		}
	}
}
