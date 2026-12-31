// SPDX-License-Identifier: Apache-2.0

package whatchanged

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// TestMirrorAcquireClonesOnce: first Acquire clones a bare mirror; a second
// Acquire reuses the same on-disk dir (no re-clone) and still resolves commits.
func TestMirrorAcquireClonesOnce(t *testing.T) {
	src, v1, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	repo, release, err := mc.Acquire(context.Background(), src, nil)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if _, err := resolveCommit(repo, v1.String()); err != nil {
		t.Fatalf("resolve v1 in mirror: %v", err)
	}
	release()
	entries, _ := os.ReadDir(mc.dir)
	if len(entries) != 1 {
		t.Fatalf("want 1 mirror dir, got %d", len(entries))
	}
	repo2, release2, err := mc.Acquire(context.Background(), src, nil)
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	defer release2()
	if _, err := resolveCommit(repo2, v1.String()); err != nil {
		t.Fatalf("resolve v1 on reuse: %v", err)
	}
}

// TestMirrorAcquireFetchesNewCommits: a commit pushed to the source AFTER the
// mirror was created is visible on the next Acquire (incremental fetch).
func TestMirrorAcquireFetchesNewCommits(t *testing.T) {
	src, _, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := mc.Acquire(context.Background(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	v3 := addCommit(t, src, "apps/harbor/values.yaml", "version: 1.16.0\n", "v3", 3000)
	repo, release2, err := mc.Acquire(context.Background(), src, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	if _, err := resolveCommit(repo, v3.String()); err != nil {
		t.Fatalf("v3 not fetched into mirror: %v", err)
	}
}

// TestMirrorAcquireConcurrent: N concurrent Acquire/release cycles on the same
// URL race-cleanly (run with -race). Each goroutine must resolve a known SHA.
func TestMirrorAcquireConcurrent(t *testing.T) {
	src, v1, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			repo, release, err := mc.Acquire(context.Background(), src, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			if _, err := resolveCommit(repo, v1.String()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// TestMirrorAcquireBadURL: an unclonable URL returns an error and leaves no
// half-created mirror dir behind.
func TestMirrorAcquireBadURL(t *testing.T) {
	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mc.Acquire(context.Background(), filepath.Join(t.TempDir(), "nope"), nil); err == nil {
		t.Fatal("want error for unclonable URL")
	}
	entries, _ := os.ReadDir(mc.dir)
	if len(entries) != 0 {
		t.Fatalf("want no leftover dirs, got %d", len(entries))
	}
}

// TestMirrorEviction: with max=2, acquiring a 3rd distinct repo evicts the
// oldest-mtime mirror; the two newest survive.
func TestMirrorEviction(t *testing.T) {
	srcA, _, _ := buildRepo(t)
	srcB, _, _ := buildRepo(t)
	srcC, _, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{srcA, srcB} {
		_, release, err := mc.Acquire(context.Background(), src, nil)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	// Age A so it is the eviction victim regardless of clone timing.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(mc.dir, mirrorKey(srcA)), old, old); err != nil {
		t.Fatal(err)
	}
	_, release, err := mc.Acquire(context.Background(), srcC, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(filepath.Join(mc.dir, mirrorKey(srcA))); !os.IsNotExist(err) {
		t.Fatal("oldest mirror (A) should have been evicted")
	}
	for _, src := range []string{srcB, srcC} {
		if _, err := os.Stat(filepath.Join(mc.dir, mirrorKey(src))); err != nil {
			t.Fatalf("mirror for %s should survive: %v", src, err)
		}
	}
}

// TestMirrorEvictionSparesNonMirrorDirs: eviction must not touch directories
// that were not created by MirrorCache itself (e.g. the "source" subdir used by
// the source_diff cache, or stray files on an operator PV). With max=1 and two
// distinct repos acquired sequentially, the foreign "source" subdir must survive.
func TestMirrorEvictionSparesNonMirrorDirs(t *testing.T) {
	srcA, _, _ := buildRepo(t)
	srcB, _, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the cache with A.
	_, release, err := mc.Acquire(context.Background(), srcA, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()

	// Plant a foreign "source" subdir (the source_diff mirror cache location)
	// and a stray file — neither is a mirror key.
	foreignDir := filepath.Join(mc.dir, "source")
	if err := os.MkdirAll(foreignDir, 0o700); err != nil {
		t.Fatal(err)
	}
	markerFile := filepath.Join(foreignDir, "marker.txt")
	if err := os.WriteFile(markerFile, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	strayFile := filepath.Join(mc.dir, "stray.txt")
	if err := os.WriteFile(strayFile, []byte("also keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Age A so it is the eviction victim.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(mc.dir, mirrorKey(srcA)), old, old); err != nil {
		t.Fatal(err)
	}

	// Acquiring B forces eviction of A (max=1, so we need to free a slot).
	_, release2, err := mc.Acquire(context.Background(), srcB, nil)
	if err != nil {
		t.Fatal(err)
	}
	release2()

	// A should be gone.
	if _, err := os.Stat(filepath.Join(mc.dir, mirrorKey(srcA))); !os.IsNotExist(err) {
		t.Fatal("oldest mirror (A) should have been evicted")
	}

	// Foreign dirs and stray files must survive eviction.
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("foreign source/marker.txt was deleted by eviction: %v", err)
	}
	if _, err := os.Stat(strayFile); err != nil {
		t.Fatalf("stray file was deleted by eviction: %v", err)
	}
}

// addCommit writes one file into the fixture repo at dir and commits it with a
// fixed timestamp, returning the new commit hash.
func addCommit(t testing.TB, dir, rel, content, msg string, sec int64) plumbing.Hash {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add(rel); err != nil {
		t.Fatal(err)
	}
	h, err := wt.Commit(msg, &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@x", When: time.Unix(sec, 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// buildBareRepoWithExtraRefs creates a real local bare repository containing
// refs/heads/main, refs/heads/feature, refs/tags/v1.0.0, refs/pull/42/head,
// and refs/notes/commits, returning the bare dir and the v1/v2 commit hashes.
func buildBareRepoWithExtraRefs(t testing.TB) (bareDir string, v1, v2 plumbing.Hash) {
	t.Helper()
	workDir, v1, v2 := buildRepo(t)
	bareDir = t.TempDir()
	bare, err := git.PlainClone(bareDir, true, &git.CloneOptions{URL: workDir})
	if err != nil {
		t.Fatalf("clone bare fixture: %v", err)
	}
	// Ensure default branch is named refs/heads/main and HEAD points to it.
	if err := bare.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName("refs/heads/main"), v2)); err != nil {
		t.Fatal(err)
	}
	if err := bare.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.ReferenceName("refs/heads/main"))); err != nil {
		t.Fatal(err)
	}
	_ = bare.Storer.RemoveReference(plumbing.ReferenceName("refs/heads/master"))
	for _, ref := range []*plumbing.Reference{
		plumbing.NewHashReference(plumbing.ReferenceName("refs/heads/feature"), v1),
		plumbing.NewHashReference(plumbing.ReferenceName("refs/tags/v1.0.0"), v1),
		plumbing.NewHashReference(plumbing.ReferenceName("refs/pull/42/head"), v2),
		plumbing.NewHashReference(plumbing.ReferenceName("refs/notes/commits"), v1),
	} {
		if err := bare.Storer.SetReference(ref); err != nil {
			t.Fatal(err)
		}
	}
	return bareDir, v1, v2
}

// TestMirrorFetchesOnlyHeadsAndTags verifies that mirrors fetch only refs/heads/*
// and refs/tags/* (skipping refs/pull/*, refs/notes/*, and leaving no
// refs/remotes/origin/*), that warm fetches pick up new commits/tags and prune
// deleted branches without fetching new PR refs, and that legacy Mirror:true
// mirrors on disk are upgraded in place.
func TestMirrorFetchesOnlyHeadsAndTags(t *testing.T) {
	wantRefSpecs := []gitconfig.RefSpec{
		"+refs/heads/*:refs/heads/*",
		"+refs/tags/*:refs/tags/*",
	}
	bareSrc, v1, v2 := buildBareRepoWithExtraRefs(t)

	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cold (fresh) mirror: heads+tags present, PR/notes/remotes absent.
	repo, release, err := mc.Acquire(t.Context(), bareSrc, nil)
	if err != nil {
		t.Fatalf("cold Acquire: %v", err)
	}
	for _, want := range []string{"refs/heads/main", "refs/heads/feature", "refs/tags/v1.0.0"} {
		if _, err := repo.Reference(plumbing.ReferenceName(want), false); err != nil {
			t.Errorf("cold mirror missing %s: %v", want, err)
		}
	}
	for _, forbidden := range []string{"refs/pull/42/head", "refs/notes/commits"} {
		if _, err := repo.Reference(plumbing.ReferenceName(forbidden), false); err == nil {
			t.Errorf("cold mirror must not fetch %s", forbidden)
		}
	}
	refs, err := repo.References()
	if err != nil {
		t.Fatal(err)
	}
	if err := refs.ForEach(func(r *plumbing.Reference) error {
		if strings.HasPrefix(r.Name().String(), "refs/remotes/origin/") {
			t.Errorf("cold mirror has leftover remote-tracking ref %s", r.Name())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Commits and diffs resolve cleanly off the normalized bare mirror.
	d, err := diffRevisions(t.Context(), repo, v1.String(), v2.String(), "apps/harbor")
	if err != nil || len(d.Files) != 1 {
		t.Fatalf("diffRevisions on cold mirror: files=%d err=%v", len(d.Files), err)
	}
	cfg, err := repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	rc := cfg.Remotes["origin"]
	if rc == nil || rc.Mirror || !slices.Equal(rc.Fetch, wantRefSpecs) {
		t.Fatalf("cold mirror origin config = %+v, want Mirror=false Fetch=%v", rc, wantRefSpecs)
	}
	release()

	// 2. Warm fetch: new commit on main, new tag v2.0.0, deleted branch feature, new PR ref 99.
	workDir := t.TempDir()
	workRepo, err := git.PlainClone(workDir, false, &git.CloneOptions{URL: bareSrc})
	if err != nil {
		t.Fatalf("clone work repo: %v", err)
	}
	v3 := addCommit(t, workDir, "apps/harbor/values.yaml", "version: 1.16.0\n", "v3", 3000)
	if err := workRepo.Push(&git.PushOptions{
		RefSpecs: []gitconfig.RefSpec{"refs/heads/main:refs/heads/main"},
	}); err != nil {
		t.Fatalf("push v3: %v", err)
	}
	srcRepo, err := git.PlainOpen(bareSrc)
	if err != nil {
		t.Fatal(err)
	}
	if err := srcRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName("refs/tags/v2.0.0"), v3)); err != nil {
		t.Fatal(err)
	}
	if err := srcRepo.Storer.RemoveReference(plumbing.ReferenceName("refs/heads/feature")); err != nil {
		t.Fatal(err)
	}
	if err := srcRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName("refs/pull/99/head"), v3)); err != nil {
		t.Fatal(err)
	}

	repo2, release2, err := mc.Acquire(t.Context(), bareSrc, nil)
	if err != nil {
		t.Fatalf("warm Acquire: %v", err)
	}
	if _, err := resolveCommit(repo2, v3.String()); err != nil {
		t.Errorf("warm mirror missing new commit v3: %v", err)
	}
	if _, err := repo2.Reference(plumbing.ReferenceName("refs/tags/v2.0.0"), false); err != nil {
		t.Errorf("warm mirror missing new tag v2.0.0: %v", err)
	}
	if _, err := repo2.Reference(plumbing.ReferenceName("refs/heads/feature"), false); err == nil {
		t.Errorf("warm mirror did not prune deleted refs/heads/feature")
	}
	if _, err := repo2.Reference(plumbing.ReferenceName("refs/pull/99/head"), false); err == nil {
		t.Errorf("warm mirror must not fetch new refs/pull/99/head")
	}
	release2()

	// 3. Legacy Mirror:true mirror already on disk is upgraded on next sync.
	mcLegacy, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(mcLegacy.dir, mirrorKey(bareSrc))
	if _, err := git.PlainClone(legacyPath, true, &git.CloneOptions{URL: bareSrc, Mirror: true}); err != nil {
		t.Fatalf("seed legacy mirror: %v", err)
	}
	// Add another PR ref to prove the upgraded warm fetch won't pull it.
	if err := srcRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName("refs/pull/100/head"), v3)); err != nil {
		t.Fatal(err)
	}
	repo3, release3, err := mcLegacy.Acquire(t.Context(), bareSrc, nil)
	if err != nil {
		t.Fatalf("legacy Acquire: %v", err)
	}
	defer release3()
	cfg3, err := repo3.Config()
	if err != nil {
		t.Fatal(err)
	}
	rc3 := cfg3.Remotes["origin"]
	if rc3 == nil || rc3.Mirror || !slices.Equal(rc3.Fetch, wantRefSpecs) {
		t.Fatalf("legacy mirror not upgraded: origin config = %+v, want Mirror=false Fetch=%v", rc3, wantRefSpecs)
	}
	if _, err := repo3.Reference(plumbing.ReferenceName("refs/pull/100/head"), false); err == nil {
		t.Errorf("upgraded legacy mirror must not fetch new refs/pull/100/head")
	}
}
