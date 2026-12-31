// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/forge/github"
)

// scopedGitHub hands out installation tokens and records with which one each call came.
type scopedGitHub struct {
	repos  []string // "owner/name"; the id is the index plus one
	tokens []scope
	calls  map[string]scope // the last call on each path
}

type scope struct {
	Permissions map[string]string `json:"permissions"`
	IDs         []int             `json:"repository_ids"`
}

func (g *scopedGitHub) start(t *testing.T, cfg *config.Config) {
	t.Helper()
	g.repos, g.calls = []string{"acme/kb", "acme/app", "acme/gitops"}, map[string]scope{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			var s scope
			if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
				t.Errorf("a token request that names no permission: %v", err)
			}
			g.tokens = append(g.tokens, s)
			_, _ = fmt.Fprintf(w, `{"token":"t%d","expires_at":"2099-01-01T00:00:00Z"}`, len(g.tokens)-1)
			return
		}
		var n int
		if _, err := fmt.Sscanf(r.Header.Get("Authorization"), "Bearer t%d", &n); err != nil {
			t.Errorf("%s: no installation token", r.URL.Path)
			return
		}
		if i := slices.Index(g.repos, strings.TrimPrefix(r.URL.Path, "/repos/")); i >= 0 && len(g.tokens[n].Permissions) == 1 {
			_, _ = fmt.Fprintf(w, `{"id":%d}`, i+1)
			return
		}
		g.calls[r.URL.Path] = g.tokens[n]
		if strings.HasSuffix(r.URL.Path, "/files") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`{"state":"open"}`))
	}))
	t.Cleanup(srv.Close)
	cfg.Forge.GitHubAPIURL = srv.URL
}

func (s scope) is(p github.Permissions, ids ...int) bool {
	return maps.Equal(s.Permissions, p) && slices.Equal(s.IDs, ids)
}

// Each use of the forge's GitHub App gets a token for what it does, where it does it.
func TestForgeTokensAreNarrow(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		use  func(t *testing.T, cfg *config.Config)
		path string // the call to look at; empty for the last token
		want github.Permissions
		ids  []int
	}{
		"what writes to the KB": {use: func(t *testing.T, cfg *config.Config) {
			if _, err := BuildForgeTokenSource(cfg, discardLog())(ctx); err != nil {
				t.Fatal(err)
			}
		}, want: github.KBWrite, ids: []int{1}},
		"a clone": {use: func(t *testing.T, cfg *config.Config) {
			if _, err := BuildCloneTokenSource(cfg, discardLog())(ctx); err != nil {
				t.Fatal(err)
			}
		}, want: github.CloneRead},
		"what_changed": {use: func(t *testing.T, cfg *config.Config) {
			if _, err := buildGitOpsDiffer(cfg, discardLog()).TokenSource(ctx, "https://github.com/acme/gitops.git"); err != nil {
				t.Fatal(err)
			}
		}, want: github.CloneRead},
		"a pull request of the KB": {use: func(t *testing.T, cfg *config.Config) {
			if _, err := buildGitHubClient(cfg, discardLog()).IsPROpen(ctx, 7); err != nil {
				t.Fatal(err)
			}
		}, path: "/repos/acme/kb/pulls/7", want: github.KBWrite, ids: []int{1}},
		"the pull request of a fix": {use: func(t *testing.T, cfg *config.Config) {
			if _, err := buildGitHubClient(cfg, discardLog()).PullSummary(ctx, "acme/app", 3); err != nil {
				t.Fatal(err)
			}
		}, path: "/repos/acme/app/pulls/3/files", want: github.PullRead},
		"revert_pr with the forge's App": {use: func(t *testing.T, cfg *config.Config) {
			cfg.Actions.RevertPR = config.RevertPRPolicy{Enabled: true, ReuseForgeCredentials: true}
			readRevertBranch(t, cfg)
		}, path: "/repos/acme/gitops/git/ref/heads/runlore/revert-x", want: github.RevertWrite, ids: []int{3}},
		"revert_pr with its own App": {use: func(t *testing.T, cfg *config.Config) {
			cfg.Actions.RevertPR = config.RevertPRPolicy{Enabled: true, Forge: &config.RevertPRForge{
				Provider: "github", GitHubAPIURL: cfg.Forge.GitHubAPIURL, GitHubApp: cfg.Forge.GitHubApp}}
			cfg.Forge.GitHubApp = config.GitHubApp{}
			readRevertBranch(t, cfg)
		}, path: "/repos/acme/gitops/git/ref/heads/runlore/revert-x", want: github.RevertWrite, ids: []int{3}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, g := forgeConfigured(t), &scopedGitHub{}
			g.start(t, cfg)
			tt.use(t, cfg)
			got := g.tokens[len(g.tokens)-1]
			if tt.path != "" {
				got = g.calls[tt.path]
			}
			if !got.is(tt.want, tt.ids...) {
				t.Errorf("token %+v, want %v on repositories %v", got, tt.want, tt.ids)
			}
		})
	}
}

func readRevertBranch(t *testing.T, cfg *config.Config) {
	t.Helper()
	rf, err := BuildRevertForge(cfg, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rf.BranchHead(context.Background(), "acme/gitops", "runlore/revert-x"); err != nil {
		t.Fatal(err)
	}
}
