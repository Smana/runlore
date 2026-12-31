// SPDX-License-Identifier: Apache-2.0

// Package investigate routes triggers (incident alerts, GitOps failures) into a
// single async investigation queue and runs them. The investigation itself is
// pluggable via Investigator: LoopInvestigator (loop.go) is the real
// implementation — a ReAct loop that drives a ModelProvider with tools, feeds
// tool results back, and delivers a providers.Investigation when the model calls
// submit_findings — while LogInvestigator remains the read-only fallback used
// when no model is configured.
package investigate

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
)

// Source identifies what triggered an investigation.
type Source string

const (
	// SourceAlert means the investigation was triggered by an incident alert.
	SourceAlert Source = "alert"
	// SourceGitOpsFailure means the investigation was triggered by a GitOps failure.
	SourceGitOpsFailure Source = "gitops-failure"
	// SourcePagerDuty means the investigation was triggered by a PagerDuty incident.
	SourcePagerDuty Source = "pagerduty"
	// SourceCustom means the investigation was triggered by a generic
	// (config-mapped) vendor webhook — sources.custom.
	SourceCustom Source = "custom"
	// SourceGrafana means the investigation was triggered by Grafana Alerting —
	// sources.grafana. It delegates extraction to the same mapper as
	// SourceCustom but MUST keep its own value: Source is part of the
	// queue's coalescing key (see keyOf), so sharing "custom" would make a
	// Grafana incident silently coalesce with a same-titled one from a
	// sources.custom instance on the same workload.
	SourceGrafana Source = "grafana"
)

// SeverityCritical is the paging-grade alert severity. It is the ONE spelling
// behind Request.IsCritical; nothing else should compare Severity to a literal.
const SeverityCritical = "critical"

// ErrClusterNotConfigured is returned when an investigation Request targets a
// cluster name that has no matching entry in LoopInvestigator.Scopes.
var ErrClusterNotConfigured = errors.New("cluster not configured")

// Request is a normalized investigation trigger.
type Request struct {
	Source      Source
	Title       string
	Workload    providers.Workload // optional; zero for alerts without a workload
	Reason      string
	Severity    string // alert severity (alert-like sources); shapes prompt + notification
	Environment string // deployment environment (prod/staging/…)
	// Cluster is the resolved cluster registry name, or "" in single-cluster mode.
	Cluster      string
	Message      string
	Labels       map[string]string
	Annotations  map[string]string // alert annotations (runbook_url, dashboards, …); surfaced in the seed prompt
	GroupKey     string            // Alertmanager group identity (shared by all alerts in one webhook POST)
	At           time.Time
	Fingerprint  string   // Alertmanager fingerprint (stable firing↔resolved); for outcome attribution
	Fingerprints []string // coalesced batch fingerprints; one open is recorded per entry so every constituent alert's resolve matches
	TriggerKey   string   // deterministic incident identity (alert fingerprint, or failing resource+condition) set at trigger time; threaded to Investigation.TriggerKey for stable dedup across reworded re-investigations (#137)
	// KnowledgeKey is the identity a lesson is filed under in the knowledge base;
	// equals TriggerKey in single-cluster mode.
	KnowledgeKey string
	// CoalescedWorkloads names the DISTINCT constituent workloads of a coalesced batch
	// OTHER than this representative's own (Alertmanager alertname / "ns/name" refs).
	// Carried from the coalescer's flush so the seed prompt can surface the full blast
	// radius of a storm — the representative alone loses the other alerts' workloads.
	// Untrusted alert-derived text: flows through the seed's egress redaction. Bounded
	// at the flush site so one pathological storm can't blow up the seed.
	CoalescedWorkloads []string
	// BatchSummary and BatchKeys describe every alert of a coalesced batch, the
	// representative included, so that giving the request up reports them all.
	BatchSummary string
	BatchKeys    []string
}

// IsCritical reports whether this is a paging-grade critical incident.
//
// It is the single predicate behind a design invariant that two independent
// waits must agree on: **a debounce must never delay the first look at a
// critical page** (dev/superpowers/specs/2026-06-22-investigation-coalescing-rate-limit-design.md,
// D6). Both waits consult this one method so they cannot drift apart:
//
//   - coalesce.Coalescer.Add flushes a critical immediately instead of buffering
//     it into a batch that waits out the coalesce window.
//   - source.incidentDebouncer.Hold enqueues a critical immediately instead of
//     holding it for triggers.incidents.debounce.
//
// The comparison is case-insensitive: Alertmanager labels arrive with arbitrary
// casing (Critical, CRITICAL), matching config.IncidentMatch's severity matcher —
// a case-sensitive check here would silently reintroduce the delay it exists to
// prevent.
func (r Request) IsCritical() bool {
	return strings.EqualFold(r.Severity, SeverityCritical)
}

// FromFailureEvent builds a Request from a GitOps failure.
func FromFailureEvent(fe providers.FailureEvent) Request {
	r := Request{
		Source:   SourceGitOpsFailure,
		Title:    fe.Workload.Kind + "/" + fe.Workload.Name + " " + fe.Reason,
		Workload: fe.Workload,
		Reason:   fe.Reason,
		Message:  fe.Message,
		At:       fe.When,
	}
	// TriggerKey is the failing resource ref + its condition reason — both
	// deterministic K8s fields, not LLM prose. A persistently-failing resource (e.g.
	// an ArgoCD Application that retries every ~30m) re-fires with the same ref+reason,
	// so its re-investigations dedupe to one curated PR however the model rewords the
	// cause (#137). Guard the degenerate empty-ref case → fall back to prose dedup.
	if ref := fe.Workload.Ref(); ref != "" {
		r.TriggerKey = ref + ":" + fe.Reason
	}
	r.KnowledgeKey = r.TriggerKey
	// A GitOps failure carries no external alert fingerprint. Without one the outcome
	// ledger's open-emission guard skips it entirely — no open event, no Occurrences
	// recurrence facts, and the Phase-2 Recurrence pass (which reads Episodes) never
	// sees pure-GitOps patterns. Derive a stable, deterministic fingerprint from the
	// incident identity (the trigger key, else the title) so these incidents are
	// captured like any other; the gitops: prefix keeps it from ever colliding with an
	// Alertmanager fingerprint (and marks the open non-resolvable — no resolve webhook
	// can ever match it).
	key := r.TriggerKey
	if key == "" {
		key = r.Title
	}
	r.Fingerprint = outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, key)
	r.Fingerprints = []string{r.Fingerprint}
	return r
}

// Investigator runs an investigation for a Request.
type Investigator interface {
	Investigate(ctx context.Context, r Request) error
}

// LogInvestigator is the read-only fallback used when no model is configured:
// it logs the request it would investigate and does nothing else. The real
// investigation is LoopInvestigator.
type LogInvestigator struct {
	Log *slog.Logger
}

// Investigate logs the request.
func (l LogInvestigator) Investigate(_ context.Context, r Request) error {
	logging.WithCluster(l.Log, r.Cluster).Info("investigate",
		"source", string(r.Source), "title", r.Title,
		"workload", r.Workload.Namespace+"/"+r.Workload.Name, "reason", r.Reason)
	return nil
}

// Enqueuer accepts investigation requests.
type Enqueuer interface {
	Enqueue(r Request)
}
