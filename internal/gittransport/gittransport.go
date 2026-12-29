// SPDX-License-Identifier: Apache-2.0

// Package gittransport guards every clone and fetch that go-git makes over HTTP: how much a
// server can send, where it can redirect to, and how long its errors are. Importing the
// package is enough, as go-git keeps one client per scheme for the whole process.
package gittransport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/Smana/runlore/internal/httpx"
)

// limits is how many bytes of each kind of response are read.
type limits struct{ refs, pack, errorBody int64 }

// defaults is well above what RunLore reads: manifests, application sources and Markdown.
// The list of branches and tags is held in memory, the pack is written to disk.
var defaults = limits{refs: 64 << 20, pack: 2 << 30, errorBody: 512}

// ErrTooLarge is the error of a clone or a fetch that went over a limit.
var ErrTooLarge = errors.New("the Git repository is too large for RunLore")

func init() {
	c := newClient(http.DefaultTransport, defaults)
	client.InstallProtocol("http", c)
	client.InstallProtocol("https", c)
	// git:// has neither encryption nor authentication, and nothing would limit it.
	client.InstallProtocol("git", nil)
}

func newClient(rt http.RoundTripper, l limits) transport.Transport {
	return githttp.NewClient(&http.Client{Transport: limited{rt, l}, CheckRedirect: checkRedirect})
}

// checkRedirect is httpx.DenyInternalRedirect, for a clone. A redirect within the host is
// always followed (a forge adds a missing ".git" this way), without a DNS lookup, because
// behind a proxy the name may not resolve. None goes from https to http: the credential
// would travel in clear.
func checkRedirect(req *http.Request, via []*http.Request) error {
	from := via[len(via)-1].URL
	if from.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %s (host %q)", req.URL.Scheme, req.URL.Hostname())
	}
	if from.Hostname() == req.URL.Hostname() {
		return nil // go-git itself stops after 10
	}
	return httpx.DenyInternalRedirect(req, via)
}

// limited cuts the body of an error, and fails the read of any other body past its limit.
type limited struct {
	http.RoundTripper
	limits
}

func (l limited) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := l.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	switch {
	case res.StatusCode >= http.StatusMultipleChoices:
		res.Body = readCloser{io.LimitReader(res.Body, l.errorBody), res.Body}
	case strings.HasSuffix(req.URL.Path, "/info/refs"):
		res.Body = readCloser{&capped{res.Body, l.refs, l.refs}, res.Body}
	default:
		res.Body = readCloser{&capped{res.Body, l.pack, l.pack}, res.Body}
	}
	return res, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

type capped struct {
	r           io.Reader
	left, limit int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, fmt.Errorf("%w: its server sent more than %d MiB", ErrTooLarge, c.limit>>20)
	}
	return n, err
}

// maxErrorText is the longest error text that ShortError and Shorten keep, in bytes.
const maxErrorText = 1000

// Shorten cuts the text of a Git error, part of which the server wrote.
func Shorten(s string) string {
	if len(s) <= maxErrorText {
		return s
	}
	return strings.ToValidUTF8(s[:maxErrorText], "") + "…"
}

// ShortError returns err with its text cut by Shorten.
func ShortError(err error) error {
	if err == nil {
		return nil
	}
	return shortError{err}
}

type shortError struct{ err error }

func (e shortError) Error() string { return Shorten(e.err.Error()) }
func (e shortError) Unwrap() error { return e.err }

// RemovePartialPacks deletes what a failed fetch downloaded into gitDir, which go-git leaves
// there. The caller makes sure that nothing else fetches into it.
func RemovePartialPacks(gitDir string) {
	partial, _ := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "tmp_pack_*"))
	for _, p := range partial {
		_ = os.Remove(p)
	}
}
