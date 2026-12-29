// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	gitcfg "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/Smana/runlore/internal/gitrev"
	"github.com/Smana/runlore/internal/gittransport"
)

// pinRefSpecs is what a pin fetch asks for: every branch. A pin may name any commit
// in the repository, so narrowing this would make "bump the pin" work for some
// revisions and silently not for others. Tags are NOT listed here: the fetch below
// sets Tags: git.AllTags, and go-git appends +refs/tags/*:refs/tags/* itself for
// that mode — spelling it out again just fetched the same refspec twice.
var pinRefSpecs = []gitcfg.RefSpec{
	"+refs/heads/*:refs/remotes/origin/*",
}

// SyncDelta names the repo-relative paths that changed between two synced
// revisions. A nil *SyncDelta means "unknown" — the caller must do a full
// reload. Renames contribute the old name to Removed and the new to Changed.
type SyncDelta struct {
	Changed []string // added or modified
	Removed []string // deleted (or rename sources)
}

// TokenFunc returns a git credential (e.g. a GitHub App installation token or a
// read-scoped PAT). Used as the basic-auth password with username x-access-token.
type TokenFunc func(ctx context.Context) (string, error)

// Syncer keeps a local mirror of an OKF catalog Git repo up to date, calling
// onSync after each successful sync so the reader can re-index. This closes the
// read/write loop: the curator's merged PRs flow back into what the agent searches.
type Syncer struct {
	URL string
	// Branch is the revision the mirror follows. A bare name is a BRANCH and is
	// tracked: every poll pulls whatever upstream moved it to. Two spellings instead
	// PIN the mirror to an immutable revision that no upstream push can change:
	//
	//	refs/tags/<name>       a tag
	//	<40- or 64-char hex>   a commit id
	//
	// Anything unqualified stays a branch, so every configuration written before
	// pinning existed resolves down the identical path, byte for byte.
	//
	// It is one field rather than two because a syncer follows exactly one revision;
	// the operator-facing surface (catalog.commons.branch vs .ref) is where the two
	// intentions are kept apart, and config.ApplyDefaults normalises a `ref` into the
	// spellings above. Same contract, read from its two ends — and from one shared
	// definition, internal/gitrev, so neither end can drift away from the other.
	Branch string
	Dir    string
	Token  TokenFunc // nil / empty => anonymous (public repo)
	Log    *slog.Logger
	// State lists the files and directories RunLore writes. A revision that tracks one of
	// them is refused: see ErrTracksState.
	State []string

	lastRev plumbing.Hash // last-synced HEAD; gates re-index on real change

	// tick, when non-nil, supplies Run's poll ticks instead of a real time.Ticker —
	// the seam that lets a test drive the loop cycle by cycle rather than sleeping and
	// hoping a git clone finished in time (mirrors the incidentDebouncer's clock).
	// Always nil in production.
	tick <-chan time.Time
}

func (s *Syncer) auth(ctx context.Context) (*githttp.BasicAuth, error) {
	if s.Token == nil {
		return nil, nil
	}
	tok, err := s.Token(ctx)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, nil
	}
	return &githttp.BasicAuth{Username: "x-access-token", Password: tok}, nil
}

func (s *Syncer) branch() string {
	if s.Branch == "" {
		return "main"
	}
	return s.Branch
}

// pin returns the immutable revision this syncer is frozen at, and whether it is
// pinned at all. An unpinned syncer tracks branch().
func (s *Syncer) pin() (plumbing.Revision, bool) {
	if gitrev.IsPinned(s.Branch) {
		return plumbing.Revision(s.Branch), true
	}
	return "", false
}

// cloneOptions selects what the initial clone fetches. A branch and a tag are both
// refs, so both stay the cheap single-ref clone this syncer has always done. A bare
// commit id is not a ref and cannot be a clone target at all, so that case clones
// the repository's refs and checkout moves HEAD onto the commit afterwards.
func (s *Syncer) cloneOptions(auth *githttp.BasicAuth) *git.CloneOptions {
	o := &git.CloneOptions{URL: s.URL, Auth: auth}
	rev, pinned := s.pin()
	switch {
	case !pinned:
		o.ReferenceName = plumbing.NewBranchReferenceName(s.branch())
		o.SingleBranch = true
	case gitrev.IsTagRef(string(rev)):
		o.ReferenceName = plumbing.ReferenceName(rev)
		o.SingleBranch = true
	}
	return o
}

