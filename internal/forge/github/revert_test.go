// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestWebHost(t *testing.T) {
	for base, want := range map[string]string{
		"":                                    "github.com",
		"https://ghe.example.com/api/v3":      "ghe.example.com",
		"https://GHE.example.com:8443/api/v3": "ghe.example.com",
		"https://api.acme.ghe.com":            "acme.ghe.com",
		"https://api.example.com/api/v3":      "api.example.com",
	} {
		if got := New(base, "", "", "", nil).WebHost(); got != want {
			t.Errorf("WebHost(%q) = %q, want %q", base, got, want)
		}
	}
}

// A listing GitHub cut must never pass for a whole directory: the missing names would read
// as deleted files.
func TestListDirRefusesTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"truncated":true,"tree":[{"path":"a","mode":"100644","type":"blob","sha":"1"}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "", "", "", func(context.Context) (string, error) { return "tok", nil })
	if _, err := c.ListDir(context.Background(), "org/gitops", providers.TreeDir{SHA: "abc"}); err == nil {
		t.Fatal("want an error for a truncated tree")
	}
}
