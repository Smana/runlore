// SPDX-License-Identifier: Apache-2.0

package app

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/coalesce"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

const (
	missedGroupWait = time.Minute // alerts given up within it share one message
	missedEvery     = time.Hour   // one report per alert in this time
	missedNamed     = 5           // alerts named in a message; the others are counted
)

var missedReasons = map[investigate.GiveUp]string{
	investigate.GaveUpModelFailed: "the model did not answer after 4 tries",
	investigate.GaveUpRefused:     "the model refused the request",
	investigate.GaveUpNoSlot:      "the hourly limit left no free slot in time",
}

// missedReporter groups the requests given up within a minute into one message, and reports a
// trigger at most once per hour. It lives as long as the process, not a leadership term, and
// sends on its own goroutines.
type missedReporter struct {
	sink          providers.MissedNotifier // nil: there is nowhere to say it
	log           *slog.Logger
	now           func() time.Time
	after         func(time.Duration) <-chan time.Time
	clusterLabels []string

	mu       sync.Mutex
	group    providers.Missed     // what waits for the end of the minute
	last     map[string]time.Time // when each alert was last reported
	drained  chan struct{}        // closed by Drain
	draining bool
	sends    sync.WaitGroup // one per group being waited for
}

func newMissedReporter(sink providers.MissedNotifier, log *slog.Logger) *missedReporter {
	return &missedReporter{
		sink: sink, log: log, now: time.Now, after: time.After,
		clusterLabels: []string{"cluster"},
		last:          map[string]time.Time{}, drained: make(chan struct{}),
	}
}

func (m *missedReporter) withClusterLabels(labels []string) *missedReporter {
	if len(labels) == 0 {
		m.clusterLabels = []string{"cluster"}
		return m
	}
	m.clusterLabels = slices.Clone(labels)
	return m
}

func (m *missedReporter) labels() []string {
	if len(m.clusterLabels) == 0 {
		return []string{"cluster"}
	}
	return m.clusterLabels
}

// missedSinkOf keeps a nil *notify.Multi (no model configured) a nil interface.
func missedSinkOf(n *notify.Multi) providers.MissedNotifier {
	if n == nil {
		return nil
	}
	return n
}

// onGiveUp is what the queue does with a request it gives up: the cooldown of the group it
// started ends, so that the next alert of the group is looked at, and the request is reported.
func onGiveUp(cz *coalesce.Coalescer, missed *missedReporter) func(context.Context, investigate.Request, investigate.GiveUp) {
	return func(_ context.Context, r investigate.Request, why investigate.GiveUp) {
		cz.Release(r.Fingerprints) // no-op without a coalescer
		missed.Add(r, why)
	}
}

// reportKey identifies an alert for the once-per-hour limit.
func reportKey(r investigate.Request) string {
	if r.TriggerKey != "" {
		return r.TriggerKey
	}
	key := string(r.Source) + "|" + r.Workload.Namespace + "/" + r.Workload.Name + "|" + r.Title
	if r.Cluster != "" {
		return r.Cluster + "|" + key
	}
	return key
}

// Add reports r within a minute. It never blocks on the sink.
func (m *missedReporter) Add(r investigate.Request, why investigate.GiveUp) {
	if m.sink == nil {
		return
	}
	// A batch stands for several alerts: it is left out only when all were just reported.
	keys := r.BatchKeys
	if len(keys) == 0 {
		keys = []string{reportKey(r)}
	}
	if why == investigate.GaveUpNoClusterLabel || why == investigate.GaveUpClusterNotConfigured {
		suffix := "|" + string(why)
		if why == investigate.GaveUpClusterNotConfigured {
			suffix += "|" + cmp.Or(r.Cluster, clusters.FirstLabelValue(r.Labels, m.labels()))
		}
		qualified := make([]string, len(keys))
		for i, k := range keys {
			qualified[i] = k + suffix
		}
		keys = qualified
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if !slices.ContainsFunc(keys, func(k string) bool {
		at, ok := m.last[k]
		return !ok || now.Sub(at) >= missedEvery
	}) {
		return
	}
	for _, k := range keys {
		m.last[k] = now
	}

	first := len(m.group.Alerts) == 0
	if len(m.group.Alerts) < missedNamed {
		m.group.Alerts = append(m.group.Alerts, missedAlert(r, why, m.labels()))
	} else {
		m.group.More++
	}
	switch {
	case m.draining: // no minute is left to wait
		go m.send(context.Background(), m.takeLocked())
	case first:
		m.sends.Add(1)
		go m.sendAfter(m.after(missedGroupWait))
	}
}

// missedAlert describes r. A batch is named by its summary and all its resources.
func missedAlert(r investigate.Request, why investigate.GiveUp, clusterLabels []string) providers.MissedAlert {
	var resources []string
	if ref := r.Workload.Ref(); ref != "" {
		resources = append(resources, ref)
	}
	resources = append(resources, r.CoalescedWorkloads...)
	return providers.MissedAlert{
		Title:    redact.Secrets(cmp.Or(r.BatchSummary, r.Title)),
		Resource: redact.Secrets(strings.Join(resources, ", ")),
		Reason:   missedReason(r, why, clusterLabels),
	}
}

func missedReason(r investigate.Request, why investigate.GiveUp, clusterLabels []string) string {
	labels := clusterLabels
	if len(labels) == 0 {
		labels = []string{"cluster"}
	}
	switch why {
	case investigate.GaveUpNoClusterLabel:
		return fmt.Sprintf("the alert carries none of the cluster labels (%s)", strings.Join(labels, ", "))
	case investigate.GaveUpClusterNotConfigured:
		val := redact.Secrets(cmp.Or(r.Cluster, clusters.FirstLabelValue(r.Labels, labels)))
		return fmt.Sprintf("cluster %q is not configured", val)
	default:
		return missedReasons[why]
	}
}

// takeLocked removes what waits and forgets the reports older than an hour. Callers hold m.mu.
func (m *missedReporter) takeLocked() providers.Missed {
	group := m.group
	m.group = providers.Missed{}
	now := m.now()
	for k, at := range m.last {
		if now.Sub(at) >= missedEvery {
			delete(m.last, k)
		}
	}
	return group
}

// sendAfter sends the group when its minute ends, unless Drain takes it first.
func (m *missedReporter) sendAfter(due <-chan time.Time) {
	defer m.sends.Done()
	select {
	case <-m.drained:
		return
	case <-due:
	}
	m.mu.Lock()
	if m.draining { // Drain has taken the group
		m.mu.Unlock()
		return
	}
	group := m.takeLocked()
	m.mu.Unlock()
	m.send(context.Background(), group)
}

// send hands group to the sink, which retries what may pass and logs what fails.
func (m *missedReporter) send(ctx context.Context, group providers.Missed) {
	if err := m.sink.DeliverMissed(ctx, group); err != nil {
		m.log.Debug("not-investigated message not delivered at once", "err", err)
	}
}

// Drain sends what is waiting, within ctx.
func (m *missedReporter) Drain(ctx context.Context) {
	m.mu.Lock()
	var group providers.Missed
	if !m.draining {
		m.draining = true
		close(m.drained)
		group = m.takeLocked()
	}
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if len(group.Alerts) > 0 {
			m.send(ctx, group)
		}
		m.sends.Wait()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
