// SPDX-License-Identifier: Apache-2.0

// Package whatchanged produces the "what changed" delta between two GitOps
// revisions: a path-scoped unified diff (the actual landed change). It is the
// differentiating core of RunLore's investigation spine.
package whatchanged

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/Smana/runlore/internal/gittransport"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// providersFileDiff aliases the contract type for readable call sites/tests.
type providersFileDiff = providers.FileDiff

// Differ computes path-scoped diffs between Git revisions.
type Differ struct {
	// TokenSource yields the forge credential for HTTPS clone auth in
	// Remote/RemoteFromParent — a minted GitHub App installation token, a GitLab
	// access token. It receives the effective clone URL (after any SSH→HTTPS
	// rewrite) so multi-org callers can pick the right installation per repo, and
	// is called once per clone so a short-lived (~1h) installation token stays
	// fresh across a long-running agent. Returning ("", nil) proceeds
	// unauthenticated; nil disables auth (e.g. public or local repos).
	TokenSource func(ctx context.Context, cloneURL string) (string, error)
	// TokenHost, when non-empty, confines the TokenSource credential to clones of
	// that exact host — a forge credential is only valid for (and must only be
	// sent to) the forge it came from. A clone of any other host proceeds
	// unauthenticated, so a github.com token can never leak to, say,
	// attacker.example. Both callers set it: source_diff because its clone URLs
	// are model-chosen across the whole allowlist, what_changed because a GitOps
	// repoURL is cluster state and names any host its author likes.
	//
	// Empty attaches the credential to EVERY clone. That is the correct default
	// only for a Differ with no credential at all; a caller that sets TokenSource
	// and leaves this empty has an unconfined credential.
	TokenHost string
	// TokenOverHTTP lets the credential travel unencrypted. Set only when the
	// operator's own forge URL is http: a GitOps repoURL alone never decides it.
	TokenOverHTTP bool
	// SSHRewriteHost names the ONE host whose SSH clone URLs may be rewritten to
	// their HTTPS equivalent (see effectiveCloneURL). It must be the host the
	// TokenSource credential belongs to. Empty (the default) disables the rewrite
	// entirely — fail closed — so a Differ that does not know where its credential
	// is valid never turns an SSH URL into a live HTTPS request.
	//
	// It is a separate field from TokenHost because it answers a different
	// question — whether a rewrite HAPPENS, not whether the credential may be
	// carried — and the two have different defaults: source_diff confines its
	// credential but arms no rewrite, because sourcerepo.Allowlist.Match already
	// emits HTTPS. what_changed sets both, to the same host. Keeping them apart
	// also keeps the rewrite's own check honest: it must refuse a foreign host on
	// its own terms, so that an SSH repoURL toward attacker.example dies at
	// go-git's "invalid auth method" without a request ever being formed, rather
	// than becoming an anonymous HTTPS request that TokenHost merely declined to
	// authenticate.
	SSHRewriteHost string
	// Mirrors, when set, backs clones with a persistent per-repo bare mirror
	// (incremental fetch, shared across investigations). nil ⇒ full clone per
	// call, exactly as before. Mirror errors fall back to clone-per-call.
	Mirrors *MirrorCache
}

// Local diffs two revisions in an already-cloned repository at path. ctx bounds the
// (potentially expensive) patch computation so a caller deadline is honored.
func (d *Differ) Local(ctx context.Context, path, fromRev, toRev, scope string) (providers.Diff, error) {
	repo, err := git.PlainOpen(path)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("open %s: %w", path, err)
	}
	return diffRevisions(ctx, repo, fromRev, toRev, scope)
}

// diffRevisions resolves two revisions and returns their path-scoped diff.
func diffRevisions(ctx context.Context, repo *git.Repository, fromRev, toRev, scope string) (providers.Diff, error) {
	from, err := resolveCommit(repo, fromRev)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("resolve %q: %w", fromRev, err)
	}
	to, err := resolveCommit(repo, toRev)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("resolve %q: %w", toRev, err)
	}
	return diffCommits(ctx, from, to, scope)
}

