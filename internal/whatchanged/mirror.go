// SPDX-License-Identifier: Apache-2.0

package whatchanged

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/Smana/runlore/internal/gittransport"
)

// MirrorCache keeps one persistent bare mirror per remote URL so repeated
// what_changed calls fetch incrementally instead of re-cloning full history
// (the differ.go clone-per-call NOTE). Safe for concurrent use: one caller at a
// time holds a mirror, from its fetch until it has finished reading, so nothing
// is fetched into or evicted while it is read. Waiting for a mirror is bounded:
// two batches that each hold the mirror the other wants must not stop each other.
type MirrorCache struct {
	dir     string
	max     int
	mu      sync.Mutex              // guards entries
	entries map[string]*mirrorEntry // by mirrorKey
}

type mirrorEntry struct {
	held chan struct{} // capacity 1: full while a caller holds the mirror
	path string
}

// maxMirrorWait is the longest a caller waits for a mirror another one holds
// before it gives up and clones for itself.
const maxMirrorWait = 10 * time.Second

// mirrorRefSpecs restricts mirror fetches to branches and tags, skipping
// forge-specific refs such as refs/pull/*, refs/merge-requests/*, and refs/notes/*.
var mirrorRefSpecs = []gitconfig.RefSpec{
	"+refs/heads/*:refs/heads/*",
	"+refs/tags/*:refs/tags/*",
}

// entry returns the lock and path of the mirror named key.
func (m *MirrorCache) entry(key string) *mirrorEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	if !ok {
		e = &mirrorEntry{held: make(chan struct{}, 1), path: filepath.Join(m.dir, key)}
		m.entries[key] = e
	}
	return e
}

// lock takes the mirror. It waits at most half of what is left of ctx's deadline,
// so that the caller still has time to clone instead.
func (e *mirrorEntry) lock(ctx context.Context) error {
	wait := maxMirrorWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case e.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("mirror busy: %w", ctx.Err())
	}
}

func (e *mirrorEntry) unlock() { <-e.held }

// NewMirrorCache creates the cache rooted at dir ("" ⇒ a runlore-mirrors dir
// under os.TempDir()), keeping at most maxMirrors mirrors (<=0 ⇒ 10).
func NewMirrorCache(dir string, maxMirrors int) (*MirrorCache, error) {
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "runlore-mirrors")
	}
	if maxMirrors <= 0 {
		maxMirrors = 10
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mirror dir: %w", err)
	}
	return &MirrorCache{dir: dir, max: maxMirrors, entries: map[string]*mirrorEntry{}}, nil
}

// Acquire returns a repo backed by the persistent bare mirror for url, cloning
// it on first use and fetching otherwise (so the triggering revision is
// present). The returned release func MUST be called exactly once; the repo
// must not be used after release. Errors are safe to fall back from.
func (m *MirrorCache) Acquire(ctx context.Context, url string, auth transport.AuthMethod) (*git.Repository, func(), error) {
	e := m.entry(mirrorKey(url))
	if err := e.lock(ctx); err != nil {
		return nil, nil, err
	}
	repo, err := m.syncLocked(ctx, e, url, auth)
	if err != nil {
		e.unlock()
		return nil, nil, scrubbedError{err}
	}
	return repo, e.unlock, nil
}

// syncLocked clones (first use) or fetches (steady state) with e held. A failed first clone removes the half-created dir.
func (m *MirrorCache) syncLocked(ctx context.Context, e *mirrorEntry, url string, auth transport.AuthMethod) (*git.Repository, error) {
	if _, statErr := os.Stat(e.path); statErr != nil {
		m.evictLocked(e.path)
		// Clone bare without Mirror:true so go-git fetches only heads+tags in a single
		// round-trip and sets HEAD accurately, then normalize refs/remotes/origin/*
		// into refs/heads/* locally.
		repo, err := git.PlainCloneContext(ctx, e.path, true, &git.CloneOptions{URL: url, Auth: auth, Tags: git.AllTags})
		if err != nil {
			_ = os.RemoveAll(e.path)
			return nil, fmt.Errorf("mirror clone %s: %w", url, wrapCtxErr(ctx, err))
		}
		if err := normalizeBareMirror(repo); err != nil {
			_ = os.RemoveAll(e.path)
			return nil, fmt.Errorf("mirror normalize %s: %w", url, err)
		}
		return repo, nil
	}
	repo, err := git.PlainOpen(e.path)
	if err != nil {
		return nil, fmt.Errorf("mirror open: %w", err)
	}
	if err := ensureMirrorConfig(repo); err != nil {
		return nil, fmt.Errorf("mirror config %s: %w", url, err)
	}
	// Explicit heads+tags refspecs force-update rewritten branches/tags and prune
	// deleted ones while ignoring refs/pull/*, refs/notes/*, etc. Tags: NoTags
	// avoids go-git's implicit tag fetch duplicating the +refs/tags/* refspec.
	if err := repo.FetchContext(ctx, &git.FetchOptions{
		Auth:     auth,
		RefSpecs: mirrorRefSpecs,
		Tags:     git.NoTags,
		Prune:    true,
		Force:    true,
	}); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		gittransport.RemovePartialPacks(e.path)
		return nil, fmt.Errorf("mirror fetch %s: %w", url, wrapCtxErr(ctx, err))
	}
	return repo, nil
}

