// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"maps"
	"sync"

	"github.com/Smana/runlore/internal/telemetry"
)

// Health tracks live reachability and GitOps watcher state for configured
// clusters in a thread-safe map suitable for Prometheus/OTel gauge scrapes.
type Health struct {
	mu    sync.RWMutex
	state map[string]telemetry.ClusterHealth
}

// NewHealth returns a Health tracker seeded with a zero ClusterHealth entry
// for each configured cluster name.
func NewHealth(names []string) *Health {
	state := make(map[string]telemetry.ClusterHealth, len(names))
	for _, name := range names {
		state[name] = telemetry.ClusterHealth{}
	}
	return &Health{state: state}
}

// MarkWatched marks cluster as actively watched by a GitOps watcher so
// runlore_cluster_watch_up is emitted only for clusters watched on the leader.
func (h *Health) MarkWatched(cluster string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == nil {
		h.state = make(map[string]telemetry.ClusterHealth)
	}
	st := h.state[cluster]
	st.Watched = true
	h.state[cluster] = st
}

// ClearWatches clears Watched and WatchUp across every tracked cluster so a
// demoted leader stops emitting runlore_cluster_watch_up while in standby.
func (h *Health) ClearWatches() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, st := range h.state {
		st.Watched = false
		st.WatchUp = false
		h.state[name] = st
	}
}

// SetProbe updates the reachability state for r.Cluster while preserving its
// Watched and WatchUp fields.
func (h *Health) SetProbe(r ProbeResult) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == nil {
		h.state = make(map[string]telemetry.ClusterHealth)
	}
	st := h.state[r.Cluster]
	st.Up = r.Reachable && r.Err == nil
	h.state[r.Cluster] = st
}

// SetWatch marks cluster as watched and updates its watcher liveness state
// while preserving its Up field.
func (h *Health) SetWatch(cluster string, up bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == nil {
		h.state = make(map[string]telemetry.ClusterHealth)
	}
	st := h.state[cluster]
	st.Watched = true
	st.WatchUp = up
	h.state[cluster] = st
}

// Snapshot returns a cloned copy of the current per-cluster health map so
// callers can iterate or mutate the result without affecting the tracker.
func (h *Health) Snapshot() map[string]telemetry.ClusterHealth {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return maps.Clone(h.state)
}
