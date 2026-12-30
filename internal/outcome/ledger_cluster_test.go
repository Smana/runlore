// SPDX-License-Identifier: Apache-2.0

package outcome

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLedgerReadsOldEventsUnchanged(t *testing.T) {
	p := filepath.Join(t.TempDir(), "legacy.jsonl")
	// Legacy v0.25.0 JSONL lines: no cluster or environment fields.
	legacy := `{"event":"open","fingerprint":"fp1","kind":"recall","entry":"oom.md","at":"2026-01-10T10:00:00Z"}
{"event":"resolve","fingerprint":"fp1","at":"2026-01-10T10:05:00Z"}
{"event":"open","fingerprint":"fp2","kind":"recall","entry":"oom.md","at":"2026-01-10T11:00:00Z"}
{"event":"open","fingerprint":"fp3","kind":"recall","entry":"dns.md","at":"2026-01-10T12:00:00Z"}
`
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy ledger: %v", err)
	}

	l, err := New(p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	counts, err := l.OpenCounts()
	if err != nil {
		t.Fatalf("OpenCounts: %v", err)
	}

	oom := counts["oom.md"]
	wantConfirmed := time.Date(2026, 1, 10, 10, 5, 0, 0, time.UTC)
	if oom.Recalls != 2 || oom.Resolved != 1 || !oom.LastConfirmed.Equal(wantConfirmed) {
		t.Fatalf("oom.md = %+v, want recalls=2 resolved=1 confirmed=%v", oom, wantConfirmed)
	}
	if oom.ByCluster != nil {
		t.Fatalf("legacy oom.md ByCluster = %v, want nil", oom.ByCluster)
	}

	dns := counts["dns.md"]
	if dns.Recalls != 1 || dns.Resolved != 0 {
		t.Fatalf("dns.md = %+v, want recalls=1 resolved=0", dns)
	}
	if dns.ByCluster != nil {
		t.Fatalf("legacy dns.md ByCluster = %v, want nil", dns.ByCluster)
	}
}

