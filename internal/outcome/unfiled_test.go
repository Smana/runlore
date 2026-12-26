// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// threeViews runs check on the live ledger, on a reload, and on what a compaction that
// folded everything wrote.
func threeViews(t *testing.T, write func(*Ledger), check func(*testing.T, *Ledger)) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "outcomes.jsonl")
	open := func(bound int) *Ledger {
		t.Helper()
		l, err := NewWithMaxEvents(p, bound)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	live := open(0)
	write(live)
	t.Run("live", func(t *testing.T) { check(t, live) })
	t.Run("reload", func(t *testing.T) { check(t, open(0)) })
	compact(t, p, open)
	t.Run("compaction", func(t *testing.T) { check(t, open(0)) })
}

// compact folds every event of the ledger at p into a checkpoint.
func compact(t *testing.T, p string, open func(int) *Ledger) {
	t.Helper()
	// Two more lines, so that there is something over the bound of one, whatever was written.
	l := open(0)
	for range 2 {
		if err := l.Confirm("filler.md", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	open(1)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 1 || !strings.Contains(lines[0], `"event":"checkpoint"`) {
		t.Fatalf("not compacted: %d lines", len(lines))
	}
}

func TestUnfiledRecords(t *testing.T) {
	now := time.Now()
	const day = 24 * time.Hour
	threeViews(t, func(l *Ledger) {
		for _, u := range []Unfiled{
			{Resource: "infra/a", Cause: "old", At: now.Add(-40 * day)},
			{Resource: "infra/b", AlertResource: "apps/c", Cause: "earlier", TriggerKey: "k", At: now.Add(-10 * day)},
			{Resource: "infra/a", Cause: "later", At: now.Add(-time.Hour)},
		} {
			if err := l.RecordUnfiled(u); err != nil {
				t.Fatal(err)
			}
		}
	}, func(t *testing.T, l *Ledger) {
		got := l.UnfiledSince(now.Add(-30 * day))
		if len(got) != 2 || got[0].Cause != "later" || got[1].Cause != "earlier" {
			t.Fatalf("UnfiledSince = %+v, want later then earlier", got)
		}
		if u := got[1]; u.Resource != "infra/b" || u.AlertResource != "apps/c" || u.TriggerKey != "k" || !u.At.Equal(now.Add(-10*day)) {
			t.Fatalf("record = %+v", u)
		}
	})
}

func TestUnfiledExpiredRecordsLeaveTheCheckpoint(t *testing.T) {
	p := filepath.Join(t.TempDir(), "outcomes.jsonl")
	l, err := NewWithMaxEvents(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.RecordUnfiled(Unfiled{Cause: "expired-cause", At: time.Now().Add(-31 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	compact(t, p, func(bound int) *Ledger {
		t.Helper()
		l, err := NewWithMaxEvents(p, bound)
		if err != nil {
			t.Fatal(err)
		}
		return l
	})
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "expired-cause") {
		t.Fatalf("an expired record survived the compaction: %s", b)
	}
}

// The checkpoint is one line and the reader refuses a line over 1 MiB, so the records
// kept are bounded: the worst case must still load.
func TestUnfiledRecordsAreBounded(t *testing.T) {
	now := time.Now()
	worst := strings.Repeat("<", 500) // JSON spells each as \u003c
	threeViews(t, func(l *Ledger) {
		for i := range maxUnfiled + 5 {
			if err := l.RecordUnfiled(Unfiled{Resource: "ns/r", Cause: worst, TriggerKey: fmt.Sprint(i),
				At: now.Add(time.Duration(i) * time.Millisecond)}); err != nil {
				t.Fatal(err)
			}
		}
	}, func(t *testing.T, l *Ledger) {
		got := l.UnfiledSince(now.Add(-time.Hour))
		if len(got) != maxUnfiled {
			t.Fatalf("kept %d, want %d", len(got), maxUnfiled)
		}
		if oldest := got[len(got)-1].TriggerKey; oldest != "5" {
			t.Fatalf("oldest kept = %q, want 5", oldest)
		}
	})
}

func TestUnfiledDisabledLedger(t *testing.T) {
	l, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	// An error, so that the caller files instead of losing the finding.
	if err := l.RecordUnfiled(Unfiled{Cause: "x", At: time.Now()}); err == nil {
		t.Fatal("a disabled ledger remembered nothing and said nothing")
	}
}

func TestResolvedSince(t *testing.T) {
	start := time.Now().Add(-10 * time.Minute)
	for _, tc := range []struct {
		name  string
		steps func(l *Ledger)
		want  bool
	}{
		{"never resolved", func(*Ledger) {}, false},
		{"resolved during the investigation", func(l *Ledger) { resolveAt(t, l, "fp", start.Add(time.Minute)) }, true},
		{"resolved at its start", func(l *Ledger) { resolveAt(t, l, "fp", start) }, true},
		{"an older resolve of the same alert", func(l *Ledger) { resolveAt(t, l, "fp", start.Add(-time.Minute)) }, false},
		{"a resolve of another alert", func(l *Ledger) { resolveAt(t, l, "other", start.Add(time.Minute)) }, false},
		// The resolve pairs with an earlier open, so it is not left pending.
		{"resolved while an earlier look was open", func(l *Ledger) {
			if err := l.Open(Event{Fingerprint: "fp", At: start.Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
			resolveAt(t, l, "fp", start.Add(time.Minute))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			threeViews(t, tc.steps, func(t *testing.T, l *Ledger) {
				if got := l.ResolvedSince("fp", start); got != tc.want {
					t.Fatalf("ResolvedSince = %v, want %v", got, tc.want)
				}
				if l.ResolvedSince("fp", time.Time{}) {
					t.Fatal("an unknown start must not count as resolved since")
				}
			})
		})
	}
}

func resolveAt(t *testing.T, l *Ledger, fp string, at time.Time) {
	t.Helper()
	if _, _, err := l.Resolve(fp, at); err != nil {
		t.Fatal(err)
	}
}

func TestResolvedSinceReFire(t *testing.T) {
	l, err := New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-10 * time.Minute)
	resolveAt(t, l, "fp", start.Add(time.Minute))
	l.Firing("fp")
	if l.ResolvedSince("fp", start) {
		t.Fatal("an alert that fired again is not resolved")
	}
	resolveAt(t, l, "fp", start.Add(2*time.Minute))
	if !l.ResolvedSince("fp", start) {
		t.Fatal("it resolved again")
	}
}

func TestResolvedSinceIsBounded(t *testing.T) {
	l, err := New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := range maxLastResolves + 100 {
		resolveAt(t, l, fmt.Sprint(i), now.Add(time.Duration(i)*time.Millisecond))
	}
	if n := len(l.lastResolve); n > maxLastResolves {
		t.Fatalf("%d resolve times kept, want at most %d", n, maxLastResolves)
	}
	if !l.ResolvedSince(fmt.Sprint(maxLastResolves+99), now) {
		t.Fatal("the newest resolve was dropped")
	}
}
