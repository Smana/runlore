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
	mu         sync.RWMutex
	state      map[string]telemetry.ClusterHealth
	watchEpoch uint64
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

// BeginWatches starts a new leadership watch epoch, resetting any previous
// watched state and marking each named cluster as watched (WatchUp=false).
// The returned epoch token gates SetWatchForEpoch and ClearWatchesForEpoch so
// late callbacks or demotion cleanups from a prior leadership term cannot
// corrupt a standby follower or a newer leader term.
func (h *Health) BeginWatches(clusters ...string) uint64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == nil {
		h.state = make(map[string]telemetry.ClusterHealth, len(clusters))
	}
	h.watchEpoch++
	for name, st := range h.state {
		st.Watched = false
		st.WatchUp = false
		h.state[name] = st
	}
	for _, cluster := range clusters {
		st := h.state[cluster]
		st.Watched = true
		st.WatchUp = false
		h.state[cluster] = st
	}
	return h.watchEpoch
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

// ClearWatches clears Watched and WatchUp across every tracked cluster and
// advances the watch epoch so a demoted leader stops emitting
// runlore_cluster_watch_up while in standby and ignores late callbacks from
// shutting-down informers.
func (h *Health) ClearWatches() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clearWatchesLocked()
}

// ClearWatchesForEpoch clears Watched and WatchUp only if epoch still matches
// the active watch epoch. A stale cleanup from an ended leadership term is a
// no-op once a newer term has called BeginWatches.
func (h *Health) ClearWatchesForEpoch(epoch uint64) {
	if h == nil || epoch == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchEpoch != epoch {
		return
	}
	h.clearWatchesLocked()
}

func (h *Health) clearWatchesLocked() {
	h.watchEpoch++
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

// SetWatch updates cluster's watcher liveness state while preserving its Up
// field. If cluster is not currently marked watched (e.g. standby follower or
// after ClearWatches), the update is ignored so late informer callbacks cannot
// resurrect runlore_cluster_watch_up.
func (h *Health) SetWatch(cluster string, up bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.state[cluster]
	if !ok || !st.Watched {
		return
	}
	st.WatchUp = up
	h.state[cluster] = st
}

// SetWatchForEpoch updates cluster's watcher liveness state only if epoch
// matches the active watch epoch and cluster is currently marked watched.
// Callbacks from invalidated or superseded epochs are silently ignored.
func (h *Health) SetWatchForEpoch(epoch uint64, cluster string, up bool) {
	if h == nil || epoch == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchEpoch != epoch {
		return
	}
	st, ok := h.state[cluster]
	if !ok || !st.Watched {
		return
	}
	st.WatchUp = up
	h.state[cluster] = st
}

// WatchCallback returns a watch-state callback scoped to epoch and cluster.
func (h *Health) WatchCallback(epoch uint64, cluster string) func(bool) {
	return func(up bool) {
		h.SetWatchForEpoch(epoch, cluster, up)
	}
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
