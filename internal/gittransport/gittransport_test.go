// SPDX-License-Identifier: Apache-2.0

package gittransport

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
)

// gitServer serves one repository, which holds size random bytes, under any path that ends
// in ".git". It records the credentials of the last request.
func gitServer(t *testing.T, size int) (h http.Handler, password *string) {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	content := make([]byte, size)
	_, _ = rand.Read(content)
	if err := os.WriteFile(filepath.Join(dir, "data"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("data"); err != nil {
		t.Fatal(err)
	}
	who := &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}
	if _, err := wt.Commit("one", &git.CommitOptions{Author: who}); err != nil {
		t.Fatal(err)
	}
	ep, err := transport.NewEndpoint("file:///repo")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewServer(server.MapLoader{ep.String(): repo.Storer})
	password = new(string)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, *password, _ = r.BasicAuth()
		if !strings.Contains(r.URL.Path, ".git/") {
			http.NotFound(w, r)
			return
		}
		sess, err := srv.NewUploadPackSession(ep, nil)
		if err != nil {
			t.Error(err)
			return
		}
		refs, err := sess.AdvertisedReferencesContext(r.Context())
		if err != nil {
			t.Error(err)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			refs.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
			_ = refs.Encode(w)
			return
		}
		req := packp.NewUploadPackRequest()
		if err := req.Decode(r.Body); err != nil {
			t.Error(err)
			return
		}
		res, err := sess.UploadPack(r.Context(), req)
		if err != nil {
			t.Error(err)
			return
		}
		_ = res.Encode(w)
	}), password
}

// use makes c the client of the test, and puts the installed one back after it.
func use(t *testing.T, c transport.Transport) {
	t.Helper()
	old := client.Protocols["http"]
	t.Cleanup(func() {
		client.InstallProtocol("http", old)
		client.InstallProtocol("https", old)
	})
	client.InstallProtocol("http", c)
	client.InstallProtocol("https", c)
}

func clone(t *testing.T, url string, auth transport.AuthMethod) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := git.PlainCloneContext(ctx, filepath.Join(t.TempDir(), "clone"), false, &git.CloneOptions{URL: url, Auth: auth})
	return err
}

// Every scheme is served by the guarded client, or not at all.
func TestInstalled(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		if c := client.Protocols[scheme]; c == nil || c == githttp.DefaultClient {
			t.Errorf("%s uses go-git's own client", scheme)
		}
	}
	if err := clone(t, "git://127.0.0.1:1/t/repo.git", nil); err == nil || !strings.Contains(err.Error(), "unsupported scheme") {
		t.Errorf("git:// = %v, want it refused", err)
	}
}

func TestCloneWithinTheLimits(t *testing.T) {
	h, _ := gitServer(t, 100_000)
	srv := httptest.NewServer(h)
	defer srv.Close()

	if err := clone(t, srv.URL+"/t/repo.git", nil); err != nil {
		t.Fatalf("clone with the installed client: %v", err)
	}
	for name, l := range map[string]limits{
		"pack": {refs: 1 << 20, pack: 50_000, errorBody: 512},
		"refs": {refs: 100, pack: 1 << 20, errorBody: 512},
	} {
		use(t, newClient(http.DefaultTransport, l))
		if err := clone(t, srv.URL+"/t/repo.git", nil); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s over the limit = %v, want ErrTooLarge", name, err)
		}
	}
}