// diffCommits returns the path-scoped unified diff between two commits.
// scope is a path prefix matched on segment boundaries; "" includes every file.
// ctx cancels the diff computation (a large-tree Patch can be slow).
func diffCommits(ctx context.Context, from, to *object.Commit, scope string) (providers.Diff, error) {
	patch, err := from.PatchContext(ctx, to)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("patch: %w", err)
	}
	scope = cleanScope(scope)
	out := coveredBy(from, to)
	out.Masked = &redact.Learned{}
	// Every file is masked before any is rendered: a value learned from the last
	// one is removed from the first.
	var files []maskedFile
	for _, fp := range patch.FilePatches() {
		if underScope(filePatchPath(fp), scope) {
			files = append(files, maskFile(fp, out.Masked))
		}
	}
	for _, f := range files {
		text, err := f.render(out.Masked)
		if err != nil {
			return providers.Diff{}, err
		}
		out.Files = append(out.Files, providers.FileDiff{Path: f.path, Patch: text})
	}
	return out, nil
}

// coveredBy is the empty Diff for the commits from..to.
func coveredBy(from, to *object.Commit) providers.Diff {
	return providers.Diff{
		FromRev: from.Hash.String(),
		ToRev:   to.Hash.String(),
		When:    to.Committer.When,
		Single:  len(to.ParentHashes) == 1 && to.ParentHashes[0] == from.Hash,
	}
}

// cleanScope turns a path as a GitOps object writes it ("./apps/web", "apps/web/")
// into the form Git names files by. The repository root is "".
func cleanScope(scope string) string {
	return strings.TrimPrefix(path.Clean("/"+scope), "/")
}

// underScope reports whether path is within scope, matching on path-segment
// boundaries so "apps/harbor" does not also match a sibling like
// "apps/harbor-staging". Empty scope matches everything.
func underScope(path, scope string) bool {
	if scope == "" {
		return true
	}
	return path == scope || strings.HasPrefix(path, scope+"/")
}

func resolveCommit(repo *git.Repository, rev string) (*object.Commit, error) {
	h, err := repo.ResolveRevision(plumbing.Revision(rev))
	if err != nil {
		return nil, err
	}
	return repo.CommitObject(*h)
}

// filePatchPath returns the post-change path (or pre-change path for deletions).
func filePatchPath(fp diff.FilePatch) string {
	from, to := fp.Files()
	if to != nil {
		return to.Path()
	}
	if from != nil {
		return from.Path()
	}
	return ""
}

// singleFilePatch adapts one FilePatch to the diff.Patch interface so a single
// file can be rendered on its own.
type singleFilePatch struct{ fp diff.FilePatch }

func (p singleFilePatch) FilePatches() []diff.FilePatch { return []diff.FilePatch{p.fp} }
func (p singleFilePatch) Message() string               { return "" }

// auth builds the clone auth method for cloneURL from a freshly-minted forge
// credential. Returns (nil, nil) when no token source is configured, it yields
// an empty token (public/local repos), cloneURL is http and TokenOverHTTP is not
// set, or TokenHost is set and cloneURL's host does not match it — in which case the clone proceeds unauthenticated so the
// credential is never transmitted to a host it is not valid for. A token-source
// error is surfaced so a private same-host clone fails loudly instead of
// silently attempting unauthenticated access.
//
// The off-host branch returns BEFORE calling TokenSource, so a foreign clone URL
// does not even cause a credential to be minted. cloneToDisk passes the
// EFFECTIVE clone URL (see effectiveCloneURL), so the host authorized here is
// always the host dialled.
func (d *Differ) auth(ctx context.Context, cloneURL string) (transport.AuthMethod, error) {
	if d.TokenSource == nil {
		return nil, nil
	}
	if d.TokenHost != "" && hostOf(cloneURL) != d.TokenHost {
		return nil, nil // token is scoped to TokenHost; do not leak it elsewhere
	}
	if u, err := url.Parse(cloneURL); err == nil && u.Scheme == "http" && !d.TokenOverHTTP {
		return nil, nil
	}
	tok, err := d.TokenSource(ctx, cloneURL)
	if err != nil {
		return nil, fmt.Errorf("clone auth token: %w", err)
	}
	if tok == "" {
		return nil, nil
	}
	return &http.BasicAuth{Username: "x-access-token", Password: tok}, nil
}

