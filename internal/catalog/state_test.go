// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// commitAll records every change made in the upstream worktree, removals included.
func commitAll(t *testing.T, src string) {
	t.Helper()
	wt, err := openUpstream(t, src).Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Commit("change", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1_700_000_000, 0)},
	}); err != nil {
		t.Fatal(err)
	}
}

// filesIn maps every file and link under dir, .git apart, to what it holds.
func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Name() == ".git" {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			out[rel] = "link to " + target
			return err
		}
		b, err := os.ReadFile(path)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// A revision that tracks one of RunLore's own files is refused before any file changes,
// whatever the shape of the entry and however the mirror stands.
func TestSyncRefusesARevisionThatTracksState(t *testing.T) {
	entries := map[string]struct {
		add  func(t *testing.T, src string)
		name string // what the error says
	}{
		"the file":              {func(t *testing.T, src string) { writeFile(t, src+"/outcomes.jsonl", "theirs") }, "outcomes.jsonl"},
		"the file, below":       {func(t *testing.T, src string) { writeFile(t, src+"/state/audit.jsonl", "theirs") }, "state/audit.jsonl"},
		"another case":          {func(t *testing.T, src string) { writeFile(t, src+"/State/AUDIT.jsonl", "theirs") }, "State/AUDIT.jsonl"},
		"a directory":           {func(t *testing.T, src string) { writeFile(t, src+"/outcomes.jsonl/x.md", "theirs") }, "outcomes.jsonl"},
		"a link":                {func(t *testing.T, src string) { symlink(t, "init.md", src+"/outcomes.jsonl") }, "outcomes.jsonl"},
		"a link for its parent": {func(t *testing.T, src string) { symlink(t, ".", src+"/state") }, "state"},
		"a file for its parent": {func(t *testing.T, src string) { writeFile(t, src+"/state", "theirs") }, "state"},
		"a copy kept beside it": {func(t *testing.T, src string) { writeFile(t, src+"/state/audit.jsonl.torn-20260101", "theirs") }, "state/audit.jsonl.torn-20260101"},
		"inside a state directory": {func(t *testing.T, src string) {
			writeFile(t, src+"/mirrors/0123456789abcdef/config", "theirs")
		}, "mirrors"},
	}
	mirrors := map[string]func(t *testing.T, s *Syncer){
		"first clone": func(t *testing.T, s *Syncer) { writeFile(t, filepath.Join(s.Dir, "local.md"), "# local") },
		"mirror in place": func(t *testing.T, s *Syncer) {
			if _, _, err := s.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
		},
		"mirror unreadable": func(t *testing.T, s *Syncer) { plantCorruptMirror(t, s.Dir) },
	}
	for entry, tt := range entries {
		for mirror, prepare := range mirrors {
			for _, pinned := range []bool{false, true} {
				name := entry + "/" + mirror
				if pinned {
					name += "/pinned"
				}
				t.Run(name, func(t *testing.T) {
					src, dir := initBareUpstream(t), t.TempDir()
					s := &Syncer{URL: src, Dir: dir, Log: testLogger(), State: []string{
						filepath.Join(dir, "outcomes.jsonl"), filepath.Join(dir, "state", "audit.jsonl"), filepath.Join(dir, "mirrors"),
					}}
					follow := func() {
						if pinned {
							s.Branch = upstreamHead(t, src).String()
						}
					}
					follow()
					prepare(t, s)
					writeFile(t, filepath.Join(dir, "outcomes.jsonl"), "ours")
					writeFile(t, filepath.Join(dir, "state", "audit.jsonl"), "ours")
					before := filesIn(t, dir)

					tt.add(t, src)
					writeFile(t, filepath.Join(src, "new.md"), "# new")
					commitAll(t, src)
					follow()
					for range 2 { // refused again at the next tick
						_, _, err := s.Sync(context.Background())
						if err == nil || !strings.Contains(err.Error(), `"`+tt.name+`"`) {
							t.Fatalf("Sync = %v, want a refusal that names %q", err, tt.name)
						}
						if after := filesIn(t, dir); !maps.Equal(before, after) {
							t.Fatalf("the refused revision changed the files: %v, want %v", after, before)
						}
					}

					// With the path gone from the repository the sync works again.
					if err := os.RemoveAll(filepath.Join(src, strings.Split(tt.name, "/")[0])); err != nil {
						t.Fatal(err)
					}
					commitAll(t, src)
					follow()
					if _, _, err := s.Sync(context.Background()); err != nil {
						t.Fatalf("Sync once the path is gone: %v", err)
					}
					before["new.md"], before["init.md"] = "# new", "# init"
					if after := filesIn(t, dir); !maps.Equal(before, after) {
						t.Errorf("after recovery the files are %v, want %v", after, before)
					}
				})
			}
		}
	}
}

