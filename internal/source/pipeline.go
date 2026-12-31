// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/telemetry"
	"github.com/Smana/runlore/internal/trigger"
)

// ResolveFunc records a resolved alert. main supplies a closure over the
// outcome.Ledger (+ metrics), so the pipeline stays decoupled from the ledger's
// concrete episode type. A nil ResolveFunc disables resolved-alert handling.
type ResolveFunc func(fingerprint string, at time.Time)

// Canceller drops a QUEUED (not yet started) investigation whose sole alert
// fingerprint matches, reporting whether one was cancelled. *investigate.Queue
// implements it; serve wires the queue in explicitly (WithCanceller, mirroring
// how resolve is wired) because the pipeline's own handle on the queue is an
// Enqueuer — often the coalescer, and deliberately too narrow to cancel through.
// A nil Canceller disables cancellation regardless of config.
type Canceller interface {
	CancelByFingerprint(fingerprint string) bool
}

// Group is the coalescer's side of a resolved alert. *coalesce.Coalescer implements
// it; see its Resolved for the contract.
type Group interface {
	Resolved(fingerprint string, dropped bool) bool
}

// Pipeline admits inbound events from all source adapters, applies the
// configured gate policy (MatchGated or EnableGated), deduplicates within the
// configured window, and forwards survivors to the investigation enqueuer.
type Pipeline struct {
	cfg      *config.Config
	enq      investigate.Enqueuer
	resolve  ResolveFunc
	cancel   Canceller // optional; cancels queued investigations on resolve (opt-in via config)
	group    Group     // optional; the coalescer, told of resolved alerts
	firing   func(string)
	dedup    *trigger.Deduper
	debounce *incidentDebouncer
	metrics  *telemetry.Metrics // optional; nil-safe ingress counters
	clusters config.Clusters
	unrouted func(r investigate.Request, why investigate.GiveUp)
	log      *slog.Logger

	// baseCtx bounds the lifetime of background debounce holds, which outlive the
	// per-request HTTP context that delivered the alert (a hold survives seconds to
	// minutes; the webhook handler returns immediately). Defaults to
	// context.Background(); serve binds it to the app/work context via WithContext
	// so holds stop cleanly on shutdown.
	baseCtx context.Context
}

// NewPipeline creates a Pipeline. resolve may be nil to disable resolved-alert
// handling; metrics may be attached later via WithMetrics.
func NewPipeline(cfg *config.Config, enq investigate.Enqueuer, resolve ResolveFunc, log *slog.Logger) *Pipeline {
	return &Pipeline{
		cfg: cfg, enq: enq, resolve: resolve, log: log,
		dedup:    trigger.NewDeduper(cfg.Triggers.Incidents.Dedup.Window.Std()),
		debounce: newIncidentDebouncer(cfg.Triggers.Incidents.DebounceWindow(), log),
		baseCtx:  context.Background(),
	}
}

// WithContext binds the lifetime of background debounce holds to ctx (typically
// the app/work context) so they stop cleanly on shutdown instead of running to
// their window end. Chains off NewPipeline; a nil ctx is ignored.
func (p *Pipeline) WithContext(ctx context.Context) *Pipeline {
	if ctx != nil {
		p.baseCtx = ctx
	}
	return p
}

// WithMetrics attaches the OTel metrics instance so admitted alerts (MatchGated)
// increment AlertsReceived and debounced self-resolving alerts increment
// IncidentsDebounced. Chains off NewPipeline; nil m is a no-op.
func (p *Pipeline) WithMetrics(m *telemetry.Metrics) *Pipeline {
	p.metrics = m
	p.debounce.withMetrics(m)
	return p
}

// WithFiring reports every firing alert's fingerprint, before the policy and the dedup
// drop any: it is how the ledger learns that a resolved alert fired again. Chains off
// NewPipeline; a nil f reports nothing.
func (p *Pipeline) WithFiring(f func(fingerprint string)) *Pipeline {
	p.firing = f
	return p
}

// WithCanceller wires the investigation queue's cancel hook so the resolved path
// can drop a QUEUED investigation when triggers.incidents.cancel_queued_on_resolve
// is enabled. Chains off NewPipeline; a nil c leaves cancellation disabled.
func (p *Pipeline) WithCanceller(c Canceller) *Pipeline {
	p.cancel = c
	return p
}

// WithGroup wires the coalescer, so that dropping a resolved alert does not hide the
// rest of its group. It is only used when cancel_queued_on_resolve is on. Chains off
// NewPipeline; a nil g leaves it off.
func (p *Pipeline) WithGroup(g Group) *Pipeline {
	p.group = g
	return p
}

// WithClusters attaches the multi-cluster registry so Ingest resolves each
// request's target cluster before admission. Chains off NewPipeline; an empty
// registry keeps single-cluster mode unchanged.
func (p *Pipeline) WithClusters(c config.Clusters) *Pipeline {
	p.clusters = c
	return p
}