// cloneToDisk clones url into a temporary on-disk repository and returns it with a
// cleanup func. Cloning to disk — NOT memory.NewStorage — bounds heap to the
// working set: an in-memory clone holds the entire object store in the heap, which
// for a large monorepo reached ~1.3GB and OOM-killed the agent (observed via the
// inuse_space heap profile: go-git MemoryObject.Write = 90% of heap). ctx aborts a
// hung remote (a stalled HTTPS clone would otherwise block the queue worker
// indefinitely); a cancelled clone returns a context error via %w.
//
// When ctx carries a clone cache (see WithCloneCache), a repo is cloned at most once
// per batch: a cache hit returns the shared clone with a no-op cleanup (the cache
// owns the temp dir and removes it on close). Without a cache, the caller owns the
// returned cleanup, as before.
//
// An SSH rawURL is rewritten to its HTTPS equivalent first (see
// effectiveCloneURL); every downstream key — clone cache, mirror dir, auth host
// check — is derived from that ONE effective URL, so the URL authorized is
// always the URL dialled. Keys are the effective URL verbatim, not a canonical
// form: two spellings of one repo share a clone only when they rewrite to the
// same bytes, and case or a ".git" suffix is enough to keep them apart.
func (d *Differ) cloneToDisk(ctx context.Context, rawURL string) (*git.Repository, func(), error) {
	noop := func() {}
	url := d.effectiveCloneURL(rawURL)
	cc := cacheFrom(ctx)
	if cc != nil {
		if repo, ok := cc.get(url); ok {
			return repo, noop, nil // reuse — the cache owns cleanup
		}
	}
	auth, err := d.auth(ctx, url)
	if err != nil {
		return nil, noop, err
	}
	if d.Mirrors != nil {
		if repo, release, merr := d.Mirrors.Acquire(ctx, url, auth); merr == nil {
			if cc != nil {
				winner, kept := cc.putShared(url, repo, release)
				if !kept {
					release() // another goroutine won the race; drop our lock
				}
				return winner, noop, nil
			}
			return repo, release, nil
		} else if errors.Is(merr, gittransport.ErrTooLarge) || ctx.Err() != nil {
			return nil, noop, wrapCtxErr(ctx, merr) // a plain clone would download as much again, or the deadline already passed
		}
		// fall through: a broken mirror must never break what_changed
	}
	dir, err := os.MkdirTemp("", "runlore-clone-")
	if err != nil {
		return nil, noop, fmt.Errorf("temp dir: %w", err)
	}
	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{URL: url, Auth: auth, NoCheckout: true})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, noop, scrubbedError{fmt.Errorf("clone %s: %w", url, wrapCtxErr(ctx, err))}
	}
	if cc != nil {
		winner, kept := cc.put(url, repo, dir)
		if !kept {
			_ = os.RemoveAll(dir) // a concurrent diff cloned the same url first
		}
		return winner, noop, nil // cache owns cleanup
	}
	return repo, func() { _ = os.RemoveAll(dir) }, nil
}

// urlUserinfoRE matches the "user:password@" of a URL.
var urlUserinfoRE = regexp.MustCompile(`://[^/\s"']*@`)

// ScrubURLs removes the userinfo, where a credential sits, from every URL in s.
func ScrubURLs(s string) string { return urlUserinfoRE.ReplaceAllString(s, "://") }

// scrubbedError is a Git error whose text is short and quotes no URL credential.
type scrubbedError struct{ err error }

func (e scrubbedError) Error() string { return gittransport.Shorten(ScrubURLs(e.err.Error())) }
func (e scrubbedError) Unwrap() error { return e.err }