// The comparison follows links and case in the configured paths, not their spelling.
func TestSyncFindsStateHoweverItIsSpelled(t *testing.T) {
	for name, tt := range map[string]struct {
		state func(t *testing.T, dir string) (mirror, state string)
	}{
		"not clean": {func(_ *testing.T, dir string) (string, string) {
			return dir + "/", dir + "/x/..//outcomes.jsonl"
		}},
		"mirror reached through a link": {func(t *testing.T, dir string) (string, string) {
			link := filepath.Join(t.TempDir(), "link")
			symlink(t, dir, link)
			return link, filepath.Join(dir, "outcomes.jsonl")
		}},
		"state reached through a link": {func(t *testing.T, dir string) (string, string) {
			link := filepath.Join(t.TempDir(), "link")
			symlink(t, dir, link)
			return dir, filepath.Join(link, "outcomes.jsonl")
		}},
		"state is itself a link, reached through one": {func(t *testing.T, dir string) (string, string) {
			link := filepath.Join(t.TempDir(), "link")
			symlink(t, dir, link)
			symlink(t, filepath.Join(t.TempDir(), "elsewhere.jsonl"), filepath.Join(dir, "outcomes.jsonl"))
			writeFile(t, filepath.Join(dir, "outcomes.jsonl"), "ours")
			return dir, filepath.Join(link, "outcomes.jsonl")
		}},
		"another case above the mirror": {func(_ *testing.T, dir string) (string, string) {
			return dir, filepath.Join(strings.ToUpper(dir), "outcomes.jsonl")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			src := initBareUpstream(t)
			commitToUpstream(t, src, "outcomes.jsonl", "theirs")
			dir, state := tt.state(t, t.TempDir())
			s := &Syncer{URL: src, Dir: dir, Log: testLogger(), State: []string{state}}
			if _, _, err := s.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "outcomes.jsonl") {
				t.Errorf("Sync = %v, want a refusal that names outcomes.jsonl", err)
			}
		})
	}
}

func TestSyncAcceptsWhatIsNotState(t *testing.T) {
	src, dir := initBareUpstream(t), t.TempDir()
	files := []string{"outcomes.jsonl.md", "outcomes.md", "notes/outcomes.jsonl", "states/x.md", "state/readme.md"}
	for _, f := range files {
		commitToUpstream(t, src, f, "# "+f)
	}
	s := &Syncer{URL: src, Dir: dir, Log: testLogger(), State: []string{
		filepath.Join(dir, "outcomes.jsonl"), filepath.Join(dir, "state", "audit.jsonl"),
		filepath.Join(filepath.Dir(dir), "notes", "outcomes.jsonl"), dir, filepath.Dir(dir), "",
	}}
	if _, _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !exists(t, filepath.Join(dir, f)) {
			t.Errorf("%s is missing from the mirror", f)
		}
	}
}

// A mirror made before this rule may already track such a file. RunLore goes on with that
// revision, and the file stays when the repository drops it.
func TestSyncKeepsStateTheMirrorAlreadyTracks(t *testing.T) {
	src, dir := initBareUpstream(t), t.TempDir()
	commitToUpstream(t, src, "outcomes.jsonl", "theirs\n")
	old := &Syncer{URL: src, Dir: dir, Log: testLogger()}
	if _, _, err := old.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "outcomes.jsonl"), "theirs\nours\n")

	s := &Syncer{URL: src, Dir: dir, Log: testLogger(), State: []string{filepath.Join(dir, "outcomes.jsonl")}}
	changed, delta, err := s.Sync(context.Background())
	if err == nil || !changed || delta != nil {
		t.Fatalf("Sync = %v, %v, %v; want a refusal and the revision in place reported once", changed, delta, err)
	}
	if changed, _, err = s.Sync(context.Background()); err == nil || changed {
		t.Fatalf("second Sync = %v, %v; want a refusal and nothing new", changed, err)
	}

	if err := os.Remove(filepath.Join(src, "outcomes.jsonl")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "new.md"), "# new")
	commitAll(t, src)
	if changed, _, err = s.Sync(context.Background()); err != nil || !changed {
		t.Fatalf("Sync once the file is gone = %v, %v", changed, err)
	}
	assertState(t, dir, []string{"outcomes.jsonl"}, "theirs\nours\n")
	assertState(t, dir, []string{"new.md"}, "# new")
}