// resolvePin returns the pinned commit, fetching ONLY when the mirror has never seen it —
// a fresh commit-id pin, or an operator who reviewed upstream, bumped the pin and
// restarted onto the checkout they already had.
//
// A pin cannot move, so the steady state (the mirror is already there) costs one
// local resolve and no network at all. That is what keeps a periodic poll on a
// pinned corpus free rather than re-cloning on every tick; the poll is kept, not
// skipped, because it is also what retries a failed re-index and re-materialises a
// checkout that went missing.
//
// A pin the repository does not contain is an error, never a silent fallback: the
// operator named a revision and must not end up quietly indexing a different one.
func (s *Syncer) resolvePin(ctx context.Context, repo *git.Repository, auth *githttp.BasicAuth, rev plumbing.Revision) (plumbing.Hash, error) {
	// ResolveRevision (rather than a raw ref lookup) peels an annotated tag, so the
	// result is a COMMIT and comparable to HEAD, which always is one.
	hash, err := repo.ResolveRevision(rev)
	if err == nil {
		return *hash, nil
	}
	ferr := repo.FetchContext(ctx, &git.FetchOptions{
		Auth:     auth,
		RefSpecs: pinRefSpecs,
		Tags:     git.AllTags,
		Force:    true,
	})
	if ferr != nil && !errors.Is(ferr, git.NoErrAlreadyUpToDate) {
		return plumbing.ZeroHash, fmt.Errorf("fetch for pinned revision %s: %w", rev, ferr)
	}
	if hash, err = repo.ResolveRevision(rev); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("pinned revision %s not found in %s: %w", rev, s.URL, err)
	}
	return *hash, nil
}

// fetchBranch fetches the tracked branch and returns the commit the mirror should be on.
// It is the first half of a pull: what it returns is checked before any file changes.
func (s *Syncer) fetchBranch(ctx context.Context, repo *git.Repository, auth *githttp.BasicAuth) (plumbing.Hash, error) {
	remote := plumbing.NewRemoteReferenceName(git.DefaultRemoteName, s.branch())
	err := repo.FetchContext(ctx, &git.FetchOptions{
		Auth:     auth,
		RefSpecs: []gitcfg.RefSpec{gitcfg.RefSpec("+" + plumbing.NewBranchReferenceName(s.branch()) + ":" + remote)},
		Force:    true,
	})
	fetched := !errors.Is(err, git.NoErrAlreadyUpToDate)
	if err != nil && fetched {
		return plumbing.ZeroHash, err
	}
	ref, err := repo.Reference(remote, true)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	head, err := repo.Head()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	from, err := repo.CommitObject(head.Hash())
	if err != nil {
		return plumbing.ZeroHash, err
	}
	to, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if ok, err := from.IsAncestor(to); ok || err != nil {
		return to.Hash, err
	}
	if ok, err := to.IsAncestor(from); !fetched && (ok || err != nil) {
		return from.Hash, err // the mirror is ahead
	}
	return plumbing.ZeroHash, git.ErrNonFastForwardUpdate
}

// checkout puts the mirror's files on commit, unless it tracks RunLore's state. A file the
// repository does not track stays, and one edited in the mirror is an error, not a loss.
func (s *Syncer) checkout(repo *git.Repository, commit plumbing.Hash, fresh bool) error {
	if err := s.refuseState(repo, commit); err != nil {
		return err
	}
	if head, err := repo.Head(); err == nil && head.Hash() == commit && !fresh {
		return nil
	}
	if err := s.untrackState(repo); err != nil {
		return err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	if err := wt.Reset(&git.ResetOptions{Mode: git.MergeReset, Commit: commit}); err != nil {
		return fmt.Errorf("check out %s: %w", commit, err)
	}
	return nil
}

// diffPaths lists the paths that differ between two commits. Any failure
// returns nil — "unknown", never fatal: the delta is an optimization and the
// caller falls back to a full reload.
func (s *Syncer) diffPaths(repo *git.Repository, from, to plumbing.Hash) *SyncDelta {
	fromC, err := repo.CommitObject(from)
	if err != nil {
		return nil
	}
	toC, err := repo.CommitObject(to)
	if err != nil {
		return nil
	}
	fromT, err := fromC.Tree()
	if err != nil {
		return nil
	}
	toT, err := toC.Tree()
	if err != nil {
		return nil
	}
	changes, err := object.DiffTree(fromT, toT)
	if err != nil {
		return nil
	}
	d := &SyncDelta{}
	for _, ch := range changes {
		if ch.To.Name != "" {
			d.Changed = append(d.Changed, ch.To.Name)
		}
		if ch.From.Name != "" && ch.From.Name != ch.To.Name {
			d.Removed = append(d.Removed, ch.From.Name)
		}
	}
	return d
}

// dropMirror removes the git mirror from dir so the next sync clones again: .git, and
// every Markdown file, because one that upstream has since deleted would stay indexed.
// Everything else stays. RunLore may keep its own state here (see Syncer.State), and the
// next clone overwrites any other file it tracks.
//
// It works through os.Root, so a symlink in a cloned tree cannot lead it outside dir.
func dropMirror(dir string) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing was cloned yet
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(".git"); err != nil {
		return err
	}
	return fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		return root.Remove(path)
	})
}

// dropGit removes the clone from dir and leaves every other file.
func dropGit(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveAll(".git")
}