// normalizeBareMirror promotes refs/remotes/origin/* created by a non-mirror
// bare clone into refs/heads/*, deletes refs/remotes/origin/*, and persists
// origin's heads+tags fetch refspecs with Mirror=false.
func normalizeBareMirror(repo *git.Repository) error {
	const prefix = "refs/remotes/origin/"
	iter, err := repo.References()
	if err != nil {
		return err
	}
	var remotes []*plumbing.Reference
	if err := iter.ForEach(func(ref *plumbing.Reference) error {
		if strings.HasPrefix(ref.Name().String(), prefix) {
			remotes = append(remotes, ref)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, ref := range remotes {
		if ref.Type() == plumbing.HashReference {
			branch := strings.TrimPrefix(ref.Name().String(), prefix)
			if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), ref.Hash())); err != nil {
				return err
			}
		}
		if err := repo.Storer.RemoveReference(ref.Name()); err != nil {
			return err
		}
	}
	return ensureMirrorConfig(repo)
}

// ensureMirrorConfig rewrites origin's remote config (including legacy
// Mirror=true mirrors already on disk) to Mirror=false with mirrorRefSpecs.
func ensureMirrorConfig(repo *git.Repository) error {
	cfg, err := repo.Config()
	if err != nil {
		return err
	}
	rc, ok := cfg.Remotes["origin"]
	if !ok {
		return nil
	}
	if !rc.Mirror && slices.Equal(rc.Fetch, mirrorRefSpecs) {
		return nil
	}
	// Build a fresh RemoteConfig rather than mutating rc in place: go-git's
	// RemoteConfig.marshal() only sets "mirror" when Mirror is true and never
	// removes a stale "mirror = true" from rc.raw when flipping it to false.
	cfg.Remotes["origin"] = &gitconfig.RemoteConfig{
		Name:   rc.Name,
		URLs:   slices.Clone(rc.URLs),
		Fetch:  slices.Clone(mirrorRefSpecs),
		Mirror: false,
	}
	return repo.SetConfig(cfg)
}

// wrapCtxErr restores ctx.Err() in err's unwrap chain when the underlying
// transport dropped it (go-git's plumbing.UnexpectedError lacks Unwrap, so an
// HTTPS upload-pack timeout breaks errors.Is against context.DeadlineExceeded).
func wrapCtxErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil && !errors.Is(err, cerr) {
		return fmt.Errorf("%w: %w", cerr, err)
	}
	return err
}

// mirrorKey derives a filesystem-safe dir name from a remote URL.
func mirrorKey(url string) string {
	h := sha256.Sum256([]byte(url))
	return hex.EncodeToString(h[:8])
}

// evictLocked deletes oldest-mtime mirrors until fewer than max remain,
// making room for the mirror about to be cloned at keep. A mirror a caller holds
// is skipped — never delete a mirror out from under a reader — and each victim is
// held while it is removed. Only entries whose names are mirror keys
// (isMirrorName) are considered — foreign content such as the source_diff
// "source/" subdir or operator files on a mirror PV is never touched. Touches disk
// state only; best-effort by design (an undeletable dir is skipped, not fatal).
func (m *MirrorCache) evictLocked(keep string) {
	entries, err := os.ReadDir(m.dir)
	if err != nil || len(entries) < m.max {
		return
	}
	type victim struct {
		path string
		mod  int64
	}
	var victims []victim
	for _, de := range entries {
		if !isMirrorName(de.Name()) {
			continue
		}
		p := filepath.Join(m.dir, de.Name())
		if p == keep || len(m.entry(de.Name()).held) > 0 {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		victims = append(victims, victim{path: p, mod: info.ModTime().UnixNano()})
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].mod < victims[j].mod })
	for i := 0; len(victims)-i > m.max-1 && i < len(victims); i++ {
		e := m.entry(filepath.Base(victims[i].path))
		select {
		case e.held <- struct{}{}:
			_ = os.RemoveAll(e.path)
			e.unlock()
		default: // taken since it was listed
		}
	}
}

// isMirrorName reports whether a directory entry was created by mirrorKey
// (16 hex chars). Eviction must only ever consider its own mirrors: the
// root may also hold foreign content — the source_diff cache lives in a
// "source" subdir, and an operator PV can carry stray files.
func isMirrorName(name string) bool {
	if len(name) != 16 {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