// WithUnrouted installs the callback notified when a multi-cluster request
// cannot be routed to a configured cluster but would otherwise match the
// trigger policy. Chains off NewPipeline; a nil f suppresses notifications.
func (p *Pipeline) WithUnrouted(f func(r investigate.Request, why investigate.GiveUp)) *Pipeline {
	p.unrouted = f
	return p
}

// RouteKeys recomputes TriggerKey and KnowledgeKey on a cluster-routed request.
// TriggerKey is scoped to the resolved cluster (keeping per-cluster recurrence,
// dedup, and GitOps fingerprints separate across clusters), while KnowledgeKey
// is scoped to the cluster's environment (so knowledge-base entries and dedup
// share lessons across clusters in the same environment). For GitOps failures,
// RouteKeys also re-derives the synthetic Fingerprint and Fingerprints slice
// from the cluster-qualified TriggerKey so two clusters failing on the same
// workload carry distinct fingerprints.
func RouteKeys(r *investigate.Request) {
	if r.Source == investigate.SourceGitOpsFailure {
		if ref := r.Workload.Ref(); ref != "" {
			r.TriggerKey = r.Cluster + "/" + ref + ":" + r.Reason
			r.KnowledgeKey = r.Environment + "/" + ref + ":" + r.Reason
		} else {
			r.TriggerKey = r.Cluster + "/" + r.Title
			r.KnowledgeKey = r.Environment + "/" + r.Title
		}
		r.Fingerprint = outcome.DeriveFingerprint(outcome.GitOpsFingerprintPrefix, r.TriggerKey)
		r.Fingerprints = []string{r.Fingerprint}
		return
	}
	r.TriggerKey = curator.IncidentKey(r.Title, r.Workload, r.Cluster)
	r.KnowledgeKey = curator.IncidentKey(r.Title, r.Workload, r.Environment)
}

// ResolvedTriggerKey returns the TriggerKey that Ingest would stamp on r. In
// single-cluster mode it returns r.TriggerKey unchanged. In multi-cluster mode
// it resolves the cluster from r.Labels and returns the cluster-qualified
// TriggerKey, or "" when r cannot be routed to a configured cluster.
func (p *Pipeline) ResolvedTriggerKey(r investigate.Request) string {
	if !p.clusters.Enabled() {
		return r.TriggerKey
	}
	entry, _, why := clusters.Resolve(p.clusters, r.Labels)
	if why != clusters.UnroutedNone {
		return ""
	}
	r.Cluster = entry.Name
	r.Environment = entry.Environment
	RouteKeys(&r)
	return r.TriggerKey
}

// Ingest admits each Request per the admission mode and invokes resolve for each
// Resolution. Cascade-suppression and debounce for EnableGated sources are
// applied at the watcher edge (see Task 6) during Phase 1.
func (p *Pipeline) Ingest(ctx context.Context, adm Admission, res DecodeResult) {
	p.resolveAll(ctx, res.Resolved)
	for _, req := range res.Requests {
		if p.firing != nil && req.Fingerprint != "" {
			p.firing(req.Fingerprint)
		}
		if p.clusters.Enabled() {
			entry, val, why := clusters.Resolve(p.clusters, req.Labels)
			if why != clusters.UnroutedNone {
				reported, _ := p.matchPolicy(adm, req)
				if reported && p.unrouted != nil {
					p.unrouted(req, unroutedGiveUp(why))
				}
				if p.metrics != nil {
					p.metrics.AlertsUnrouted.Add(ctx, 1, metric.WithAttributes(
						attribute.String("reason", string(why)),
						attribute.Bool("reported", reported),
					))
				}
				if p.log != nil {
					p.log.Info("alert unrouted",
						"alert", req.Title, "cluster_label", val,
						"reason", string(why), "reported", reported)
				}
				continue
			}
			if req.Environment != "" && req.Environment != entry.Environment && p.log != nil {
				logging.WithCluster(p.log, entry.Name).Debug("overriding alert environment with cluster registry environment",
					"alert", req.Title,
					"alert_env", req.Environment, "cluster_env", entry.Environment)
			}
			req.Cluster = entry.Name
			req.Environment = entry.Environment
			RouteKeys(&req)
		} else if req.KnowledgeKey == "" {
			req.KnowledgeKey = req.TriggerKey
		}
		ok, reason := p.admit(adm, req)
		// Per-incident trigger decision log (preserves the legacy handleAlertmanager
		// "incident … investigate=…" line) — alerts only; GitOps failures bypass the pipeline.
		if adm == MatchGated && p.log != nil {
			logging.WithCluster(p.log, req.Cluster).Info("incident",
				"alert", req.Title, "severity", req.Severity, "namespace", req.Workload.Namespace,
				"investigate", ok, "reason", reason)
		}
		if !ok {
			continue
		}
		// AlertsReceived counts admitted alerts only (MatchGated): it preserves the
		// legacy server.go ingress counter, which fired after Decide passed and before
		// coalescing. GitOps failures (EnableGated) never incremented it.
		if adm == MatchGated && p.metrics != nil {
			p.metrics.AlertsReceived.Add(ctx, 1)
		}
		// Pre-investigation debounce (default 60s; an explicit window of 0 enqueues
		// immediately, and a CRITICAL alert is never held at all — see
		// incidentDebouncer.Hold). Runs AFTER dedup (re-fires already suppressed) and
		// BEFORE the coalescer sink (survivors are still storm-batched): the hold is
		// released early — dropping the incident — if a matching resolved webhook arrives
		// within the window. The hold runs on baseCtx, not the request ctx (the webhook
		// handler returns before the window elapses).
		p.debounce.Hold(p.baseCtx, req, p.enq)
	}
}