// Moving a pin keeps the files the repository does not track.
func TestSyncPinnedKeepsState(t *testing.T) {
	src, tagged := pinnedUpstream(t)
	dir := t.TempDir()
	state := []string{"outcomes.jsonl", filepath.Join("state", "audit.jsonl")}
	for _, f := range state {
		writeFile(t, filepath.Join(dir, f), "ours")
	}
	for _, rev := range []string{tagged.String(), upstreamHead(t, src).String(), "refs/tags/v1.0.0"} {
		s := &Syncer{URL: src, Branch: rev, Dir: dir, Log: testLogger()}
		if _, _, err := s.Sync(context.Background()); err != nil {
			t.Fatalf("pin %s: %v", rev, err)
		}
		assertState(t, dir, state, "ours")
		if got := exists(t, filepath.Join(dir, "later.md")); got != (rev == upstreamHead(t, src).String()) {
			t.Errorf("pin %s: later.md present = %v", rev, got)
		}
	}
}

// A file edited in the mirror is neither lost nor hidden: the sync says so, and RunLore
// goes on with the revision in place.
func TestSyncKeepsLocalEdits(t *testing.T) {
	src, dir := initBareUpstream(t), t.TempDir()
	if _, _, err := (&Syncer{URL: src, Dir: dir, Log: testLogger()}).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "init.md"), "# edited here")
	commitToUpstream(t, src, "init.md", "# changed upstream")

	s := &Syncer{URL: src, Dir: dir, Log: testLogger()}
	for i := range 2 {
		changed, _, err := s.Sync(context.Background())
		if err == nil || changed != (i == 0) {
			t.Fatalf("Sync %d = %v, %v; want an error, and the revision in place reported once", i, changed, err)
		}
		assertState(t, dir, []string{"init.md"}, "# edited here")
	}
}

// A branch whose history was rewritten is refused; one that only went back leaves the mirror
// ahead, which is said once.
func TestSyncRewrittenBranch(t *testing.T) {
	for _, diverged := range []bool{false, true} {
		src, dir := initBareUpstream(t), t.TempDir()
		first := upstreamHead(t, src)
		commitToUpstream(t, src, "second.md", "# second")
		s := &Syncer{URL: src, Dir: dir, Log: testLogger()}
		if _, _, err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		wt, err := openUpstream(t, src).Worktree()
		if err != nil {
			t.Fatal(err)
		}
		if err := wt.Reset(&git.ResetOptions{Mode: git.HardReset, Commit: first}); err != nil {
			t.Fatal(err)
		}
		if diverged {
			commitToUpstream(t, src, "other.md", "# other")
		}
		for i := range 2 {
			_, _, err := s.Sync(context.Background())
			if wantErr := diverged || i == 0; errors.Is(err, git.ErrNonFastForwardUpdate) != wantErr || (err != nil) != wantErr {
				t.Errorf("diverged %v, Sync %d = %v, want an error: %v", diverged, i, err, wantErr)
			}
		}
		if !exists(t, filepath.Join(dir, "second.md")) || exists(t, filepath.Join(dir, "other.md")) {
			t.Errorf("diverged %v: the mirror left its revision", diverged)
		}
	}
}

// A clone cut short before its files were written is made again.
func TestSyncRedoesAnUnfinishedClone(t *testing.T) {
	src, dir := initBareUpstream(t), t.TempDir()
	if _, err := git.PlainClone(dir, false, &git.CloneOptions{URL: src, NoCheckout: true}); err != nil {
		t.Fatal(err)
	}
	s := &Syncer{URL: src, Dir: dir, Log: testLogger()}
	if _, _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertState(t, dir, []string{"init.md"}, "# init")
}

// A restart during a refusal still loads the revision in place, and says at each tick, as
// an error, that the repository was refused.
func TestRunServesTheMirrorDuringARefusal(t *testing.T) {
	src, dir := initBareUpstream(t), t.TempDir()
	if _, _, err := (&Syncer{URL: src, Dir: dir, Log: testLogger()}).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	commitToUpstream(t, src, "outcomes.jsonl", "theirs")

	var logs bytes.Buffer
	tick := make(chan time.Time)
	s := &Syncer{URL: src, Dir: dir, tick: tick, State: []string{filepath.Join(dir, "outcomes.jsonl")},
		Log: slog.New(slog.NewTextHandler(&logs, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done, loads := make(chan struct{}), 0
	go func() {
		defer close(done)
		s.Run(ctx, time.Hour, func(*SyncDelta) error { loads++; return nil })
	}()
	waitCycle(t, tick) // the initial sync ended
	waitCycle(t, tick) // so did the first poll
	cancel()
	<-done
	if loads != 1 {
		t.Errorf("the mirror was loaded %d times, want once", loads)
	}
	if n := strings.Count(logs.String(), `level=ERROR msg="catalog git sync failed"`); n < 2 || !strings.Contains(logs.String(), "outcomes.jsonl") {
		t.Errorf("want one error per sync that names the file, got:\n%s", logs.String())
	}
}
