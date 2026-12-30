// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"errors"
	"sync"
	"testing"

	"github.com/Smana/runlore/internal/telemetry"
)

func TestHealthSetProbeAndWatchSnapshot(t *testing.T) {
	h := NewHealth([]string{"prod-eu", "prod-us"})

	// Initial state is seeded with zero values for every configured cluster.
	snap := h.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("len(Snapshot()) = %d, want 2", len(snap))
	}
	for _, name := range []string{"prod-eu", "prod-us"} {
		got, ok := snap[name]
		if !ok {
			t.Fatalf("Snapshot() missing seeded cluster %q", name)
		}
		if got != (telemetry.ClusterHealth{}) {
			t.Fatalf("Snapshot()[%q] = %+v, want zero value", name, got)
		}
	}

	// MarkWatched sets Watched=true without marking the watcher up or cluster up.
	h.MarkWatched("prod-eu")
	snap = h.Snapshot()
	wantEU := telemetry.ClusterHealth{Up: false, Watched: true, WatchUp: false}
	if got := snap["prod-eu"]; got != wantEU {
		t.Fatalf("after MarkWatched: prod-eu = %+v, want %+v", got, wantEU)
	}
	if got := snap["prod-us"]; got.Watched {
		t.Fatalf("prod-us unexpectedly marked watched: %+v", got)
	}

	// SetProbe(reachable, nil err) sets Up=true and preserves Watched/WatchUp.
	h.SetProbe(ProbeResult{Cluster: "prod-eu", Reachable: true})
	snap = h.Snapshot()
	wantEU = telemetry.ClusterHealth{Up: true, Watched: true, WatchUp: false}
	if got := snap["prod-eu"]; got != wantEU {
		t.Fatalf("after reachable SetProbe: prod-eu = %+v, want %+v", got, wantEU)
	}

	// SetWatch updates WatchUp and sets Watched=true while preserving Up.
	h.SetWatch("prod-eu", true)
	snap = h.Snapshot()
	wantEU = telemetry.ClusterHealth{Up: true, Watched: true, WatchUp: true}
	if got := snap["prod-eu"]; got != wantEU {
		t.Fatalf("after SetWatch(true): prod-eu = %+v, want %+v", got, wantEU)
	}

	// SetProbe with an error (even if Reachable is true) or Reachable=false marks Up=false
	// while preserving Watched and WatchUp.
	h.SetProbe(ProbeResult{Cluster: "prod-eu", Reachable: true, Err: errors.New("timeout")})
	snap = h.Snapshot()
	wantEU = telemetry.ClusterHealth{Up: false, Watched: true, WatchUp: true}
	if got := snap["prod-eu"]; got != wantEU {
		t.Fatalf("after errored SetProbe: prod-eu = %+v, want %+v", got, wantEU)
	}

	h.SetProbe(ProbeResult{Cluster: "prod-us", Reachable: true})
	h.SetProbe(ProbeResult{Cluster: "prod-us", Reachable: false})
	snap = h.Snapshot()
	if got := snap["prod-us"]; got != (telemetry.ClusterHealth{}) {
		t.Fatalf("after unreachable SetProbe: prod-us = %+v, want zero value", got)
	}

	// SetWatch(false) flips WatchUp to false while keeping Watched=true and Up intact.
	h.SetProbe(ProbeResult{Cluster: "prod-eu", Reachable: true})
	h.SetWatch("prod-eu", false)
	snap = h.Snapshot()
	wantEU = telemetry.ClusterHealth{Up: true, Watched: true, WatchUp: false}
	if got := snap["prod-eu"]; got != wantEU {
		t.Fatalf("after SetWatch(false): prod-eu = %+v, want %+v", got, wantEU)
	}

	// Snapshot returns an isolated clone; mutating it must not affect internal state.
	snap["prod-eu"] = telemetry.ClusterHealth{Up: false, Watched: false, WatchUp: false}
	snap["injected"] = telemetry.ClusterHealth{Up: true, Watched: true, WatchUp: true}
	delete(snap, "prod-us")

	fresh := h.Snapshot()
	if got := fresh["prod-eu"]; got != wantEU {
		t.Fatalf("Snapshot() not isolated: prod-eu = %+v, want %+v", got, wantEU)
	}
	if _, exists := fresh["injected"]; exists {
		t.Fatalf("Snapshot() not isolated: unexpected key %q", "injected")
	}
	if _, exists := fresh["prod-us"]; !exists {
		t.Fatalf("Snapshot() not isolated: prod-us deleted from tracker")
	}

	// Concurrent reads and writes must be race-free under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 50 {
				if (id+j)%2 == 0 {
					h.SetProbe(ProbeResult{Cluster: "prod-eu", Reachable: j%3 != 0})
					h.SetWatch("prod-eu", j%2 == 0)
					h.MarkWatched("prod-us")
				} else {
					s := h.Snapshot()
					_ = s["prod-eu"]
					s["prod-eu"] = telemetry.ClusterHealth{}
				}
			}
		}(i)
	}
	wg.Wait()
}