// Sync clones the repo if the mirror is absent, otherwise brings it to the wanted
// revision, and reports whether HEAD moved since the previous sync (true on the
// first sync). The returned *SyncDelta names the changed/removed paths between the
// previous and new revision; it is nil ("unknown") on the first sync or any diff
// error, which the caller must treat as a full reload.
//
// A pinned Syncer (see Branch) differs in exactly one place — how the wanted commit is
// found. Clone, corrupt-mirror recovery, checkout and the HEAD-gated change detection
// below are shared, deliberately: pinning changes which revision the mirror lands on, not
// how the syncer decides something moved. A pin therefore reports changed=true once, then
// changed=false forever, and Run's re-index gate does the rest with no special case of
// its own.
//
// When the wanted revision cannot be checked out, a mirror that already holds one stays on
// it. Sync then returns the error AND reports the revision in place, so that a process
// that has just started still loads it.
func (s *Syncer) Sync(ctx context.Context) (bool, *SyncDelta, error) {
	changed, delta, err := s.sync(ctx)
	return changed, delta, gittransport.ShortError(err)
}

func (s *Syncer) sync(ctx context.Context) (bool, *SyncDelta, error) {
	auth, err := s.auth(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("auth: %w", err)
	}
	// wanted finds the commit the mirror should be on, and changes no file.
	wanted := func(repo *git.Repository) (plumbing.Hash, error) {
		if rev, pinned := s.pin(); pinned {
			return s.resolvePin(ctx, repo, auth, rev)
		}
		return s.fetchBranch(ctx, repo, auth)
	}
	clone := func() (*git.Repository, error) {
		o := s.cloneOptions(auth)
		o.NoCheckout = true // checkout below looks at the revision first
		repo, cerr := git.PlainCloneContext(ctx, s.Dir, false, o)
		var commit plumbing.Hash
		if cerr == nil {
			commit, cerr = wanted(repo)
		}
		if cerr == nil {
			cerr = s.checkout(repo, commit, true)
		}
		if errors.Is(cerr, ErrTracksState) {
			// No file was written, so none goes but the clone itself.
			return nil, errors.Join(cerr, dropGit(s.Dir))
		}
		if cerr != nil {
			// Drop the partial checkout so an interrupted/failed clone can't leave a
			// half-written .git that wedges every future sync — the next tick re-clones.
			_ = dropMirror(s.Dir)
			return nil, cerr
		}
		return repo, nil
	}
	var repo *git.Repository
	var kept error // why the mirror stays on the revision it holds
	if _, statErr := os.Stat(filepath.Join(s.Dir, ".git")); statErr != nil {
		if repo, err = clone(); err != nil {
			return false, nil, err
		}
	} else if repo, err = openMirror(s.Dir); err != nil {
		// A present-but-unreadable mirror (e.g. an earlier clone killed mid-write)
		// would otherwise error on every sync forever — discard it and re-clone.
		s.Log.Warn("catalog mirror unreadable; re-cloning", "dir", s.Dir, "err", err)
		if rmErr := dropMirror(s.Dir); rmErr != nil {
			return false, nil, fmt.Errorf("remove corrupt mirror: %w", rmErr)
		}
		if repo, err = clone(); err != nil {
			return false, nil, err
		}
	} else {
		commit, err := wanted(repo)
		if err != nil {
			gittransport.RemovePartialPacks(filepath.Join(s.Dir, ".git"))
			return false, nil, err
		}
		kept = s.checkout(repo, commit, false)
	}
	head, err := repo.Head()
	if err != nil {
		return false, nil, errors.Join(kept, err)
	}
	rev := head.Hash()
	changed := rev != s.lastRev
	var delta *SyncDelta
	if changed && s.lastRev != (plumbing.Hash{}) {
		delta = s.diffPaths(repo, s.lastRev, rev)
	}
	s.lastRev = rev
	return changed, delta, kept
}

// openMirror opens the mirror in dir. One without an index never got its files: its clone
// was cut short.
func openMirror(dir string) (*git.Repository, error) {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "index")); err != nil {
		return nil, fmt.Errorf("unfinished clone: %w", err)
	}
	return repo, nil
}

// Run does an initial sync then re-syncs every interval, calling onSync each time the
// revision in the mirror is new to it. It returns when ctx is done. interval <= 0 defaults
// to 5m.
func (s *Syncer) Run(ctx context.Context, interval time.Duration, onSync func(*SyncDelta) error) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	do := func() {
		prev := s.lastRev
		changed, delta, err := s.Sync(ctx)
		if errors.Is(err, ErrTracksState) { // it lasts until somebody acts
			s.Log.Error("catalog git sync failed", "url", s.URL, "err", err)
		} else if err != nil {
			s.Log.Warn("catalog git sync failed", "url", s.URL, "err", err)
		}
		if !changed {
			return
		}
		if err := onSync(delta); err != nil {
			// Re-index failed: roll back to the previous synced revision so the next
			// tick retries it, instead of sticking the catalog on a stale/empty index
			// until upstream HEAD next moves. (Sync already advanced lastRev.)
			s.lastRev = prev
			s.Log.Warn("catalog re-index failed; will retry next sync", "url", s.URL, "err", err)
		}
	}
	do()
	// interval is ignored when tick is set (tests only); the sender paces the loop.
	ticks := s.tick
	if ticks == nil {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			do()
		}
	}
}
