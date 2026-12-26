// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	kbIndexStart = "<!-- runlore:generated:start -->"
	kbIndexEnd   = "<!-- runlore:generated:end -->"
)

func kbIndexDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	writeEntryFile(t, dir, "incidents/a.md", "---\ntype: Incident\ntitle: Harbor down\ndescription: valkey down\ntimestamp: \"2026-07-03T10:00:00Z\"\n---\nbody\n")
	for name, content := range files {
		writeEntryFile(t, dir, name, content)
	}
	return dir
}

func readKBFile(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if os.IsNotExist(err) {
		return "<absent>"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestKBIndexRewritesBothBlocks(t *testing.T) {
	block := kbIndexStart + "\n" + kbIndexEnd + "\n"
	dir := kbIndexDir(t, map[string]string{"index.md": "# KB\n\n" + block, "log.md": "# Log\n\n" + block})
	var out bytes.Buffer
	if err := runKBIndex([]string{dir}, &out); err != nil {
		t.Fatal(err)
	}
	if got := readKBFile(t, dir, "index.md"); !strings.Contains(got, "- [Harbor down](incidents/a.md) — valkey down") {
		t.Errorf("index.md = %q", got)
	}
	if got := readKBFile(t, dir, "log.md"); !strings.Contains(got, "## 2026-07-03\n\n* **Creation**: Added [Harbor down](incidents/a.md).") {
		t.Errorf("log.md = %q", got)
	}
	for _, want := range []string{"index.md: updated", "log.md: updated"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q lacks %q", out.String(), want)
		}
	}
	out.Reset()
	if err := runKBIndex([]string{dir, "--check"}, &out); err != nil {
		t.Errorf("--check after a rewrite: %v (%s)", err, out.String())
	}
}

func TestKBIndexCheckWritesNothingAndFails(t *testing.T) {
	stale := kbIndexStart + "\nold\n" + kbIndexEnd + "\n"
	dir := kbIndexDir(t, map[string]string{"index.md": stale, "log.md": stale})
	var out bytes.Buffer
	err := runKBIndex([]string{dir, "--check"}, &out)
	if err == nil || !strings.Contains(err.Error(), "out of date") || !strings.Contains(err.Error(), "index.md") || !strings.Contains(err.Error(), "log.md") {
		t.Fatalf("err = %v", err)
	}
	if readKBFile(t, dir, "index.md") != stale || readKBFile(t, dir, "log.md") != stale {
		t.Fatal("--check wrote")
	}
}

// A file without markers is the owner's layout: left alone, and not "out of date".
func TestKBIndexLeavesUnmarkedFilesAlone(t *testing.T) {
	dir := kbIndexDir(t, map[string]string{"index.md": "# mine\n"})
	for _, args := range [][]string{{dir}, {dir, "--check"}} {
		var out bytes.Buffer
		if err := runKBIndex(args, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "--init") {
			t.Errorf("%v: output %q does not say how to opt in", args, out.String())
		}
		if readKBFile(t, dir, "index.md") != "# mine\n" || readKBFile(t, dir, "log.md") != "<absent>" {
			t.Fatalf("%v wrote", args)
		}
	}
}

func TestKBIndexInit(t *testing.T) {
	dir := kbIndexDir(t, map[string]string{"index.md": "# mine\n"})
	var out bytes.Buffer
	if err := runKBIndex([]string{"--init", dir}, &out); err != nil {
		t.Fatal(err)
	}
	if got := readKBFile(t, dir, "index.md"); !strings.HasPrefix(got, "# mine\n\n"+kbIndexStart) || !strings.Contains(got, "incidents/a.md") {
		t.Errorf("index.md = %q", got)
	}
	if got := readKBFile(t, dir, "log.md"); !strings.HasPrefix(got, "# Knowledge catalog update log\n\n"+kbIndexStart) || !strings.Contains(got, "incidents/a.md") {
		t.Errorf("log.md = %q", got)
	}
}

func TestKBIndexRefusesABrokenBlock(t *testing.T) {
	broken := kbIndexStart + "\nmine\n"
	dir := kbIndexDir(t, map[string]string{"index.md": broken})
	for _, args := range [][]string{{dir}, {dir, "--init"}, {dir, "--check"}} {
		if err := runKBIndex(args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "index.md") {
			t.Errorf("%v: err = %v", args, err)
		}
		if readKBFile(t, dir, "index.md") != broken {
			t.Fatalf("%v wrote", args)
		}
	}
}

// The catalog is PR-written and this runs in CI: a symlinked index.md must not reach outside it.
func TestKBIndexDoesNotFollowASymlinkOutOfTheCatalog(t *testing.T) {
	dir := kbIndexDir(t, nil)
	outside := filepath.Join(t.TempDir(), "victim.md")
	victim := kbIndexStart + "\n" + kbIndexEnd + "\n"
	if err := os.WriteFile(outside, []byte(victim), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "index.md")); err != nil {
		t.Fatal(err)
	}
	if err := runKBIndex([]string{dir}, &bytes.Buffer{}); err == nil {
		t.Error("want an error")
	}
	if got, _ := os.ReadFile(outside); string(got) != victim { //nolint:gosec // test-owned path
		t.Fatalf("wrote outside the catalog: %q", got)
	}
}

func TestKBIndexUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"a", "b"}} {
		if err := runKBIndex(args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "usage: lore kb index") {
			t.Errorf("%v: err = %v", args, err)
		}
	}
}
