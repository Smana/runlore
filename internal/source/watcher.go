// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"log/slog"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/trigger"
)

// RunWatcher starts a single Watcher source and drains its Requests into enq,
// applying dedup + debounce: dedup (when non-nil) suppresses repeated failures
// for the same workload (key "cluster/namespace/name" when Request.Cluster is
// set, or "namespace/name" in single-cluster mode); deb (when non-nil) delays
// enqueue until the failure persists (a zero-window debouncer enqueues
// immediately). A watch error is logged and the source is skipped.
func RunWatcher(ctx context.Context, name string, w WatcherSource, enq investigate.Enqueuer, dedup *trigger.Deduper, deb *investigate.Debouncer, log *slog.Logger) {
	ch, err := w.Watch(ctx)
	if err != nil {
		if log != nil {
			log.Error("source watch failed", "source", name, "err", err)
		}
		return
	}
	go drainWatch(ctx, ch, enq, dedup, deb)
}

// RunWatchers starts each Watcher source in built via RunWatcher, sharing dedup
// and deb across them. A watch error is logged and that source skipped, without
// affecting siblings.
func RunWatchers(ctx context.Context, built []Built, enq investigate.Enqueuer, dedup *trigger.Deduper, deb *investigate.Debouncer, log *slog.Logger) {
	for _, b := range built {
		if b.Desc.Kind != Watcher {
			continue
		}
		RunWatcher(ctx, b.Desc.Name, b.Impl.(WatcherSource), enq, dedup, deb, log)
	}
}

func watcherDedupKey(r investigate.Request) string {
	key := r.Workload.Namespace + "/" + r.Workload.Name
	if r.Cluster != "" {
		return r.Cluster + "/" + key
	}
	return key
}

func drainWatch(ctx context.Context, ch <-chan investigate.Request, enq investigate.Enqueuer, dedup *trigger.Deduper, deb *investigate.Debouncer) {
	for {
		select {
		case <-ctx.Done():
			return
		case r, ok := <-ch:
			if !ok {
				return
			}
			if dedup != nil && dedup.Seen(watcherDedupKey(r)) {
				continue
			}
			if deb != nil {
				go deb.Debounce(ctx, r, enq)
			} else {
				enq.Enqueue(r)
			}
		}
	}
}