// resolveAll handles the resolved alerts of one webhook. An alert that was never looked
// at leaves the dedup window, so that its return is new. One whose investigation ran,
// or is running, stays deduplicated.
func (p *Pipeline) resolveAll(ctx context.Context, resolved []Resolution) {
	cancelOn := p.cfg.Triggers.Incidents.CancelQueuedOnResolveEnabled()
	group := p.group
	if !cancelOn {
		group = nil // nothing is cancelled, so no group needs a second look
	}
	// The group hears of every resolved alert before any investigation is cancelled: a
	// cancellation submits the rest of the group again, and an alert that resolved in
	// the same webhook must not be part of it.
	if group != nil {
		for _, r := range resolved {
			if group.Resolved(r.Fingerprint, false) {
				p.dedup.Forget(r.Fingerprint)
			}
		}
	}
	for _, r := range resolved {
		// Drop any firing alert still held in the debounce window: it self-resolved
		// before its investigation began, so it never reaches the enqueuer.
		held := p.debounce.Cancel(r.Fingerprint)
		// triggers.incidents.cancel_queued_on_resolve (ON by default): also drop a QUEUED
		// investigation that already passed admission (and any debounce hold) but has
		// not started — otherwise a fire→resolve sequence still burns a full paid
		// investigation. This is the ONLY self-resolving filter a CRITICAL alert gets:
		// criticals are never held by the debounce above (they must not be delayed), so
		// they arrive here straight from admission. In-flight investigations and coalesced
		// multi-alert batches are never cancelled (see
		// investigate.Queue.CancelByFingerprint, which also logs the cancelled incident's
		// fingerprint + title).
		dropped := false
		if p.cancel != nil && cancelOn {
			dropped = p.cancel.CancelByFingerprint(r.Fingerprint)
			if dropped && p.metrics != nil {
				p.metrics.InvestigationsCancelled.Add(ctx, 1)
			}
		}
		if held || dropped {
			p.dedup.Forget(r.Fingerprint) // it was never looked at: a return is new
		}
		if dropped && group != nil {
			group.Resolved(r.Fingerprint, true)
		}
		if p.resolve != nil {
			p.resolve(r.Fingerprint, r.At)
		}
	}
}

// matchPolicy evaluates the trigger admission policy for r without consulting
// the dedup window. Used both by admit and by the multi-cluster unrouted path
// so repeat unrouted alerts are never swallowed by dedup.
func (p *Pipeline) matchPolicy(adm Admission, r investigate.Request) (bool, string) {
	switch adm {
	case MatchGated:
		if !trigger.MatchRequest(p.cfg.Triggers.Incidents, r.Title, r.Severity, r.Environment, r.Workload.Namespace, r.Labels) {
			return false, "filtered by trigger policy"
		}
		return true, "matched trigger policy"
	case EnableGated:
		// Enablement is gated at source build (sources.gitops.enabled); nothing to
		// check here.
		return true, "matched trigger policy"
	default:
		return false, "unknown admission mode"
	}
}

func unroutedGiveUp(why clusters.Unrouted) investigate.GiveUp {
	switch why {
	case clusters.UnroutedNoLabel:
		return investigate.GaveUpNoClusterLabel
	case clusters.UnroutedNotConfigured:
		return investigate.GaveUpClusterNotConfigured
	default:
		return investigate.GaveUpClusterNotConfigured
	}
}

// admit reports whether the request starts an investigation, plus a short reason
// (mirroring the legacy trigger.Engine.Decide reasons) for the per-incident log.
func (p *Pipeline) admit(adm Admission, r investigate.Request) (bool, string) {
	if ok, reason := p.matchPolicy(adm, r); !ok {
		return false, reason
	}
	if p.dedup.Seen(dedupKey(r)) {
		return false, "deduplicated (still-firing)"
	}
	return true, "matched trigger policy"
}

func dedupKey(r investigate.Request) string {
	if r.Fingerprint != "" {
		return r.Fingerprint
	}
	base := string(r.Source) + "/" + r.Environment + "/" + r.Workload.Namespace + "/" + r.Workload.Name + "/" + r.Title
	if r.Cluster != "" {
		return r.Cluster + "/" + base
	}
	return base
}
