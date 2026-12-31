// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/whatchanged"
)

// IncidentTimelineTool fuses timestamped facts from several datasources into ONE
// chronologically-sorted, bounded view, so the model sees "the incident, ordered"
// instead of stitching timestamps across separate tool outputs. It fans out to
// whichever providers are wired (GitOps changes, cloud control-plane changes, kube
// events), skipping absent ones, then merges + sorts by timestamp and caps the
// output.
//
// This is a READ-ONLY correlation view built entirely from provider methods that
// already exist (GitOpsProvider.Changes, CloudProvider.CloudChanges, KubeReader
// events) — it adds no new provider interface method. A row's WHEN is the whole
// point, so a fact with a zero timestamp is dropped (it can't be placed on a line).
type IncidentTimelineTool struct {
	// GitOps supplies the change spine (Flux/ArgoCD revision history). Diff is never
	// resolved here — the timeline is a fused chronology, not a diff view.
	GitOps providers.GitOpsProvider
	// Kube supplies windowed Kubernetes Events. It is the same reader that backs
	// kube_events; the timeline prefers its EventWindower when available so a busy
	// namespace still surfaces the newest in-window events. Optional (nil ⇒ skipped).
	Kube providers.KubeReader
	// Cloud supplies mutating cloud control-plane changes from the provider's audit
	// log (CloudTrail on AWS, Cloud Audit Logs on GCP). Optional (nil ⇒ skipped) — it
	// is only wired on a cloud-enabled deployment.
	Cloud providers.CloudProvider
}

const (
	// maxTimelineRows caps how many chronological rows a single incident_timeline
	// call renders; the oldest are left out first. A busy namespace can produce many
	// events + changes; the cap keeps the fused view from flooding the context.
	maxTimelineRows = 60
	// maxTimelineBytes hard-caps the rendered timeline size so a single pathological
	// row (a huge workload name / message) can't blow the context even under the row
	// cap. It is a belt-and-braces backstop on top of maxTimelineRows.
	maxTimelineBytes = 8000
	// defaultTimelineSinceMinutes bounds the default lookback so the tool can't
	// silently scan an unbounded history; the model may widen it via since_minutes.
	defaultTimelineSinceMinutes = 120
	// maxTimelineSinceMinutes caps the lookback so a runaway argument can't turn the
	// fused view into a full-history scan (one week).
	maxTimelineSinceMinutes = 7 * 24 * 60
	// perRowMsgCap trims an individual row's free-text (a Change diff summary or an
	// event message) so one verbose line can't dominate the fused view.
	perRowMsgCap = 160
)

// Name returns the tool name registered with the model.
func (t IncidentTimelineTool) Name() string { return "incident_timeline" }

// Description returns the human-readable tool description advertised to the model.
//
// Only the cloud clause is rendered; the rest is a literal. This tool is registered
// whenever ANY of its three datasources is wired, so on a GCP deployment it ships to
// the model alongside cloud_what_changed — and naming CloudTrail here while
// cloud_what_changed correctly names Cloud Audit Logs would leave the model holding
// two different beliefs about the same data, which is worse than either one being
// wrong. Nothing else in the sentence is cloud-specific, so nothing else moves.
func (t IncidentTimelineTool) Description() string {
	v := vocabularyFor(t.Cloud)
	return "Build ONE time-sorted incident timeline for a namespace by fusing GitOps changes " +
		"(deploys/reconciles + what the diff touched), cloud control-plane changes " +
		fmt.Sprintf("(%s: %s)", v.AuditLog, v.TimelineExamples) +
		", and Kubernetes Warning Events — merged and ordered by " +
		"timestamp so you see the incident chronology at a glance instead of stitching timestamps " +
		"across separate tools. USE THIS EARLY to establish the sequence (\"deploy at 14:02 → first " +
		"crash at 14:33\"), then drill into a specific row with what_changed / kube_events / " +
		"cloud_what_changed. Each row is tagged with its datasource: [git] [flux] [argocd] [cloud] " +
		"[event]. since_minutes bounds the window (default 120)."
}