func TestLedgerBreaksDownByCluster(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cluster.jsonl")
	l, err := New(p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t0 := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)

	// prod-a: open + resolve
	if err := l.Open(Event{
		Fingerprint: "fp-a",
		Kind:        "recall",
		Entry:       "oom.md",
		Cluster:     "prod-a",
		Environment: "prod",
		At:          t0,
	}); err != nil {
		t.Fatalf("Open prod-a: %v", err)
	}
	if _, ok, err := l.Resolve("fp-a", t0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("Resolve prod-a: ok=%v err=%v", ok, err)
	}

	// prod-b: open-only
	if err := l.Open(Event{
		Fingerprint: "fp-b",
		Kind:        "recall",
		Entry:       "oom.md",
		Cluster:     "prod-b",
		Environment: "prod",
		At:          t0.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("Open prod-b: %v", err)
	}

	check := func(label string, counts map[string]Aggregate) {
		t.Helper()
		got := counts["oom.md"]
		if got.Recalls != 2 || got.Resolved != 1 {
			t.Fatalf("%s: oom.md Recalls=%d Resolved=%d, want 2/1", label, got.Recalls, got.Resolved)
		}
		want := map[string]ClusterCounts{
			"prod-a": {Recalls: 1, Resolved: 1},
			"prod-b": {Recalls: 1, Resolved: 0},
		}
		if !maps.Equal(got.ByCluster, want) {
			t.Fatalf("%s: ByCluster = %+v, want %+v", label, got.ByCluster, want)
		}
	}

	counts, err := l.OpenCounts()
	if err != nil {
		t.Fatalf("OpenCounts: %v", err)
	}
	check("live", counts)

	// Reload from disk to verify JSON round-trip of cluster/environment fields.
	reloaded, err := New(p)
	if err != nil {
		t.Fatalf("reload New: %v", err)
	}
	reloadedCounts, err := reloaded.OpenCounts()
	if err != nil {
		t.Fatalf("reload OpenCounts: %v", err)
	}
	check("reloaded", reloadedCounts)

	// Resolve-before-open (early resolve branch in applyOpenLocked) also credits ByCluster.
	if _, _, err := reloaded.Resolve("fp-c", t0.Add(3*time.Minute)); err != nil {
		t.Fatalf("early Resolve prod-c: %v", err)
	}
	if err := reloaded.Open(Event{
		Fingerprint: "fp-c",
		Kind:        "recall",
		Entry:       "oom.md",
		Cluster:     "prod-c",
		Environment: "prod",
		StartedAt:   t0.Add(2 * time.Minute),
		At:          t0.Add(4 * time.Minute),
	}); err != nil {
		t.Fatalf("Open prod-c: %v", err)
	}
	afterEarly, err := reloaded.OpenCounts()
	if err != nil {
		t.Fatalf("after early resolve OpenCounts: %v", err)
	}
	wantEarly := ClusterCounts{Recalls: 1, Resolved: 1}
	if got := afterEarly["oom.md"].ByCluster["prod-c"]; got != wantEarly {
		t.Fatalf("early resolve ByCluster[prod-c] = %+v, want %+v", got, wantEarly)
	}
}

func TestFactorIgnoresByCluster(t *testing.T) {
	cases := []struct {
		name string
		base Aggregate
		by   map[string]ClusterCounts
		k    float64
	}{
		{
			name: "balanced clusters",
			base: Aggregate{Recalls: 4, Resolved: 3},
			by: map[string]ClusterCounts{
				"prod-a": {Recalls: 2, Resolved: 2},
				"prod-b": {Recalls: 2, Resolved: 1},
			},
			k: 2.0,
		},
		{
			name: "skewed failure on one cluster",
			base: Aggregate{Recalls: 5, Resolved: 2, FeedbackUp: 1, FeedbackDown: 1, Confirms: 1, Verified: 1, Failed: 1},
			by: map[string]ClusterCounts{
				"prod-a": {Recalls: 2, Resolved: 2},
				"prod-b": {Recalls: 3, Resolved: 0},
			},
			k: 2.0,
		},
		{
			name: "empty non-nil map",
			base: Aggregate{Recalls: 1, Resolved: 0},
			by:   map[string]ClusterCounts{},
			k:    4.0,
		},
	}
	for _, tc := range cases {
		withCluster := tc.base
		withCluster.ByCluster = tc.by
		if got, want := withCluster.Factor(tc.k), tc.base.Factor(tc.k); got != want {
			t.Errorf("%s: Factor with ByCluster = %v, without = %v", tc.name, got, want)
		}
	}
}

func TestLedgerCompactionPreservesPendingCluster(t *testing.T) {
	p := filepath.Join(t.TempDir(), "compact.jsonl")
	l, err := NewWithMaxEvents(p, 0)
	if err != nil {
		t.Fatalf("NewWithMaxEvents: %v", err)
	}
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	// Open a recall on prod-a (left unresolved before compaction).
	if err := l.Open(Event{
		Fingerprint: "fp-pending",
		Kind:        "recall",
		Entry:       "oom.md",
		Cluster:     "prod-a",
		Environment: "prod",
		At:          t0,
	}); err != nil {
		t.Fatalf("Open fp-pending: %v", err)
	}
	// Two more events so maxEvents=2 forces fp-pending into the checkpoint.
	if err := l.Open(Event{Fingerprint: "fp-pad-1", Kind: "fresh", At: t0.Add(time.Minute)}); err != nil {
		t.Fatalf("Open fp-pad-1: %v", err)
	}
	if err := l.Open(Event{Fingerprint: "fp-pad-2", Kind: "fresh", At: t0.Add(2 * time.Minute)}); err != nil {
		t.Fatalf("Open fp-pad-2: %v", err)
	}

	// Trigger compaction on load (3 events > maxEvents 2 => absorbs first 2 into checkpoint).
	if _, err := NewWithMaxEvents(p, 2); err != nil {
		t.Fatalf("compacting NewWithMaxEvents: %v", err)
	}

	// Verify the file on disk actually starts with a checkpoint line.
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open compacted ledger: %v", err)
	}
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		_ = f.Close()
		t.Fatalf("compacted ledger is empty")
	}
	var first Event
	if err := json.Unmarshal(sc.Bytes(), &first); err != nil {
		_ = f.Close()
		t.Fatalf("unmarshal checkpoint line: %v", err)
	}
	_ = f.Close()
	if first.Event != "checkpoint" || first.Checkpoint == nil {
		t.Fatalf("first line event=%q checkpoint=%v, want checkpoint", first.Event, first.Checkpoint)
	}

	// Reload from the compacted checkpoint file (exercises seedCheckpointLocked).
	reloaded, err := NewWithMaxEvents(p, 100)
	if err != nil {
		t.Fatalf("reload after compaction: %v", err)
	}

	// Resolve fp-pending after compaction and confirm prod-a gets Resolved=1.
	if _, ok, err := reloaded.Resolve("fp-pending", t0.Add(5*time.Minute)); err != nil || !ok {
		t.Fatalf("Resolve fp-pending: ok=%v err=%v", ok, err)
	}

	check := func(label string, counts map[string]Aggregate) {
		t.Helper()
		got := counts["oom.md"]
		if got.Recalls != 1 || got.Resolved != 1 {
			t.Fatalf("%s: oom.md Recalls=%d Resolved=%d, want 1/1", label, got.Recalls, got.Resolved)
		}
		want := ClusterCounts{Recalls: 1, Resolved: 1}
		if got.ByCluster["prod-a"] != want {
			t.Fatalf("%s: ByCluster[prod-a] = %+v, want %+v", label, got.ByCluster["prod-a"], want)
		}
	}

	counts, err := reloaded.OpenCounts()
	if err != nil {
		t.Fatalf("OpenCounts: %v", err)
	}
	check("after resolve", counts)

	// Reload once more to verify the compacted checkpoint + tail resolve replay cleanly.
	reloaded2, err := NewWithMaxEvents(p, 100)
	if err != nil {
		t.Fatalf("second reload: %v", err)
	}
	counts2, err := reloaded2.OpenCounts()
	if err != nil {
		t.Fatalf("second reload OpenCounts: %v", err)
	}
	check("reloaded after resolve", counts2)
}

