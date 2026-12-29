// SPDX-License-Identifier: Apache-2.0

package whatchanged

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/Smana/runlore/internal/gittransport"
)

// Both ways to clone, with a mirror and without, stay within the limits of gittransport.
func TestClonesUseTheGuardedTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/away/") {
			http.Redirect(w, r, "http://169.254.1.1"+r.URL.String(), http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(strings.Repeat("x", 100_000)))
	}))
	defer srv.Close()
	mirrors, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]*Differ{"clone": {}, "mirror": {Mirrors: mirrors}} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if _, err := d.Remote(ctx, srv.URL+"/away/repo.git", "a", "b", ""); err == nil || !strings.Contains(err.Error(), "link-local") {
			t.Errorf("%s: redirect = %v, want it refused", name, err)
		}
		if _, err := d.Remote(ctx, srv.URL+"/t/repo.git", "a", "b", ""); err == nil || len(err.Error()) > 1500 {
			t.Errorf("%s: want a short error", name)
		}
	}
	if s := (scrubbedError{errors.New("https://u:pw@host/" + strings.Repeat("x", 100_000))}).Error(); len(s) > 1500 || strings.Contains(s, "pw") {
		t.Errorf("scrubbedError is %d bytes long: %.60s", len(s), s)
	}
}

type tooLarge struct{ requests int }

func (s *tooLarge) RoundTrip(r *http.Request) (*http.Response, error) {
	s.requests++
	return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{}, Body: s}, nil
}
func (*tooLarge) Read([]byte) (int, error) { return 0, gittransport.ErrTooLarge }
func (*tooLarge) Close() error             { return nil }

var _ io.ReadCloser = (*tooLarge)(nil)

// A repository that is too large for the mirror is too large for a plain clone: it is not
// downloaded a second time.
func TestTooLargeIsNotClonedTwice(t *testing.T) {
	old := client.Protocols["http"]
	defer client.InstallProtocol("http", old)
	remote := &tooLarge{}
	client.InstallProtocol("http", githttp.NewClient(&http.Client{Transport: remote}))

	mirrors, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	_, err = (&Differ{Mirrors: mirrors}).Remote(t.Context(), "http://git.invalid/t/repo.git", "a", "b", "")
	if !errors.Is(err, gittransport.ErrTooLarge) || remote.requests != 1 {
		t.Errorf("err = %v after %d requests, want ErrTooLarge after 1", err, remote.requests)
	}
}

// A fetch that stops midway leaves its download behind, which nothing else removes.
func TestMirrorDropsPartialDownloads(t *testing.T) {
	src, _, _ := buildRepo(t)
	mirrors, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := mirrors.Acquire(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	partial := filepath.Join(mirrors.dir, mirrorKey(src), "objects", "pack", "tmp_pack_1")
	if err := os.WriteFile(partial, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(src, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mirrors.Acquire(t.Context(), src, nil); err == nil {
		t.Fatal("the fetch did not fail")
	}
	if _, err := os.Stat(partial); err == nil {
		t.Error("the partial download is still there")
	}
}