// Schema returns the JSON Schema for the tool's arguments.
func (t IncidentTimelineTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"namespace":{"type":"string"},` +
		`"since_minutes":{"type":"integer","description":"lookback window in minutes (default 120)"}},` +
		`"required":["namespace"]}`
}

// timelineRow is one fused, timestamped fact in the incident chronology.
type timelineRow struct {
	when time.Time
	tag  string // datasource: git | flux | argocd | cloud | event
	text string // one-line rendering (already trimmed)
}

// Call fans out to the wired providers, merges their timestamped facts, sorts them
// chronologically, and renders a bounded view. Absent providers are skipped; a
// per-provider error contributes a note line rather than failing the whole call, so
// partial correlation still helps.
func (t IncidentTimelineTool) Call(ctx context.Context, args string) (string, error) {
	var in struct {
		Namespace    string `json:"namespace"`
		SinceMinutes int    `json:"since_minutes"`
	}
	if err := json.Unmarshal([]byte(args), &in); err != nil {
		return "", fmt.Errorf("parse args: %w", err)
	}
	since := in.SinceMinutes
	if since <= 0 {
		since = defaultTimelineSinceMinutes
	}
	if since > maxTimelineSinceMinutes {
		since = maxTimelineSinceMinutes
	}
	end := time.Now()
	window := providers.TimeWindow{Start: end.Add(-time.Duration(since) * time.Minute), End: end}

	// Share one clone across the GitOps fan-out: with a window set, Changes clones the
	// source repo per in-window revision, and several Kustomizations/Applications often
	// share one source — without this each would re-clone (mirrors what_changed).
	ctx, done := whatchanged.WithCloneCache(ctx)
	defer done()

	// Read side by side: every source shares the call's one deadline, and a Git source that
	// takes all of it to clone must not leave the others none.
	facts := make([]timelineFacts, 3)
	var wg sync.WaitGroup
	if t.GitOps != nil {
		wg.Go(func() { facts[0] = t.gitopsFacts(ctx, in.Namespace, window) })
	}
	if t.Cloud != nil {
		wg.Go(func() { facts[1] = t.cloudFacts(ctx, window) })
	}
	if t.Kube != nil {
		wg.Go(func() { facts[2] = t.eventFacts(ctx, in.Namespace, since) })
	}
	wg.Wait()
	var rows []timelineRow
	var notes []string
	unread := false
	for i, f := range facts {
		rows, notes = append(rows, f.rows...), append(notes, f.notes...)
		if f.unread != nil {
			unread = true
			recordGap(ctx, t.Name(), []string{"GitOps changes", "cloud changes", "Kubernetes events"}[i]+
				" of namespace "+in.Namespace, f.unread.Error())
		}
	}

	if len(rows) == 0 {
		// "No facts" is only true of the sources that answered.
		empty := "(no dated GitOps/cloud changes and no Warning events)"
		if unread {
			empty = "(some sources could not be read in full)"
		}
		msg := fmt.Sprintf("no timestamped facts to build a timeline for namespace %q in the last %dm %s",
			in.Namespace, since, empty)
		if len(notes) > 0 {
			msg += "\n" + strings.Join(notes, "\n")
		}
		return msg, nil
	}

	// Oldest → newest: reading top-to-bottom IS the incident sequence.
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].when.Before(rows[j].when) })

	layout := "15:04:05"
	if since > 24*60 {
		layout = "2006-01-02 15:04:05"
	}
	var head strings.Builder
	for _, n := range notes {
		head.WriteString(n + "\n")
	}
	// Fill from the newest row back, so that both limits drop the oldest: the crash
	// is at the end. The newest row is kept whatever the notes take.
	const leftOut = "… %d older rows left out (narrow the window with since_minutes)\n"
	size := head.Len() + len(leftOut) + 8
	var lines []string
	for i := len(rows) - 1; i >= 0 && len(lines) < maxTimelineRows; i-- {
		line := fmt.Sprintf("%s [%s] %s\n", rows[i].when.UTC().Format(layout), rows[i].tag, rows[i].text)
		if size += len(line); size > maxTimelineBytes && len(lines) > 0 {
			break
		}
		lines = append(lines, line)
	}
	if older := len(rows) - len(lines); older > 0 {
		fmt.Fprintf(&head, leftOut, older)
		recordGap(ctx, t.Name(), "timeline of namespace "+in.Namespace,
			fmt.Sprintf("only the newest %d rows shown", len(lines)))
	}
	slices.Reverse(lines)
	return head.String() + strings.Join(lines, ""), nil
}

// timelineFacts is what one source adds to the timeline: its dated rows, and the notes that say
// what it could not answer.
type timelineFacts struct {
	rows   []timelineRow
	notes  []string
	unread error // why this source was not read in full; nil when it was
}

// gitopsFacts returns the GitOps changes (the deploy/reconcile spine). Each carries an engine-specific
// tag (flux/argocd) and, when present, the from→to revision so a row reads like a
// deploy. A change with no When is dropped — a timeline needs a wall-clock anchor.
func (t IncidentTimelineTool) gitopsFacts(ctx context.Context, namespace string, window providers.TimeWindow) (f timelineFacts) {
	sel := providers.Selector{Namespace: namespace}
	changes, lk, err := changesWithLookup(ctx, t.GitOps, window, sel)
	switch {
	case err != nil:
		f.unread = err
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			f.unread = errors.New("timed out")
		}
		f.notes = append(f.notes, trimRow(fmt.Sprintf("(gitops changes error: %v", err))+")")
	case len(changes) == 0:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			f.unread = errors.New("timed out")
			f.notes = append(f.notes, "(gitops changes timed out before Git history could be read)")
		} else {
			// The empty message below says "no dated GitOps changes", which is a claim about
			// the world. It is only true if the enumeration actually resolved something; when
			// it did not — nothing managed here, an undiffable object, a REFUSED source read —
			// say what was established instead. Same defect what_changed carried, and this is
			// the other Changes consumer.
			f.notes = append(f.notes, "("+gitopsChangesAnswer(fmt.Sprintf("namespace %q", namespace), lk)+")")
		}
	default:
		undated := 0
		for _, c := range changes {
			if c.When.IsZero() {
				undated++
				continue
			}
			recordObserved(ctx, c.Workload)
			f.rows = append(f.rows, timelineRow{when: c.When, tag: changeTag(c.Engine), text: renderChangeRow(c)})
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The provider fell back to current-revision metadata after Git history
			// enumeration (RevisionsInWindow) timed out; record the timeout as a gap
			// instead of presenting the fallback as a complete timeline.
			f.unread = errors.New("timed out")
			f.notes = append(f.notes, "(gitops Git history timed out; showing current revision only)")
		}
		// Dropping these silently is how "no dated GitOps changes" can be printed while
		// the provider returned changes: the timeline needs a wall-clock anchor, but their
		// absence is a gap in THIS tool, not evidence that nothing was deployed.
		if undated > 0 {
			f.notes = append(f.notes, fmt.Sprintf("(%d GitOps change(s) matched but carry no "+
				"timestamp, so they are not on the timeline — this tool needs a wall-clock "+
				"anchor; query what_changed for them)", undated))
		}
	}
	return f
}

// cloudFacts returns the cloud control-plane changes, from whichever audit log the provider reads.
// Selector is namespace-agnostic (cloud events are cluster/account/project-scoped),
// so we pass an empty selector and let the provider return the window's mutating
// events.
func (t IncidentTimelineTool) cloudFacts(ctx context.Context, window providers.TimeWindow) (f timelineFacts) {
	changes, err := t.Cloud.CloudChanges(ctx, providers.Selector{}, window, providers.CloudChangeFilter{})
	if err != nil {
		f.unread = err
		f.notes = append(f.notes, trimRow(fmt.Sprintf("(cloud changes error: %v", err))+")")
	} else {
		for _, c := range changes {
			if c.When.IsZero() {
				continue
			}
			f.rows = append(f.rows, timelineRow{when: c.When, tag: "cloud", text: renderCloudRow(c)})
		}
	}
	return f
}

// eventFacts returns the Kubernetes Warning Events, windowed when the reader supports it (mirrors
// kube_events) so a busy namespace still yields the newest in-window events.
func (t IncidentTimelineTool) eventFacts(ctx context.Context, namespace string, since int) (f timelineFacts) {
	events, err := t.timelineEvents(ctx, namespace, since)
	switch {
	case errors.Is(err, providers.ErrEventsCapped):
		f.unread = err
		f.notes = append(f.notes, fmt.Sprintf("(kube events: %v; newer events may be missing)", err))
	case err != nil:
		f.unread = err
		f.notes = append(f.notes, trimRow(fmt.Sprintf("(kube events error: %v", err))+")")
		return f
	}
	for _, e := range events {
		if e.LastSeen.IsZero() {
			continue
		}
		f.rows = append(f.rows, timelineRow{when: e.LastSeen, tag: "event", text: renderEventRow(e)})
	}
	return f
}

// timelineEvents returns Warning events for the namespace, preferring the windowed
// reader (EventWindower) so the newest in-window events are reachable in a busy
// namespace; it falls back to the un-windowed Events for readers that don't
// implement it (fakes, alternate backends), exactly like kube_events.
func (t IncidentTimelineTool) timelineEvents(ctx context.Context, namespace string, sinceMinutes int) ([]providers.KubeEvent, error) {
	if w, ok := t.Kube.(providers.EventWindower); ok {
		return w.EventsSince(ctx, namespace, "", true, sinceMinutes)
	}
	return t.Kube.Events(ctx, namespace, "", true)
}

// changeTag maps a GitOps engine to a compact datasource tag; an unknown engine
// falls back to the generic "git" so the row is still attributable.
func changeTag(e providers.Engine) string {
	switch e {
	case providers.EngineFlux:
		return "flux"
	case providers.EngineArgoCD:
		return "argocd"
	default:
		return "git"
	}
}

// renderChangeRow renders a GitOps change as one compact line: the owning workload,
// the change type, and — when known — the from→to revision, so a row reads like a
// deploy ("payments ToRev abc123").
func renderChangeRow(c providers.Change) string {
	var b strings.Builder
	name := c.Workload.Name
	if name == "" {
		name = c.Workload.Namespace
	}
	fmt.Fprintf(&b, "%s %s", c.Workload.Kind, name)
	if c.Type != "" {
		fmt.Fprintf(&b, " (%s)", c.Type)
	}
	if c.ToRev != "" {
		fmt.Fprintf(&b, " ToRev %s", shortRev(c.ToRev))
	}
	if c.ManagedBy != "" && c.ManagedBy != name {
		fmt.Fprintf(&b, " by %s", c.ManagedBy)
	}
	return trimRow(b.String())
}

// renderCloudRow renders a cloud control-plane change: the acting service and the
// affected resource (and the action verb when the provider stashed it in Source.Path).
func renderCloudRow(c providers.Change) string {
	var b strings.Builder
	if c.ManagedBy != "" {
		fmt.Fprintf(&b, "%s ", c.ManagedBy)
	}
	fmt.Fprintf(&b, "%s/%s", c.Workload.Kind, c.Workload.Name)
	if c.Source.Path != "" {
		fmt.Fprintf(&b, " — %s", c.Source.Path)
	}
	return trimRow(b.String())
}

// renderEventRow renders a Kubernetes Event: reason + object + message, with the
// repeat count when it fired more than once ("BackOff Pod/harbor-core (x14): …").
func renderEventRow(e providers.KubeEvent) string {
	count := ""
	if e.Count > 1 {
		count = fmt.Sprintf(" (x%d)", e.Count)
	}
	return trimRow(fmt.Sprintf("%s %s%s: %s", e.Reason, e.Object, count, e.Message))
}

// shortRev truncates a long revision/commit ref to its first 12 characters so a
// full sha (or a branch@sha) doesn't dominate a row.
func shortRev(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

// trimRow collapses whitespace and caps a row's free-text at ~perRowMsgCap bytes so
// one verbose fact can't dominate the fused view; over-length text gets an ellipsis.
// The cut is rune-aligned (runeAlignedCut), so the exact byte count may be slightly
// under the cap.
func trimRow(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= perRowMsgCap {
		return s
	}
	if s = redact.Secrets(s); len(s) <= perRowMsgCap { // before the cut, which could leave half a secret
		return s
	}
	return s[:runeAlignedCut(s, perRowMsgCap)] + "…"
}