// effectiveCloneURL returns the URL cloneToDisk should actually clone.
//
// A GitOps engine's spec.source.repoURL is very often an SSH URL
// ("git@github.com:org/repo.git") because the engine itself authenticates with a
// deploy key. RunLore holds no SSH credential at all — auth only ever produces
// HTTP basic auth from a forge token — so go-git's SSH transport rejected every
// one of those clones with "invalid auth method", and what_changed / source_diff
// silently produced no change correlation for ANY object (RunLore #495).
// Rewriting to HTTPS lets the forge token authenticate the very same repository;
// the installation/token still scopes what may be read, so this grants no access
// the operator had not already granted.
//
// The rewrite fires only toward SSHRewriteHost — the host the credential is for,
// compared on an ASCII-only host so the comparison cannot disagree with the host
// net/http will dial (see sshToHTTPS) — and only when there is a credential at
// all. That confinement is load-bearing and is NOT made redundant by TokenHost.
// TokenHost decides whether a request carries the credential; this decides
// whether the request is made at all. Without this check,
// "repoURL: ssh://git@attacker.example/x" — cluster state, chosen by anyone who
// can create an Application — would become a live HTTPS request to
// attacker.example that merely happened to be unauthenticated, instead of dying
// at "invalid auth method" with nothing transmitted. Do not "simplify" the host
// check away on the grounds that the token is confined elsewhere.
//
// With no TokenSource (public or local repos) the raw SSH URL is kept so go-git's
// default SSH-agent path remains available — rewriting it would trade a working
// clone for an unauthenticated HTTPS 401.
func (d *Differ) effectiveCloneURL(rawURL string) string {
	if d.TokenSource == nil || d.SSHRewriteHost == "" {
		return rawURL // no credential, or no host it is known to be valid for
	}
	httpsURL, ok := sshToHTTPS(rawURL)
	if !ok || hostOf(httpsURL) != d.SSHRewriteHost {
		return rawURL // not SSH, or SSH toward a host this credential is not for
	}
	return httpsURL
}

// sshToHTTPS rewrites an SSH clone URL to its HTTPS equivalent — both the
// scp-style "git@host:org/repo.git" and the "ssh://git@host[:port]/org/repo.git"
// spellings become "https://host/org/repo.git". ok is false for anything that is
// not an SSH endpoint (https, http, git://, a local path), leaving the caller's
// URL untouched.
//
// SECURITY. The host is taken from go-git's OWN endpoint parser, the same one
// that would have resolved the raw URL, so the rewrite can never redirect a
// clone to a host the raw URL did not already designate — including the
// "ssh://git@good.example@evil.example/x" shape, where the real host is
// evil.example under RFC 3986 and stays evil.example here. SSH userinfo and port
// are DROPPED rather than carried across: neither means anything over HTTPS, and
// carrying userinfo would let a crafted URL smuggle credentials into the
// rewritten URL's authority.
//
// The host must also be pure ASCII. Every host comparison in this package goes
// through hostOf, which lowercases with strings.ToLower — Unicode SIMPLE case
// mapping — while net/http resolves the very same URL through
// idna.Lookup.ToASCII. The two disagree on non-ASCII input, which puts the
// authorization check on the wrong side of the disagreement: ToLower maps U+0130
// ('İ') to 'i', so "gİthub.com" reads as "github.com" to effectiveCloneURL while
// net/http dials the separately registrable "xn--github-qyd.com" — an attacker
// registers it, serves a valid cert, and reads the App token off the
// Authorization header. Refusing non-ASCII hosts kills the whole class
// (homoglyphs, fullwidth forms, ZWSP, soft hyphen), not the one rune;
// internal/sourcerepo's allowlist refuses them for the same reason, see
// firstDisallowedRepoChar there.
//
// A rewrite is then either FAITHFUL or does not happen: the result must parse
// back to the same host — up to ASCII case, since this comparison is EqualFold —
// and the byte-identical path it was built from. An SSH path is opaque
// bytes while an HTTPS path is not, so the path half of that round trip refuses a
// '?' or '#' that would silently become a query or fragment, and percent-encoded
// traversal ("%2e%2e") that a literal ".." scan misses. The host half is the
// credential guard: "git@github.com@evil.example:org/repo.git" is one host to
// go-git's scp syntax (which takes the FIRST '@' as userinfo, then fails) and a
// different one to RFC 3986 (which takes the LAST), so an unchecked rewrite would
// turn a URL that could not clone at all into a working clone of evil.example
// with "github.com" demoted to userinfo — and the caller's host check, reading
// the host as "github.com", would authorize the rewrite AND the credential.
// Because the authority is built as exactly ep.Host, userinfo can only appear in
// the result when ep.Host itself holds an '@', which this same check rejects.
//
// Refusal costs nothing — the caller simply keeps the raw URL.
func sshToHTTPS(rawURL string) (string, bool) {
	ep, err := transport.NewEndpoint(strings.TrimSpace(rawURL))
	if err != nil || ep.Protocol != "ssh" || ep.Host == "" || !isASCII(ep.Host) {
		return "", false
	}
	repoPath := strings.TrimPrefix(ep.Path, "/")
	if repoPath == "" || slices.Contains(strings.Split(repoPath, "/"), "..") {
		return "", false
	}
	out := "https://" + ep.Host + "/" + repoPath
	u, perr := url.Parse(out)
	if perr != nil || u.Path != "/"+repoPath || !strings.EqualFold(u.Host, ep.Host) {
		return "", false
	}
	return out, true
}

