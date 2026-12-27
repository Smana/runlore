// SPDX-License-Identifier: Apache-2.0

package whatchanged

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
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/Smana/runlore/internal/providers"
)

// The diff says which commits it covers: the fallback commit, not the revision asked for.
func TestDiffCarriesItsCommits(t *testing.T) {
	dir, v1, v2 := buildRepo(t)
	head := addUnrelatedCommit(t, dir)
	d, err := (&Differ{}).ForChange(context.Background(), providers.Change{
		ToRev: head.String(), Source: providers.SourceRef{RepoURL: dir, Path: "apps/harbor"}})
	if err != nil {
		t.Fatal(err)
	}
	if d.FromRev != v1.String() || d.ToRev != v2.String() || !d.When.Equal(time.Unix(2000, 0)) || !d.Single {
		t.Fatalf("got %s..%s at %v single=%v, want %s..%s at 2000", d.FromRev, d.ToRev, d.When, d.Single, v1, v2)
	}
	r, err := (&Differ{}).ForChange(context.Background(), providers.Change{
		FromRev: v1.String(), ToRev: head.String(), Source: providers.SourceRef{RepoURL: dir, Path: "apps/harbor"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Single {
		t.Fatal("a range of two commits is not a single commit")
	}
}

// Flux writes spec.path as "./apps/x".
func TestForChangeDotSlashPath(t *testing.T) {
	dir, _, v2 := buildRepo(t)
	d, err := (&Differ{}).ForChange(context.Background(), providers.Change{
		ToRev: v2.String(), Source: providers.SourceRef{RepoURL: dir, Path: "./apps/harbor"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 1 {
		t.Fatalf("files = %v, want the apps/harbor change", paths(d.Files))
	}
}

// A side branch whose change to the path was discarded by the merge is not what is
// deployed, even though it is newer than the commit that is.
func TestLastPathChangeSkipsDiscardedSideBranch(t *testing.T) {
	dir, _, v2 := buildRepo(t)
	side := addCommit(t, dir, "apps/harbor/values.yaml", "version: 9.9.9\n", "side", 3000)
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := wt.Reset(&git.ResetOptions{Commit: v2, Mode: git.HardReset}); err != nil {
		t.Fatal(err)
	}
	main := addCommit(t, dir, "other/app.yaml", "x: 3\n", "main", 2500)
	merge, err := wt.Commit("merge, keeping ours", &git.CommitOptions{
		AllowEmptyCommits: true,
		Parents:           []plumbing.Hash{main, side},
		Author:            &object.Signature{Name: "t", Email: "t@x", When: time.Unix(4000, 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := (&Differ{}).RemoteLastPathChange(context.Background(), dir, merge.String(), "apps/harbor")
	if err != nil {
		t.Fatal(err)
	}
	if d.ToRev != v2.String() {
		t.Fatalf("ToRev = %s, want %s (side branch is %s)", d.ToRev, v2, side)
	}
	// A merge has two parents: its diff is not "one commit" that a revert could undo.
	m, err := (&Differ{}).RemoteFromParent(context.Background(), dir, merge.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	if m.Single {
		t.Fatal("a merge commit is reported as a single commit")
	}
}

// Two batches that each hold the mirror the other needs both finish within their deadline.
func TestMirrorsOppositeOrder(t *testing.T) {
	a, _, _ := buildRepo(t)
	b, _, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	d := &Differ{Mirrors: mc}
	var held, finished = make(chan struct{}, 2), make(chan error, 2)
	gate := make(chan struct{})
	for _, order := range [][2]string{{a, b}, {b, a}} {
		go func() {
			ctx, done := WithCloneCache(context.Background())
			defer done()
			_, err := d.CommitTime(ctx, order[0], "HEAD")
			held <- struct{}{}
			<-gate
			if err == nil {
				tctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
				_, err = d.CommitTime(tctx, order[1], "HEAD")
			}
			finished <- err
		}()
	}
	<-held
	<-held
	close(gate)
	limit := time.After(500 * time.Millisecond)
	for range 2 {
		select {
		case err := <-finished:
			if err != nil {
				t.Errorf("batch failed: %v", err)
			}
		case <-limit:
			t.Fatal("the two batches are still waiting for each other's mirror")
		}
	}
}

// A clone error never quotes the credential in the URL.
func TestCloneErrorHasNoCredential(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	url := strings.Replace(srv.URL, "://", "://tok3nuser:s3cretpass@", 1) + "/org/repo.git"
	_, err := (&Differ{}).CommitTime(context.Background(), url, "HEAD")
	if err == nil {
		t.Fatal("want a clone error")
	}
	if s := err.Error(); strings.Contains(s, "tok3nuser") || strings.Contains(s, "s3cretpass") {
		t.Fatalf("credential in error: %s", s)
	}
}

// A mirror somebody is reading is not evicted, even over the cap.
func TestEvictionSparesAHeldMirror(t *testing.T) {
	a, _, _ := buildRepo(t)
	b, _, _ := buildRepo(t)
	mc, err := NewMirrorCache(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	_, releaseA, err := mc.Acquire(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()
	_, releaseB, err := mc.Acquire(context.Background(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	releaseB()
	if _, err := os.Stat(filepath.Join(mc.dir, mirrorKey(a))); err != nil {
		t.Fatalf("held mirror was evicted: %v", err)
	}
}
