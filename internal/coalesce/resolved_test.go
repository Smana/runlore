// SPDX-License-Identifier: Apache-2.0

package coalesce

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/investigate"
)

func member(fp, title, sev string) investigate.Request {
	r := inc(title, "ns", sev, "GK")
	r.Fingerprint = fp
	return r
}

func fingerprints(batches [][]investigate.Request) []string {
	var out []string
	for _, b := range batches {
		for _, r := range b {
			out = append(out, r.Fingerprint)
		}
	}
	return out
}

func stormCfg() Config {
	return Config{Debounce: time.Minute, MaxBatch: 100, Cooldown: 10 * time.Minute}
}

func TestSetAsideIsBounded(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("first", "X", "critical"))
	for i := range 30 {
		c.Add(member(fmt.Sprint(i), "X", "critical"))
	}
	newer := member("0", "X", "critical")
	newer.Message = "newer"
	c.Add(newer)
	aside := c.recent["GK"].aside
	if len(aside) != 20 {
		t.Fatalf("want 20 set aside, got %d", len(aside))
	}
	if aside[0].Fingerprint != "0" || aside[0].Message != "newer" {
		t.Fatalf("want one entry per fingerprint with the newest content, got %+v", aside[0])
	}
}

func TestReleaseAddsNothing(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("b", "X", "critical"))
	c.Release([]string{"a"})
	c.Add(member("d", "X", "critical"))
	now = now.Add(time.Hour)
	c.sweep()
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a", "d"}) {
		t.Fatalf("want a then d and never b, got %v", got)
	}
}

func TestResolvedSetAsideAlertLeavesTheList(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("b", "X", "critical"))
	if !c.Resolved("b", false) {
		t.Fatal("b was set aside: it was never looked at")
	}
	c.Resolved("a", true)
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("want nothing added again, got %v", got)
	}
}

// A later batch of the same group must not make the cooldown forget who started it.
func TestResolveReleasesAfterASecondFlush(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("b", "X", "critical"))
	c.Add(member("d", "Y", "critical")) // a new alertname flushes during the cooldown
	c.Resolved("a", true)
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a", "d", "b"}) {
		t.Fatalf("want b added again, got %v", got)
	}
}

// Criticals are added again first: a warning added first would be batched with the
// critical and lead the batch, which would then not count as critical.
func TestResolveAddsCriticalsAgainFirst(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("w", "X", "warning"))
	c.Add(member("b", "X", "critical"))
	c.Resolved("a", true)
	if len(s.batches) != 2 || s.batches[1][0].Fingerprint != "b" {
		t.Fatalf("want b flushed first, got %v", fingerprints(s.batches))
	}
}

func TestResolvedAlertLeavesThePendingBatch(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "warning"))
	c.Add(member("b", "X", "warning"))
	c.Add(member("c", "X", "warning"))
	if !c.Resolved("a", false) {
		t.Fatal("a was waiting in a batch")
	}
	now = now.Add(time.Hour)
	c.sweep()
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("want b and c only, got %v", got)
	}

	now = now.Add(time.Hour)
	c.Add(member("d", "X", "warning"))
	c.Resolved("d", false)
	c.sweep()
	now = now.Add(time.Hour)
	c.sweep()
	if len(s.batches) != 1 {
		t.Fatalf("a batch whose alerts all resolved must not flush, got %v", fingerprints(s.batches))
	}
}

// A nil *Coalescer inside an interface is not a nil interface.
func TestResolvedAndReleaseOnNil(t *testing.T) {
	var c *Coalescer
	if c.Resolved("a", true) {
		t.Fatal("nothing to resolve")
	}
	c.Release([]string{"a"})
}

// An investigation can wait longer than the cooldown: for its next try, or for a slot.
// The alerts folded into it must still be looked at when it is dropped.
func TestSetAsideOutlivesTheCooldown(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("b", "X", "critical"))
	now = now.Add(time.Hour)
	c.sweep()
	c.Resolved("a", true)
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("want b added again an hour later, got %v", got)
	}

	now = now.Add(asideKeep + time.Minute)
	c.sweep()
	if len(c.recent) != 0 {
		t.Fatalf("want every group forgotten in the end, got %d", len(c.recent))
	}
}

// Keeping the set-aside alerts must not make the cooldown itself longer, nor carry the
// alertnames it covered into the next one.
func TestNextCooldownStartsFresh(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("b", "X", "critical"))
	now = now.Add(11 * time.Minute)
	c.sweep()
	c.Add(member("y", "Y", "critical")) // the cooldown is over: a new one starts
	c.Add(member("x", "X", "critical")) // X was only covered by the previous one
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a", "y", "x"}) {
		t.Fatalf("want a, y and x flushed, got %v", got)
	}
	c.Resolved("a", true) // a still waited: b must not have been lost
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a", "y", "x", "b"}) {
		t.Fatalf("want b added again, got %v", got)
	}
}

// An alert that was set aside and then looked at in a later batch is no longer aside.
func TestFlushedAlertIsNoLongerAside(t *testing.T) {
	now := time.Unix(0, 0)
	s := &sink{}
	c := newAt(stormCfg(), s, &now)
	c.Add(member("a", "X", "critical"))
	c.Add(member("b", "X", "critical"))
	now = now.Add(11 * time.Minute)
	c.Add(member("b", "X", "critical"))
	c.Resolved("a", true)
	if got := fingerprints(s.batches); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("want b looked at once, got %v", got)
	}
}
