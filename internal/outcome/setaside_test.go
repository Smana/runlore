// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func noRetryDelay(t *testing.T) {
	t.Helper()
	old := retryDelay
	retryDelay = 0
	t.Cleanup(func() { retryDelay = old })
}

// assertWorks proves the ledger is enabled, empty of the old state and durable.
func assertWorks(t *testing.T, l *Ledger) {
	t.Helper()
	if !l.Enabled() {
		t.Fatal("ledger is disabled")
	}
	if err := l.Open(Event{Fingerprint: "new", TriggerKey: "new", At: time.Now()}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := l.Recurrence("new").Count; got != 1 {
		t.Fatalf("Count = %d, want 1", got)
	}
}

func openOrSetAside(t *testing.T, path string) (*Ledger, string) {
	t.Helper()
	noRetryDelay(t)
	l, aside, err := OpenOrSetAside(path, DefaultMaxEvents, 0)
	if err != nil {
		t.Fatalf("OpenOrSetAside: %v", err)
	}
	return l, aside
}

func TestLedgerReadsALineOverOneMiB(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	for i := range 30000 {
		_, _ = fmt.Fprintf(f, `{"event":"open","fingerprint":"f%d","trigger_key":"trigger-%d","at":%q}`+"\n", i, i, at.Format(time.RFC3339Nano))
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWithMaxEvents(p, 5000); err != nil {
		t.Fatalf("first open: %v", err)
	}
	l, err := NewWithMaxEvents(p, 5000)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	if got := l.Recurrence("trigger-0").Count; got != 1 {
		t.Fatalf("Count = %d, want 1", got)
	}
}

func TestSetAsideAllCorrupt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	garbage := []byte("one\ntwo\nthree\n")
	if err := os.WriteFile(p, garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	l, aside := openOrSetAside(t, p)
	if aside == "" {
		t.Fatal("nothing was set aside")
	}
	if b, err := os.ReadFile(aside); err != nil || string(b) != string(garbage) {
		t.Fatalf("aside content = %q, %v", b, err)
	}
	if s := l.Status(); s.Events != 0 {
		t.Fatalf("Events = %d, want 0", s.Events)
	}
	assertWorks(t, l)
}

func TestSetAsideUnreadable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, aside := openOrSetAside(t, p)
	if _, err := os.Stat(filepath.Join(aside, "x")); aside == "" || err != nil {
		t.Fatalf("aside = %q, %v", aside, err)
	}
	assertWorks(t, l)
}

func TestSomeCorruptLinesAreSkipped(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	body := "garbage\n" +
		`{"event":"open","fingerprint":"a","trigger_key":"a","at":"2026-01-01T00:00:00Z"}` + "\n" +
		`{"event":"open","fingerprint":"b","trigger_key":"b","at":"2026-01-01T00:00:00Z"}` // no final newline
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	l, aside := openOrSetAside(t, p)
	if aside != "" {
		t.Fatalf("set aside %q, want nothing", aside)
	}
	if l.Recurrence("a").Count != 1 || l.Recurrence("b").Count != 1 {
		t.Fatal("both events must be loaded")
	}
}

func TestEmptyFileIsNotSetAside(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l, aside := openOrSetAside(t, p)
	if aside != "" {
		t.Fatalf("set aside %q, want nothing", aside)
	}
	assertWorks(t, l)
}

func TestSetAsideKeepsThree(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "o.jsonl")
	old := func(i int) string { return fmt.Sprintf("%s.unreadable-2020010%dT000000Z", p, i) }
	for i := 1; i <= 5; i++ {
		if err := os.WriteFile(old(i), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(p, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, aside := openOrSetAside(t, p)
	got, err := filepath.Glob(p + ".unreadable-*")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{old(4), old(5), aside}; !slices.Equal(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
}

func TestSetAsideRenameFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	noRetryDelay(t)
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "o.jsonl")
	if err := os.WriteFile(p, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: a read-only directory is the case under test
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: restore so TempDir can clean up
	l, aside, err := OpenOrSetAside(p, DefaultMaxEvents, 0)
	if err == nil || aside != "" {
		t.Fatalf("aside = %q, err = %v; want an error and nothing moved", aside, err)
	}
	if l == nil || l.Enabled() {
		t.Fatal("want a disabled ledger")
	}
	if err := l.Open(Event{Fingerprint: "f", At: time.Now()}); err != nil {
		t.Fatalf("disabled Open: %v", err)
	}
}

// Two replicas can find the same unreadable file: the slower one must not lose its ledger
// because the other already moved the file away.
func TestSetAsideAlreadyMovedByAnotherReplica(t *testing.T) {
	noRetryDelay(t)
	p := filepath.Join(t.TempDir(), "o.jsonl")
	if err := os.WriteFile(p, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRename := rename
	t.Cleanup(func() { rename = oldRename })
	rename = func(from, to string) error {
		if err := os.Remove(from); err != nil { // the other replica was faster
			return err
		}
		return oldRename(from, to)
	}
	l, aside, err := OpenOrSetAside(p, DefaultMaxEvents, 0)
	if err != nil || aside != "" {
		t.Fatalf("aside = %q, err = %v; want a ledger and nothing to announce", aside, err)
	}
	assertWorks(t, l)
}
