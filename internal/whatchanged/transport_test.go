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
	"sync/atomic"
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

// slowUploadPackTransport serves a valid info/refs advertisement and blocks on
// POST /git-upload-pack until r.Context() expires. That triggers go-git's
// upload_pack.go doRequest path, which wraps the timeout in
// plumbing.UnexpectedError (lacking Unwrap()).
type slowUploadPackTransport struct {
	uploadPackRequests atomic.Int32
	infoRefsRequests   atomic.Int32
}

const minimalInfoRefs = "001e# service=git-upload-pack\n" +
	"0000" +
	"004b1111111111111111111111111111111111111111 refs/heads/main\x00side-band-64k\n" +
	"0000"

func (s *slowUploadPackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "info/refs") {
		s.infoRefsRequests.Add(1)
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    r,
			Header:     http.Header{"Content-Type": {"application/x-git-upload-pack-advertisement"}},
			Body:       io.NopCloser(strings.NewReader(minimalInfoRefs)),
		}, nil
	}
	s.uploadPackRequests.Add(1)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// TestMirrorTimeoutPreservesDeadlineExceeded proves Bug 1: go-git's
// plumbing.UnexpectedError does not implement Unwrap(), so an HTTP clone
// timeout during git-upload-pack loses context.DeadlineExceeded unless wrapped
// back in.
func TestMirrorTimeoutPreservesDeadlineExceeded(t *testing.T) {
	old := client.Protocols["http"]
	defer client.InstallProtocol("http", old)
	tr := &slowUploadPackTransport{}
	client.InstallProtocol("http", githttp.NewClient(&http.Client{Transport: tr}))

	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("mirror Acquire", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, _, err := mc.Acquire(ctx, "http://git.invalid/org/repo.git", nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire timeout err = %v, want errors.Is(context.DeadlineExceeded)", err)
		}
	})

	t.Run("plain clone Remote", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := (&Differ{}).Remote(ctx, "http://git.invalid/org/repo.git", "a", "b", "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Remote timeout err = %v, want errors.Is(context.DeadlineExceeded)", err)
		}
	})
}

// TestCloneToDiskNoFallbackAfterDeadline proves Bug 2: once the caller ctx has
// expired, Differ.cloneToDisk must not fall back from mirror to plain clone (which
// would fail again or start a second download), while still falling back when the
// mirror is merely busy and the caller ctx has headroom.
func TestCloneToDiskNoFallbackAfterDeadline(t *testing.T) {
	t.Run("expired ctx skips fallback", func(t *testing.T) {
		old := client.Protocols["http"]
		defer client.InstallProtocol("http", old)
		tr := &slowUploadPackTransport{}
		client.InstallProtocol("http", githttp.NewClient(&http.Client{Transport: tr}))

		mc, err := NewMirrorCache(t.TempDir(), 10)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err = (&Differ{Mirrors: mc}).Remote(ctx, "http://git.invalid/org/repo.git", "a", "b", "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if got := tr.infoRefsRequests.Load(); got != 1 {
			t.Fatalf("info/refs requests = %d, want 1 (must not fall back to plain clone after deadline)", got)
		}
	})

	t.Run("busy mirror with headroom still falls back", func(t *testing.T) {
		src, v1, v2 := buildRepo(t)
		mc, err := NewMirrorCache(t.TempDir(), 10)
		if err != nil {
			t.Fatal(err)
		}
		// Hold the mirror lock so Acquire hits mirror busy after half the ctx deadline.
		e := mc.entry(mirrorKey(src))
		e.held <- struct{}{}
		defer e.unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		d, err := (&Differ{Mirrors: mc}).Remote(ctx, src, v1.String(), v2.String(), "apps/harbor")
		if err != nil {
			t.Fatalf("busy mirror with headroom should fall back to plain clone: %v", err)
		}
		if len(d.Files) != 1 {
			t.Fatalf("unexpected fallback diff: %v", paths(d.Files))
		}
	})
}
