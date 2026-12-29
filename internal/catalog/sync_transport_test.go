// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	gitcfg "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
)

// The first clone and every later fetch stay within the limits of gittransport, and a
// failed one leaves no partial download.
func TestSyncUsesTheGuardedTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/away/") {
			http.Redirect(w, r, "http://169.254.1.1"+r.URL.String(), http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/says/") {
			_ = pktline.NewEncoder(w).Encodef("ERR %s", strings.Repeat("x", 50_000))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(strings.Repeat("x", 100_000)))
	}))
	defer srv.Close()

	for _, branch := range []string{"main", strings.Repeat("a", 40)} {
		for _, cloned := range []bool{false, true} {
			s := &Syncer{URL: initBareUpstream(t), Dir: t.TempDir(), Log: testLogger()}
			partial := filepath.Join(s.Dir, ".git", "objects", "pack", "tmp_pack_1")
			sync := func(path string) error {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				s.URL, s.Branch = srv.URL+path, branch
				if cloned {
					repo, err := git.PlainOpen(s.Dir)
					if err != nil {
						t.Fatal(err)
					}
					cfg, err := repo.Config()
					if err != nil {
						t.Fatal(err)
					}
					cfg.Remotes["origin"] = &gitcfg.RemoteConfig{Name: "origin", URLs: []string{s.URL}}
					if err := repo.SetConfig(cfg); err != nil {
						t.Fatal(err)
					}
				}
				_, _, err := s.Sync(ctx)
				return err
			}
			if cloned {
				if _, _, err := s.Sync(t.Context()); err != nil {
					t.Fatal(err)
				}
				_ = os.MkdirAll(filepath.Dir(partial), 0o700)
				if err := os.WriteFile(partial, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := sync("/away/repo.git"); err == nil || !strings.Contains(err.Error(), "link-local") {
				t.Errorf("branch %s, cloned %v: redirect = %v, want it refused", branch, cloned, err)
			}
			for _, path := range []string{"/t/repo.git", "/says/repo.git"} {
				if err := sync(path); err == nil || len(err.Error()) > 1500 {
					t.Errorf("branch %s, cloned %v: want a short error for %s", branch, cloned, path)
				}
			}
			if _, err := os.Stat(partial); err == nil {
				t.Errorf("branch %s: the partial download is still there", branch)
			}
		}
	}
}