// isASCII reports whether s is free of bytes outside 7-bit ASCII. It is the
// host-side guard in sshToHTTPS: see that function's comment for why a non-ASCII
// host makes strings.ToLower and idna.Lookup.ToASCII disagree about which host is
// being named.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// hostOf returns the lowercased host of an https/http/ssh clone URL, or "" for
// a local path or an unparseable/hostless URL.
//
// Both callers use it for an AUTHORIZATION decision, so a non-ASCII host is
// refused here rather than at either call site.
//
// strings.ToLower is Unicode simple case mapping; net/http resolves the same host
// through idna.Lookup.ToASCII, and the two disagree. ToLower maps U+0130 to plain
// 'i', so "gİthub.com" reads as "github.com" here while the request is dialled at
// the separately registrable "xn--github-qyd.com". A host that compares equal to
// TokenHost and resolves elsewhere is precisely how an installation token reaches
// a stranger.
//
// sshToHTTPS already refuses the class on the rewrite path, and that was mistaken
// for sufficient: an https:// repoURL never passes through it, so
// "https://gİthub.com/org/repo.git" — cluster state anyone with Application create
// can set — folded to the configured host, collected the token and dialled the
// punycode one. Refusing here closes both paths with one check, and a "" host
// never equals a non-empty TokenHost, so the failure is a withheld credential
// rather than a misdirected one.
func hostOf(cloneURL string) string {
	u, err := url.Parse(cloneURL)
	if err != nil {
		return ""
	}
	h := u.Hostname()
	for i := 0; i < len(h); i++ {
		if h[i] >= 0x80 {
			return ""
		}
	}
	return strings.ToLower(h)
}

// Remote clones url to disk (auth via the installation token when set) and diffs
// two revisions. The source may be a remote HTTPS URL or a local path. ctx bounds
// the clone + patch.
func (d *Differ) Remote(ctx context.Context, url, fromRev, toRev, scope string) (providers.Diff, error) {
	repo, cleanup, err := d.cloneToDisk(ctx, url)
	if err != nil {
		return providers.Diff{}, err
	}
	defer cleanup()
	return diffRevisions(ctx, repo, fromRev, toRev, scope)
}

// diffAgainstFirstParent returns the path-scoped diff of the change introduced by
// commit to (to against its first parent). A root commit (no parent) yields an
// empty diff.
func diffAgainstFirstParent(ctx context.Context, to *object.Commit, scope string) (providers.Diff, error) {
	if to.NumParents() == 0 {
		return providers.Diff{}, nil // root commit: nothing to diff against
	}
	from, err := to.Parent(0)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("parent of %s: %w", to.Hash, err)
	}
	return diffCommits(ctx, from, to, scope)
}

// RemoteFromParent clones url and returns the path-scoped diff of the change
// introduced by rev (rev against its first parent). A root commit (no parent)
// yields an empty diff. ctx bounds the clone + patch.
func (d *Differ) RemoteFromParent(ctx context.Context, url, rev, scope string) (providers.Diff, error) {
	repo, cleanup, err := d.cloneToDisk(ctx, url)
	if err != nil {
		return providers.Diff{}, err
	}
	defer cleanup()
	to, err := resolveCommit(repo, rev)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("resolve %q: %w", rev, err)
	}
	return diffAgainstFirstParent(ctx, to, scope)
}