// A forge sends a client from one URL of a repository to another: the suffix, or TLS.
func TestRedirectWithinAHost(t *testing.T) {
	h, password := gitServer(t, 10)
	tls := httptest.NewTLSServer(h)
	defer tls.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/tls/"):
			http.Redirect(w, r, tls.URL+r.URL.String(), http.StatusMovedPermanently)
		case strings.HasPrefix(r.URL.Path, "/t/repo/"):
			http.Redirect(w, r, "/t/repo.git/"+strings.TrimPrefix(r.URL.String(), "/t/repo/"), http.StatusMovedPermanently)
		default:
			h.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	use(t, newClient(tls.Client().Transport, defaults))

	if err := clone(t, srv.URL+"/t/repo", &githttp.BasicAuth{Username: "u", Password: "pw"}); err != nil {
		t.Errorf("redirect to the .git suffix: %v", err)
	}
	if *password != "pw" {
		t.Error("the credential did not follow a redirect within the host")
	}
	if err := clone(t, srv.URL+"/tls/repo.git", nil); err != nil {
		t.Errorf("redirect to https: %v", err)
	}
}

func TestCheckRedirect(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		refused        bool
		keepsAuth      bool
	}{
		{"same host", "https://git.invalid/a/info/refs", "https://git.invalid/a.git/info/refs", false, true},
		{"same host to https", "http://git.invalid/a/info/refs", "https://git.invalid/a/info/refs", false, true},
		{"same host to http", "https://git.invalid/a/info/refs", "http://git.invalid/a/info/refs", true, false},
		{"other public host", "https://8.8.8.8/a/info/refs", "https://1.1.1.1/a/info/refs", false, false},
		{"other host to http", "https://8.8.8.8/a/info/refs", "http://1.1.1.1/a/info/refs", true, false},
		{"public to private", "https://8.8.8.8/a/info/refs", "https://10.0.0.1/a/info/refs", true, false},
		{"public to loopback", "http://8.8.8.8/a/info/refs", "http://127.0.0.1/a/info/refs", true, false},
		{"private to link-local", "http://10.0.0.1/a/info/refs", "http://169.254.1.1/a/info/refs", true, false},
		{"private to private", "http://10.0.0.1/a/info/refs", "http://10.0.0.2/a/info/refs", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := func(s string) *http.Request {
				u, err := url.Parse(s)
				if err != nil {
					t.Fatal(err)
				}
				return &http.Request{URL: u, Header: http.Header{"Authorization": {"Basic x"}}}
			}
			req := request(tc.to)
			err := checkRedirect(req, []*http.Request{request(tc.from)})
			if (err != nil) != tc.refused {
				t.Fatalf("checkRedirect = %v, want refused=%v", err, tc.refused)
			}
			if kept := req.Header.Get("Authorization") != ""; err == nil && kept != tc.keepsAuth {
				t.Errorf("credential kept = %v, want %v", kept, tc.keepsAuth)
			}
		})
	}
}

func TestErrorsStayShort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("access denied by policy 7 " + strings.Repeat("é", 100_000)))
	}))
	defer srv.Close()
	err := clone(t, srv.URL+"/t/repo.git", nil)
	if !errors.Is(err, transport.ErrAuthorizationFailed) || !strings.Contains(err.Error(), "access denied by policy 7") {
		t.Fatalf("err = %v, want what the server said", err)
	}
	if n := len(err.Error()); n > 1000 {
		t.Errorf("the error is %d bytes long", n)
	}

	long := ShortError(errors.Join(ErrTooLarge, errors.New("x"+strings.Repeat("é", 5000))))
	if s := long.Error(); len(s) > maxErrorText+len("…") || strings.ToValidUTF8(s, "") != s || !errors.Is(long, ErrTooLarge) {
		t.Errorf("ShortError = %d bytes, %q", len(s), s[:80])
	}
	if ShortError(nil) != nil {
		t.Error("ShortError(nil) is an error")
	}
}

func TestRemovePartialPacks(t *testing.T) {
	dir := t.TempDir()
	packs := filepath.Join(dir, "objects", "pack")
	if err := os.MkdirAll(packs, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tmp_pack_123", "pack-abc.pack", "pack-abc.idx"} {
		if err := os.WriteFile(filepath.Join(packs, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	RemovePartialPacks(dir)
	left, _ := filepath.Glob(filepath.Join(packs, "*"))
	if len(left) != 2 {
		t.Errorf("left %v, want the two finished files", left)
	}
}
