// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const halfYear = 180 * 24 * time.Hour

func daysAgo(n int) time.Time { return time.Now().Add(-time.Duration(n) * 24 * time.Hour) }

// seedForget records trigger "a", last seen 200 days ago, and "b", seen yesterday.
func seedForget(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "o.jsonl")
	l, err := New(p)
	must(t, err)
	for _, tk := range []string{"a", "b"} {
		at := daysAgo(200)
		if tk == "b" {
			at = daysAgo(1)
		}
		must(t, l.Open(Event{Fingerprint: "fp-" + tk, TriggerKey: tk, Kind: "recall", Entry: "x.md",
			CuratedURL: "u-" + tk, Verdict: "resource_change", At: at}))
		must(t, l.Feedback(tk, "down", "u1", at))
		must(t, l.Silence(tk, time.Hour, "u1", at))
		must(t, l.Confirm("x.md", tk, "d", at))
	}
	return p
}

func openForgetting(t *testing.T, p string, forgetAfter time.Duration) *Ledger {
	t.Helper()
	l, _, err := OpenOrSetAside(p, DefaultMaxEvents, forgetAfter)
	must(t, err)
	return l
}

type forgetView struct {
	A, B       TriggerRecurrence
	Contested  []ContestedTrigger
	Counts     map[string]Aggregate
	Open, Pend []string
}

func viewOf(t *testing.T, l *Ledger) forgetView {
	t.Helper()
	counts, err := l.OpenCounts()
	must(t, err)
	v := forgetView{A: l.Recurrence("a"), B: l.Recurrence("b"), Contested: l.ContestedTriggers(), Counts: counts}
	for _, fp := range []string{"fp-a", "fp-b"} {
		if _, ok := l.open[fp]; ok {
			v.Open = append(v.Open, fp)
		}
		if len(l.pendingOpens[fp]) > 0 {
			v.Pend = append(v.Pend, fp)
		}
	}
	return v
}

func assertForgotA(t *testing.T, l *Ledger) {
	t.Helper()
	v := viewOf(t, l)
	if !reflect.DeepEqual(v.A, TriggerRecurrence{}) {
		t.Errorf("A = %+v, want nothing", v.A)
	}
	if v.B.Count != 1 || v.B.FeedbackDown != 1 || v.B.CuratedURL != "u-b" {
		t.Errorf("B = %+v, want intact", v.B)
	}
	if len(v.Contested) != 1 || v.Contested[0].TriggerKey != "b" || v.Contested[0].Confirms != 1 {
		t.Errorf("contested = %+v, want B alone", v.Contested)
	}
	if !reflect.DeepEqual(v.Open, []string{"fp-b"}) || !reflect.DeepEqual(v.Pend, []string{"fp-b"}) {
		t.Errorf("open = %v, pending = %v, want fp-b", v.Open, v.Pend)
	}
	// Votes and recalls already counted for an entry stay counted.
	if a := v.Counts["x.md"]; a.Recalls != 2 || a.FeedbackDown != 2 || a.Confirms != 2 {
		t.Errorf("x.md = %+v, want unchanged", a)
	}
}

func TestForgetAfter(t *testing.T) {
	l := openForgetting(t, seedForget(t), halfYear)
	assertForgotA(t, l)
	if n := len(l.votes) + len(l.triggerConfirms); n != 2 {
		t.Errorf("votes+confirms = %d, want B's two", n)
	}
}

func TestForgetSurvivesReload(t *testing.T) {
	p := seedForget(t)
	first := viewOf(t, openForgetting(t, p, halfYear))
	l := openForgetting(t, p, halfYear)
	if second := viewOf(t, l); !reflect.DeepEqual(first, second) {
		t.Fatalf("first %+v\nsecond %+v", first, second)
	}
	must(t, l.Reload())
	assertForgotA(t, l)
}

func TestForgetZeroKeepsAll(t *testing.T) {
	l := openForgetting(t, seedForget(t), 0)
	if v := viewOf(t, l); v.A.Count != 1 || v.A.FeedbackDown != 1 || len(v.Open) != 2 {
		t.Fatalf("A must be kept: %+v", v)
	}
}

func TestForgetKeepsARunningSilence(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	l, err := New(p)
	must(t, err)
	must(t, l.Open(Event{Fingerprint: "fp-a", TriggerKey: "a", At: daysAgo(200)}))
	must(t, l.Silence("a", 400*24*time.Hour, "u1", daysAgo(200)))
	got := openForgetting(t, p, halfYear).Recurrence("a")
	if got.Count != 1 || got.SilencedUntil.IsZero() {
		t.Fatalf("a silenced trigger must be kept: %+v", got)
	}
}

// A forgotten trigger that fires again starts from nothing, and the next replay of
// the same file must not bring its old history back.
func TestForgottenTriggerStaysForgottenWhenSeenAgain(t *testing.T) {
	p := seedForget(t)
	l := openForgetting(t, p, halfYear)
	must(t, l.Open(Event{Fingerprint: "fp-a", TriggerKey: "a", At: time.Now()}))
	for range 2 {
		if got := l.Recurrence("a"); got.Count != 1 || got.FeedbackDown != 0 || got.Concluded() || got.CuratedURL != "" {
			t.Fatalf("A = %+v, want one fresh occurrence", got)
		}
		must(t, l.Reload())
	}
}

// Compaction folds only the oldest lines: a trigger seen again in the retained tail
// is not old, however old its first lines are.
func TestForgetCompactionKeepsATriggerSeenInTheTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	l, err := New(p)
	must(t, err)
	must(t, l.Open(Event{Fingerprint: "1", TriggerKey: "a", At: daysAgo(200)}))
	must(t, l.Open(Event{Fingerprint: "other", TriggerKey: "b", At: daysAgo(150)}))
	must(t, l.Open(Event{Fingerprint: "2", TriggerKey: "a", At: daysAgo(100)}))
	for range 2 {
		c, _, err := OpenOrSetAside(p, 2, halfYear)
		must(t, err)
		if got := c.Recurrence("a").Count; got != 2 {
			t.Fatalf("Count = %d, want 2", got)
		}
	}
	b, err := os.ReadFile(p)
	must(t, err)
	if !strings.HasPrefix(string(b), `{"event":"checkpoint"`) {
		t.Fatalf("pre-condition: the file must have been compacted: %s", b)
	}
}

// Compaction must not carry an old incident or trigger into the checkpoint.
func TestForgetCompactionDropsTheOld(t *testing.T) {
	p := seedForget(t)
	_, _, err := OpenOrSetAside(p, 3, halfYear)
	must(t, err)
	// Read it back without forgetting: what is gone is gone from the file.
	l, err := New(p)
	must(t, err)
	if got := l.Recurrence("a"); got.Count != 0 || got.FeedbackDown != 0 {
		t.Fatalf("A survived in the checkpoint: %+v", got)
	}
	if _, ok := l.open["fp-a"]; ok {
		t.Fatal("A's incident survived in the checkpoint")
	}
}
