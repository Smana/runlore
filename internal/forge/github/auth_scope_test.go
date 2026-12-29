// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// fakeInstallation is a GitHub App installation: what it was granted, and its repositories.
type fakeInstallation struct {
	granted map[string]string
	repos   map[string]int64 // reachable, by "owner/name"
	foreign map[string]int64 // public, but not in the installation
	broken  bool             // the installation cannot be read

	asked []tokenRequest // every token request, refused ones included
}

type tokenRequest struct {
	Permissions map[string]string `json:"permissions"`
	IDs         []int64           `json:"repository_ids"`
}

func (f *fakeInstallation) serve(t *testing.T) string {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app/installations/42", func(w http.ResponseWriter, _ *http.Request) {
		if f.broken {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "permissions": f.granted})
	})
	mux.HandleFunc("POST /app/installations/42/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var req tokenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.asked = append(f.asked, req)
		for p, level := range req.Permissions {
			if f.granted[p] != level && f.granted[p] != "write" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"The permissions requested are not granted to this installation."}`))
				return
			}
		}
		for _, id := range req.IDs {
			if !slices.Contains(slices.Collect(maps.Values(f.repos)), id) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"A repository is not accessible to the parent installation."}`))
				return
			}
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":"tok-%d","expires_at":"2099-01-01T00:00:00Z"}`, len(f.asked))
	})
	mux.HandleFunc("GET /repos/{owner}/{name}", func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("owner") + "/" + r.PathValue("name")
		if repo == "acme/old-kb" {
			http.Redirect(w, r, "/repos/acme/kb", http.StatusMovedPermanently)
			return
		}
		for _, repos := range []map[string]int64{f.repos, f.foreign} {
			if id, ok := repos[repo]; ok && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer tok-") {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "full_name": repo})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newFakeInstallation() *fakeInstallation {
	return &fakeInstallation{
		granted: map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read"},
		repos:   map[string]int64{"acme/kb": 1, "acme/app": 2},
		foreign: map[string]int64{"other/public": 9},
	}
}

func (f *fakeInstallation) source(t *testing.T, p Permissions, logs *bytes.Buffer) *AppTokenSource {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return NewAppTokenSource(f.serve(t), 123, 42, key, p, slog.New(slog.NewTextHandler(logs, nil)))
}

func (r tokenRequest) is(p map[string]string, ids ...int64) bool {
	return maps.Equal(r.Permissions, p) && slices.Equal(r.IDs, ids)
}

func TestTokenAsksOnlyForItsPermissions(t *testing.T) {
	for name, p := range map[string]Permissions{"clone": CloneRead, "pulls": PullRead, "kb": KBWrite, "revert": RevertWrite} {
		f := newFakeInstallation()
		s := f.source(t, p, &bytes.Buffer{})
		for range 2 { // the second comes from the cache
			if tok, err := s.Token(context.Background()); err != nil || tok != "tok-1" {
				t.Fatalf("%s: Token = %q, %v", name, tok, err)
			}
		}
		if len(f.asked) != 1 || !f.asked[0].is(p) {
			t.Errorf("%s: asked %+v, want %v once", name, f.asked, p)
		}
	}
}

func TestRepoTokenIsForOneRepository(t *testing.T) {
	f := newFakeInstallation()
	s := f.source(t, KBWrite, &bytes.Buffer{})
	get := func(repo string) string {
		t.Helper()
		tok, err := s.RepoToken(context.Background(), repo)
		if err != nil {
			t.Fatalf("RepoToken(%s): %v", repo, err)
		}
		return tok
	}
	kb, app := get("acme/kb"), get("acme/app")
	if kb == app || get("acme/kb") != kb || get("acme/app") != app {
		t.Errorf("want one token per repository, kept: %q, %q", kb, app)
	}
	metadata := map[string]string{"metadata": "read"}
	if len(f.asked) != 3 || !f.asked[0].is(metadata) || !f.asked[1].is(KBWrite, 1) || !f.asked[2].is(KBWrite, 2) {
		t.Errorf("asked %+v, want the metadata token, then one token per repository", f.asked)
	}

	// GitHub answers for a renamed repository with a redirect.
	f = newFakeInstallation()
	s = f.source(t, KBWrite, &bytes.Buffer{})
	get("acme/old-kb")
	if !f.asked[1].is(KBWrite, 1) {
		t.Errorf("asked %+v, want repository 1", f.asked)
	}
}

// An installation that lacks a permission keeps the others, and the log says what is missing.
func TestTokenWithoutEveryPermission(t *testing.T) {
	f := newFakeInstallation()
	delete(f.granted, "issues")
	f.granted["contents"] = "read"
	var logs bytes.Buffer
	s := f.source(t, KBWrite, &logs)
	for _, repo := range []string{"acme/kb", "acme/app"} {
		if _, err := s.RepoToken(context.Background(), repo); err != nil {
			t.Fatal(err)
		}
		if last := f.asked[len(f.asked)-1]; len(last.IDs) != 1 ||
			!maps.Equal(last.Permissions, map[string]string{"contents": "read", "pull_requests": "write", "metadata": "read"}) {
			t.Errorf("%s: last asked %+v, want what is granted, on that repository", repo, last)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), `missing="contents: write, issues: write"`) {
		t.Errorf("want one warning that names the missing permissions, got:\n%s", logs.String())
	}
}

// A refusal is an error that says why. It never leads to a wider token.
func TestTokenRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*fakeInstallation)
		repo   string
		want   []string
	}{
		"not in the installation": {func(*fakeInstallation) {}, "other/public", []string{"other/public", "not accessible to the parent installation"}},
		"unknown repository":      {func(*fakeInstallation) {}, "acme/none", []string{"acme/none", "404"}},
		"nothing granted":         {func(f *fakeInstallation) { f.granted = map[string]string{"members": "read"} }, "acme/kb", []string{"metadata: read"}},
		"installation unreadable": {func(f *fakeInstallation) { delete(f.granted, "issues"); f.broken = true }, "acme/kb", []string{"not granted", "502"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeInstallation()
			tt.change(f)
			_, err := f.source(t, KBWrite, &bytes.Buffer{}).RepoToken(context.Background(), tt.repo)
			if err == nil {
				t.Fatal("want an error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			for _, r := range f.asked {
				if len(r.Permissions) == 0 || len(r.IDs) == 0 && !r.is(map[string]string{"metadata": "read"}) {
					t.Errorf("asked %+v: a token wider than the one refused", r)
				}
			}
		})
	}
}

// A client sends its own token to its own repository only.
func TestClientUsesTheTokenOfTheRepository(t *testing.T) {
	sent := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent[r.URL.Path] = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "acme", "kb", "main", func(context.Context) (string, error) { return "own", nil })
	c.Elsewhere = func(_ context.Context, repo string) (string, error) { return "for " + repo, nil }
	for path, want := range map[string]string{
		"/repos/acme/kb/pulls/1":   "Bearer own",
		"/repos/ACME/KB/pulls/1":   "Bearer own",
		"/search/issues":           "Bearer own",
		"/repos/acme/app/pulls/1":  "Bearer for acme/app",
		"/repos/acme/kb-2/pulls/1": "Bearer for acme/kb-2",
		"/repos/acme/app":          "Bearer for acme/app",
	} {
		if err := c.do(context.Background(), http.MethodGet, path, nil, nil); err != nil {
			t.Fatal(err)
		}
		if sent[path] != want {
			t.Errorf("%s: sent %q, want %q", path, sent[path], want)
		}
	}
}