// ForChange resolves the diff for a detected Change by cloning its source repo
// and scoping to the workload's path. With both revisions it diffs FromRev..ToRev;
// with only ToRev it diffs the change introduced by ToRev (against its parent).
// ctx bounds the clone + patch so a caller deadline (per-investigation timeout)
// aborts a hung remote.
//
// When the forward range holds no change to the resource's path it falls back to
// the newest commit that actually touched the path. This matters on a Flux
// health-check failure: Flux applies the manifest (advancing lastAppliedRevision to
// the breaking commit) and only then fails the health gate, so the change is at/behind
// the applied revision — diffing forward from it misses it entirely (RunLore #239).
func (d *Differ) ForChange(ctx context.Context, c providers.Change) (providers.Diff, error) {
	if c.ToRev == "" {
		return providers.Diff{}, fmt.Errorf("change %s/%s: missing to revision", c.Workload.Namespace, c.Workload.Name)
	}
	var (
		diff providers.Diff
		err  error
	)
	if c.FromRev == "" {
		diff, err = d.RemoteFromParent(ctx, c.Source.RepoURL, c.ToRev, c.Source.Path)
	} else {
		diff, err = d.Remote(ctx, c.Source.RepoURL, c.FromRev, c.ToRev, c.Source.Path)
	}
	if err != nil {
		return diff, err
	}
	// RemoteLastPathChange is a no-op for an empty path, so no guard needed here.
	if len(diff.Files) == 0 {
		fb, ferr := d.RemoteLastPathChange(ctx, c.Source.RepoURL, c.ToRev, c.Source.Path)
		if ferr != nil {
			return diff, fmt.Errorf("last change to %s: %w", c.Source.Path, ferr)
		}
		if len(fb.Files) > 0 {
			return fb, nil
		}
	}
	return diff, nil
}

// CommitTime clones url (via the batch clone cache when present) and returns the
// committer timestamp of rev. This is the time the change actually landed in Git —
// the anchor for aligning a GitOps Change against kube_events / pod-log timestamps
// (RunLore B1: Change.When was never populated for Flux). A zero time + error is
// returned when rev can't be resolved; callers fall back to a status timestamp.
func (d *Differ) CommitTime(ctx context.Context, url, rev string) (time.Time, error) {
	if rev == "" {
		return time.Time{}, errors.New("commit time: empty revision")
	}
	repo, cleanup, err := d.cloneToDisk(ctx, url)
	if err != nil {
		return time.Time{}, err
	}
	defer cleanup()
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return time.Time{}, fmt.Errorf("resolve %q: %w", rev, err)
	}
	return c.Committer.When, nil
}

// RemoteLastPathChange clones url and returns the path-scoped diff of the newest
// commit reachable from atRev that actually modified scope, against its first parent.
// It is ForChange's fallback when the forward range holds no change to scope (see
// RunLore #239). Returns an empty diff when scope is empty, no ancestor of atRev
// touches scope, or the touching commit is a root commit (no parent).
func (d *Differ) RemoteLastPathChange(ctx context.Context, url, atRev, scope string) (providers.Diff, error) {
	scope = cleanScope(scope)
	if scope == "" {
		return providers.Diff{}, nil
	}
	repo, cleanup, err := d.cloneToDisk(ctx, url)
	if err != nil {
		return providers.Diff{}, err
	}
	defer cleanup()
	return lastPathChange(ctx, repo, atRev, scope)
}

// Revision is one in-window commit on a source repo: its SHA and committer time.
// It is the unit RevisionsInWindow returns, letting a GitOpsProvider emit one Change
// per in-window revision instead of only the current applied/synced one (RunLore G3).
type Revision struct {
	SHA  string
	When time.Time
}

// MaxWindowRevisions caps how many in-window revisions a single GitOps object
// (Flux Kustomization / Argo CD Application) emits (G3). It bounds the "what changed"
// output so a wide window on a busy monorepo can't flood the model with hundreds of
// Changes. Shared by the flux and argocd providers, which pass it to RevisionsInWindow.
const MaxWindowRevisions = 10

