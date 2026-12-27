// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/logs"
)

// Every backend must get the configured limit: one left out would search everything.
func TestLogNamespacesReachEveryBackend(t *testing.T) {
	for _, provider := range []string{config.LogsProviderVictoriaLogs, config.LogsProviderLoki, config.LogsProviderElasticsearch, config.LogsProviderOpenSearch} {
		var sent string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			sent += r.URL.RawQuery + string(body)
			if r.URL.Path == "/loki/api/v1/query_range" {
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"streams","result":[]}}`)
				return
			}
			_, _ = io.WriteString(w, `{}`)
		}))
		cfg := &config.Config{}
		cfg.Logs.URL, cfg.Logs.Provider = srv.URL, provider
		cfg.Investigation.LogNamespaces = []string{"flux-system"}
		_, tools, _, _ := BuildModelAndTools(context.Background(), cfg, nil, nil, slog.New(slog.DiscardHandler))
		found := false
		for _, tool := range tools {
			if tool.Name() != "query_logs" {
				continue
			}
			found = true
			sent = ""
			if _, err := tool.Call(logs.WithIncidentNamespace(context.Background(), "apps"), `{"container":"api"}`); err != nil {
				t.Errorf("%s: %v", provider, err)
			}
		}
		srv.Close()
		if !found || !strings.Contains(sent, "flux-system") {
			t.Errorf("%s: no limit sent: %q", provider, sent)
		}
	}
}
