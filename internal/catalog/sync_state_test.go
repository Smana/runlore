// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// RunLore keeps its own state (the outcome ledger and the files beside it) in the
// mirror's directory. No sync failure may delete it.
func TestSyncFailureKeepsRunLoreState(t *testing.T) {
	const ledger = `{"event":"open"}` + "\n"
	state := []string{"outcomes.jsonl", "threads.jsonl", filepath.Join("state", "audit.jsonl")}

	tests := []struct {
		name     string
		sabotage func(t *testing.T, s *Syncer) // makes the first Sync drop the mirror
		wantErr  bool
	}{
		{"clone fails", func(t *testing.T, s *Syncer) {
			s.URL = filepath.Join(t.TempDir(), "missing")
		}, true},
		{"pin does not exist", func(_ *testing.T, s *Syncer) {
			s.Branch = "0123456789012345678901234567890123456789"
		}, true},
		{"mirror is corrupt", func(t *testing.T, s *Syncer) {
			plantCorruptMirror(t, s.Dir)
		}, false},
		{"mirror is corrupt and the clone fails", func(t *testing.T, s *Syncer) {
			plantCorruptMirror(t, s.Dir)
			s.URL = filepath.Join(t.TempDir(), "missing")
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := initBareUpstream(t)
			commitToUpstream(t, src, "incidents/kept.md", "# kept")
			commitToUpstream(t, src, "tools/check.sh", "new")
			good := Syncer{URL: src, Branch: "main", Dir: t.TempDir(), Log: testLogger()}
			for _, f := range state {
				writeFile(t, filepath.Join(good.Dir, f), ledger)
			}
			// Left by an older mirror: upstream has since removed one and changed the other.
			writeFile(t, filepath.Join(good.Dir, "incidents", "removed.md"), "# removed upstream")
			writeFile(t, filepath.Join(good.Dir, "tools", "check.sh"), "old")

			s := good
			tt.sabotage(t, &s)
			if _, _, err := s.Sync(context.Background()); (err != nil) != tt.wantErr {
				t.Fatalf("Sync error = %v, want error: %v", err, tt.wantErr)
			}
			assertState(t, good.Dir, state, ledger)
			if tt.wantErr {
				if _, err := os.Lstat(filepath.Join(good.Dir, ".git")); !os.IsNotExist(err) {
					t.Errorf("a failed clone left .git behind (%v): the next sync would not clone again", err)
				}
			}

			// The next tick, with the remote back, recovers and still keeps the state.
			if _, _, err := good.Sync(context.Background()); err != nil {
				t.Fatalf("Sync after recovery: %v", err)
			}
			assertState(t, good.Dir, state, ledger)
			if _, err := os.Stat(filepath.Join(good.Dir, "incidents", "removed.md")); !os.IsNotExist(err) {
				t.Errorf("an entry removed upstream is still in the mirror (%v)", err)
			}
			if b, _ := os.ReadFile(filepath.Join(good.Dir, "tools", "check.sh")); string(b) != "new" {
				t.Errorf("tools/check.sh = %q, want the upstream version", b)
			}
			if _, err := os.Stat(filepath.Join(good.Dir, "incidents", "kept.md")); err != nil {
				t.Errorf("upstream entry missing after recovery: %v", err)
			}
		})
	}
}

// A symlink in the mirror is removed, never followed.
func TestDropMirrorStaysInside(t *testing.T) {
	outside, dir := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.md"), "keep")
	for link, target := range map[string]string{"dir": outside, "file.md": filepath.Join(outside, "secret.md")} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := dropMirror(dir); err != nil {
		t.Fatal(err)
	}
	assertState(t, outside, []string{"secret.md"}, "keep")
	if _, err := os.Lstat(filepath.Join(dir, "file.md")); !os.IsNotExist(err) {
		t.Errorf("the Markdown symlink is still there (%v)", err)
	}
	if err := dropMirror(filepath.Join(dir, "missing")); err != nil {
		t.Errorf("missing directory: %v", err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertState(t *testing.T, dir string, files []string, want string) {
	t.Helper()
	for _, f := range files {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want it untouched", f, b, err)
		}
	}
}
