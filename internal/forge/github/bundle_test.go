// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func kbEntry() providers.KBEntry {
	return providers.KBEntry{
		Type: "Incident", Title: "Harbor down",
		Description: "valkey down", Fingerprint: "deadbeefcafebabe",
	}
}

// TestOpenPRWritesOnlyTheEntry: index.md and log.md are generated after a merge, so a PR that
// touched them would conflict with every other one. Both exist here, and neither is read or written.
func TestOpenPRWritesOnlyTheEntry(t *testing.T) {
	var puts, reads []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":{"sha":"basesha"}}`))
	})
	mux.HandleFunc("POST /repos/o/r/git/refs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /repos/o/r/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		reads = append(reads, r.PathValue("path"))
		content := base64.StdEncoding.EncodeToString([]byte("# Catalog\n\n## Incidents\n"))
		_, _ = w.Write([]byte(`{"sha":"s","encoding":"base64","content":"` + content + `"}`))
	})
	mux.HandleFunc("PUT /repos/o/r/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		puts = append(puts, r.PathValue("path"))
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"html_url":"u"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, "o", "r", "main", staticToken("tok"))
	if _, err := c.OpenPR(context.Background(), kbEntry()); err != nil {
		t.Fatalf("OpenPR: %v", err)
	}
	if !slices.Equal(puts, []string{"incidents/harbor-down-deadbeef.md"}) || len(reads) != 0 {
		t.Fatalf("want the entry written alone, got writes %v, reads %v", puts, reads)
	}
}