func TestOpenCountsClonesByCluster(t *testing.T) {
	p := filepath.Join(t.TempDir(), "clone.jsonl")
	l, err := New(p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	if err := l.Open(Event{
		Fingerprint: "fp-1",
		Kind:        "recall",
		Entry:       "oom.md",
		Cluster:     "prod-a",
		At:          t0,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Mutating the returned ByCluster map must not leak into ledger state.
	snap, err := l.OpenCounts()
	if err != nil {
		t.Fatalf("OpenCounts: %v", err)
	}
	snap["oom.md"].ByCluster["prod-a"] = ClusterCounts{Recalls: 99, Resolved: 99}
	snap["oom.md"].ByCluster["injected"] = ClusterCounts{Recalls: 7, Resolved: 3}

	fresh, err := l.OpenCounts()
	if err != nil {
		t.Fatalf("second OpenCounts: %v", err)
	}
	want := map[string]ClusterCounts{"prod-a": {Recalls: 1, Resolved: 0}}
	if !maps.Equal(fresh["oom.md"].ByCluster, want) {
		t.Fatalf("ledger ByCluster mutated through snapshot: got %+v, want %+v", fresh["oom.md"].ByCluster, want)
	}

	// Concurrent Open/Resolve and OpenCounts (with snapshot mutation) under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 30 {
			fp := fmt.Sprintf("race-fp-%d", i)
			cluster := "prod-a"
			if i%2 == 1 {
				cluster = "prod-b"
			}
			_ = l.Open(Event{
				Fingerprint: fp,
				Kind:        "recall",
				Entry:       "oom.md",
				Cluster:     cluster,
				At:          t0.Add(time.Duration(i+1) * time.Second),
			})
			_, _, _ = l.Resolve(fp, t0.Add(time.Duration(i+2)*time.Second))
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			c, _ := l.OpenCounts()
			if bc := c["oom.md"].ByCluster; bc != nil {
				for k, v := range bc {
					_ = k
					_ = v
				}
				bc["mutated"] = ClusterCounts{Recalls: 1}
			}
		}
	}()
	wg.Wait()
}
