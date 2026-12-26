// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A ledger step: "open" (with a trigger key), "quiet" (a batch constituent, no key) or "repeat".
type repeatStep struct {
	kind string
	at   time.Duration
	url  string
}

func apply(t *testing.T, l *Ledger, base time.Time, steps []repeatStep) {
	t.Helper()
	for i, s := range steps {
		var err error
		at := base.Add(s.at)
		switch s.kind {
		case "repeat":
			err = l.Repeat("k", at)
		case "open":
			err = l.Open(Event{Fingerprint: "fp", TriggerKey: "k", At: at, Verdict: "action_suggested", CuratedURL: s.url})
		case "quiet":
			err = l.Open(Event{Fingerprint: "fp" + strings.Repeat("x", i), At: at})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRepeatStreak(t *testing.T) {
	const hour = time.Hour
	open := func(at time.Duration) repeatStep { return repeatStep{kind: "open", at: at} }
	rep := func(at time.Duration) repeatStep { return repeatStep{kind: "repeat", at: at} }
	quiet := repeatStep{kind: "quiet", at: hour}
	for _, tc := range []struct {
		name  string
		steps []repeatStep
		want  int
	}{
		{"one open", []repeatStep{open(0)}, 0},
		{"repeat then open", []repeatStep{open(0), rep(hour), open(hour)}, 1},
		{"the first look already knows the cause", []repeatStep{rep(0), open(0)}, 1},
		{"two pairs", []repeatStep{open(0), rep(hour), open(hour), rep(2 * hour), open(2 * hour)}, 2},
		{"an open without a repeat resets", []repeatStep{open(0), rep(hour), open(hour), open(2 * hour)}, 0},
		{"a gap over 24 hours resets", []repeatStep{open(0), rep(hour), open(hour), rep(26 * hour), open(26 * hour)}, 0},
		{"a gap of 24 hours does not", []repeatStep{open(0), rep(24 * hour), open(24 * hour)}, 1},
		{"a repeat alone waits for its open", []repeatStep{open(0), rep(hour)}, 0},
		{"two repeats before one open count once", []repeatStep{open(0), rep(hour), rep(hour), open(hour)}, 1},
		{"a coalesced batch of three raises once", []repeatStep{open(0), rep(hour), open(hour), quiet, quiet}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Live, then after a reload, then after a compaction at every possible cut.
			for keep := 0; keep <= len(tc.steps); keep++ {
				p := filepath.Join(t.TempDir(), "outcomes.jsonl")
				l, err := NewWithMaxEvents(p, 0)
				if err != nil {
					t.Fatal(err)
				}
				apply(t, l, time.Now().Add(-48*hour), tc.steps)
				if got := l.Recurrence("k").Streak; got != tc.want {
					t.Fatalf("live streak = %d, want %d", got, tc.want)
				}
				reloaded, err := NewWithMaxEvents(p, keep) // 0 reloads without compacting
				if err != nil {
					t.Fatal(err)
				}
				if got := reloaded.Recurrence("k").Streak; got != tc.want {
					t.Fatalf("maxEvents %d: streak after reload = %d, want %d", keep, got, tc.want)
				}
				again, err := NewWithMaxEvents(p, 0) // reads back what the compaction wrote
				if err != nil {
					t.Fatal(err)
				}
				if got := again.Recurrence("k").Streak; got != tc.want {
					t.Fatalf("maxEvents %d: streak from the checkpoint = %d, want %d", keep, got, tc.want)
				}
			}
		})
	}
}

// A compaction can fall between a repeat and the open that consumes it.
func TestRepeatPendingSurvivesCompaction(t *testing.T) {
	p := filepath.Join(t.TempDir(), "outcomes.jsonl")
	l, err := NewWithMaxEvents(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	apply(t, l, now, []repeatStep{{kind: "open"}, {kind: "repeat", at: time.Hour}})
	if _, err := NewWithMaxEvents(p, 1); err != nil { // folds everything into the checkpoint
		t.Fatal(err)
	}
	after, err := NewWithMaxEvents(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	apply(t, after, now, []repeatStep{{kind: "open", at: time.Hour}})
	if got := after.Recurrence("k").Streak; got != 1 {
		t.Fatalf("streak = %d, want 1", got)
	}
}

// A repeat files nothing, so its open has no link: the trigger keeps the one it had.
func TestRepeatKeepsTheKBLink(t *testing.T) {
	p := filepath.Join(t.TempDir(), "outcomes.jsonl")
	l, err := NewWithMaxEvents(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://kb/pr/7"
	apply(t, l, time.Now(), []repeatStep{{kind: "open", url: url}, {kind: "repeat"}, {kind: "open", at: time.Hour}})
	check := func(l *Ledger) {
		t.Helper()
		r := l.Recurrence("k")
		if r.CuratedURL != url || r.Conclusive.CuratedURL != url {
			t.Fatalf("links = %q and %q, want %q", r.CuratedURL, r.Conclusive.CuratedURL, url)
		}
	}
	check(l)
	reloaded, err := NewWithMaxEvents(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	check(reloaded)
	apply(t, l, time.Now(), []repeatStep{{kind: "open", at: 2 * time.Hour}})
	if got := l.Recurrence("k").CuratedURL; got != "" {
		t.Fatalf("an open with no repeat keeps no link, got %q", got)
	}
}

func TestRepeatOldCheckpointAndEmptyKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "outcomes.jsonl")
	old := `{"event":"checkpoint","fingerprint":"","at":"2026-01-01T00:00:00Z","checkpoint":{"by_trigger":{"k":{"count":4,"last":"2026-01-01T00:00:00Z"}}}}` + "\n"
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Recurrence("k"); r.Count != 4 || r.Streak != 0 {
		t.Fatalf("old checkpoint = %+v, want count 4 and streak 0", r)
	}
	if err := l.Repeat("", time.Now()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != old {
		t.Fatalf("a repeat without a trigger key must write nothing, got %s", b)
	}
}