// RevisionsInWindow clones url and returns the commits reachable from atRev whose
// committer time falls within w, optionally scoped to a path, newest-first and
// capped at max. It is what lets Changes honor a TimeWindow: instead of surfacing
// only the current applied/synced revision, a provider can enumerate every revision
// that landed in the window and emit a Change per one.
//
// Bounded on purpose (G3 is SAFETY MEDIUM — it changes what "what changed" surfaces
// to the model): the walk stops once max revisions are collected OR once history
// predates w.Start, so a wide window on a busy monorepo can't explode the output.
// A zero-valued window (w.Start.IsZero() && w.End.IsZero()) returns nil so callers
// fall back to their single-revision behavior. max<=0 also returns nil.
func (d *Differ) RevisionsInWindow(ctx context.Context, url, atRev, scope string, w providers.TimeWindow, maxRevs int) ([]Revision, error) {
	if maxRevs <= 0 || (w.Start.IsZero() && w.End.IsZero()) {
		return nil, nil
	}
	repo, cleanup, err := d.cloneToDisk(ctx, url)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return revisionsInWindow(repo, atRev, scope, w, maxRevs)
}

// revisionsInWindow walks history from atRev newest-first (committer-time order),
// keeping commits within [w.Start, w.End] until max are collected or history predates
// the window. Because the walk is committer-time ordered, once a commit is older than
// w.Start no later one can be in-window, so the walk short-circuits — keeping it cheap.
func revisionsInWindow(repo *git.Repository, atRev, scope string, w providers.TimeWindow, maxRevs int) ([]Revision, error) {
	from, err := resolveCommit(repo, atRev)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", atRev, err)
	}
	scope = cleanScope(scope)
	opts := &git.LogOptions{From: from.Hash, Order: git.LogOrderCommitterTime}
	if scope != "" {
		opts.PathFilter = func(p string) bool { return underScope(p, scope) }
	}
	iter, err := repo.Log(opts)
	if err != nil {
		return nil, fmt.Errorf("log %s: %w", scope, err)
	}
	defer iter.Close()
	var out []Revision
	for len(out) < maxRevs {
		c, err := iter.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, fmt.Errorf("log %s: %w", scope, err)
		}
		t := c.Committer.When
		if !w.Start.IsZero() && t.Before(w.Start) {
			break // committer-time ordered: everything older is also out of window
		}
		if !w.End.IsZero() && t.After(w.End) {
			continue // newer than the window (rare with clock skew) — skip, keep walking
		}
		out = append(out, Revision{SHA: c.Hash.String(), When: t})
	}
	return out, nil
}

// lastPathChange returns the diff of the newest commit, in the history of atRev,
// that made scope what it is at atRev, against its first parent. It follows history
// the way "git log -- scope" does: at a merge that kept one side's version of scope,
// only that side is followed, so a change the merge discarded is never reported.
func lastPathChange(ctx context.Context, repo *git.Repository, atRev, scope string) (providers.Diff, error) {
	c, err := resolveCommit(repo, atRev)
	if err != nil {
		return providers.Diff{}, fmt.Errorf("resolve %q: %w", atRev, err)
	}
walk:
	for {
		if err := ctx.Err(); err != nil {
			return providers.Diff{}, fmt.Errorf("log %s: %w", scope, err)
		}
		at, err := pathHash(c, scope)
		if err != nil {
			return providers.Diff{}, fmt.Errorf("log %s: %w", scope, err)
		}
		for i := range c.NumParents() {
			parent, err := c.Parent(i)
			if err != nil {
				return providers.Diff{}, fmt.Errorf("parent of %s: %w", c.Hash, err)
			}
			before, err := pathHash(parent, scope)
			if err != nil {
				return providers.Diff{}, fmt.Errorf("log %s: %w", scope, err)
			}
			if before == at {
				c = parent
				continue walk
			}
		}
		return diffAgainstFirstParent(ctx, c, scope)
	}
}

// pathHash is the object scope names in c's tree, or the zero hash when c has none.
func pathHash(c *object.Commit, scope string) (plumbing.Hash, error) {
	tree, err := c.Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	entry, err := tree.FindEntry(scope)
	if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return entry.Hash, nil
}
