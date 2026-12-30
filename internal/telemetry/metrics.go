// SPDX-License-Identifier: Apache-2.0

// Package telemetry provides RunLore's self-instrumentation: an OpenTelemetry
// metric set plus a Prometheus-exporter HTTP handler. Instruments are safe to
// call even when no provider is configured (the global meter is a no-op), so
// callers never need nil checks.
package telemetry

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const scope = "github.com/Smana/runlore"

// Metrics is the RunLore instrument set, created once and shared.
type Metrics struct {
	AlertsReceived          metric.Int64Counter
	AlertsCoalesced         metric.Int64Counter
	AlertsSuppressed        metric.Int64Counter
	AlertsUnrouted          metric.Int64Counter // alerts that could not be routed to a configured cluster (labels: reason, reported)
	InvestigationsStarted   metric.Int64Counter
	InvestigationsThrottled metric.Int64Counter
	InvestigationsDropped   metric.Int64Counter
	DeliveriesAbandoned     metric.Int64Counter // messages that never reached a destination (label-free)
	// InvestigationBudgetTrips counts spend ceilings crossed DURING an investigation
	// (label: reason, stage). InvestigationsDropped already counts the kills, but a
	// bare drop cannot say which ceiling to raise, and it cannot see the rung below —
	// the nudge, which still delivers findings and so leaves no other trace that the
	// run was cut short. `reason` distinguishes the ceilings from one another;
	// `stage` distinguishes nudge (concluded early) from kill (unresolved stub).
	InvestigationBudgetTrips    metric.Int64Counter
	InvestigationsCancelled     metric.Int64Counter // queued (not yet started) investigations cancelled because the incident resolved first (cancel_queued_on_resolve)
	GitOpsFailuresDebounced     metric.Int64Counter // GitOps failures dropped as transient (cleared within the debounce window)
	IncidentsDebounced          metric.Int64Counter // firing alerts dropped as self-resolving (resolved within the incident debounce window)
	IncidentsDroppedOnShutdown  metric.Int64Counter // firing alerts LOST: still held in the debounce window when the process shut down (accepted, never investigated)
	MentionsDroppedOnSaturation metric.Int64Counter // chat mentions LOST (Slack app_mention, or a Matrix addressed thread message): the concurrent handler pool was saturated when the human's note arrived (accepted, never processed — Slack acks 200 and is never retried; Matrix's /sync position has already advanced and never redelivers)
	ThreadNotesWritten          metric.Int64Counter // knowledge writes LANDED via internal/thread's @runlore note: path — CommentOnPR or OpenPR (label: route)
	ThreadWritesThrottled       metric.Int64Counter // thread note writes DENIED by internal/thread's global per-hour forge-write window (Responder.ForgeWrites) and told to retry — this feature's one global cap, otherwise invisible to an operator
	ThreadChatCalls             metric.Int64Counter // model calls made by the chat layer (internal/thread.Budget.Allow granted)
	ThreadChatTokens            metric.Int64Counter // tokens the chat layer spent, from provider-reported usage — or a conservative estimate when the provider reported none (internal/thread.Chat.chargedUsage)
	ThreadChatDenied            metric.Int64Counter // chat calls the budget refused (label: ceiling — "calls" or "tokens")
	ToolOutputTruncatedBytes    metric.Int64Counter
	HistoryCompactions          metric.Int64Counter // mid-loop history compaction events
	HistoryElidedBytes          metric.Int64Counter // tool-output bytes elided by compaction
	HistorySummarizations       metric.Int64Counter // compaction events whose elided batch was replaced by a model digest
	HistorySummarizeFallbacks   metric.Int64Counter // summarize-mode compactions that fell back to plain elision (summarizer error/refusal/truncation)
	ModelAnswers                metric.Int64Counter // structured answers asked of a model (labels: call, result)
	RecallHits                  metric.Int64Counter // KB cache hits, labelled by verify result
	RecallTokensSpent           metric.Int64Counter // tokens a DELIVERED recall short-circuit actually spent (reranker + adversarial verify) — a measurement, not a saving estimate; see the recall-saving recipe below
	RecallRejections            metric.Int64Counter // recalls rejected before short-circuit (label: reason)
	CoalesceBatchSize           metric.Int64Histogram
	InvestigationTokens         metric.Int64Histogram
	// Per-investigation model usage totals (loop + verify), recorded once at
	// delivery — the actual provider-reported spend, distinct from the pre-request
	// InvestigationTokens estimate. All carry the `result` label, with the same
	// vocabulary as InvestigationsCompleted.
	//
	// THE RECALL-SAVING RECIPE (the one true form — the observability docs and the Grafana
	// "Cost & efficiency" row state this same one). Compare two means, both measured:
	//
	//	recall:    recall_tokens_spent_total / investigations_completed_total{result="recall"}
	//	full loop: (investigation_input_tokens_sum + investigation_output_tokens_sum){result!="recall"}
	//	           / investigation_input_tokens_count{result!="recall"}
	//
	// The GAP between them is the saving. The `result` filter is load-bearing: unfiltered,
	// these histograms cover recall short-circuits too, so the full-loop term would contain
	// the very runs being subtracted from it and the measured saving would shrink as recall
	// got better. Never difference the counter out of an unfiltered total.
	InvestigationModelCalls        metric.Int64Histogram
	InvestigationInputTokens       metric.Int64Histogram
	InvestigationOutputTokens      metric.Int64Histogram
	InvestigationCachedInputTokens metric.Int64Histogram
	InvestigationCostUSD           metric.Float64Histogram // estimated per-investigation cost, USD (only when model.pricing is configured)
	RecallScore                    metric.Float64Histogram // BM25 score at the recall decision (tunes min_score)
	CurationDedupScore             metric.Float64Histogram // catalog top-hit BM25 score at the curation dedup decision
	OutcomesOpened                 metric.Int64Counter     // investigations recorded as open (label: kind)
	IncidentsResolved              metric.Int64Counter     // resolve events that matched an open investigation
	RecallOutcome                  metric.Int64Counter     // resolved incidents whose open was a recall (label: result)
	IncidentResolutionSeconds      metric.Float64Histogram // open→resolve duration, seconds

	InvestigationDuration       metric.Float64Histogram // wall-clock per investigation (label: result)
	InvestigationGroundingRatio metric.Float64Histogram // fraction of cited evidence traced to tool output during verify (0-1; label: recalled)
	InvestigationsCompleted     metric.Int64Counter     // investigations finished (label: result)
	ToolCalls                   metric.Int64Counter     // investigation tool calls (label: tool, result)
	ToolCallDuration            metric.Float64Histogram // tool call latency, seconds (label: tool)
	ModelRequests               metric.Int64Counter     // LLM completion requests (label: provider, result)
	ModelRequestDuration        metric.Float64Histogram // LLM completion latency, seconds (label: provider)
	ModelResponsesTruncated     metric.Int64Counter     // LLM completions cut off at the output-token ceiling (label: provider)
	ModelInputTokens            metric.Int64Counter     // total input tokens across LLM requests (label: provider)
	ModelCachedInputTokens      metric.Int64Counter     // input tokens served from cache (label: provider)
	Curations                   metric.Int64Counter     // curation outcomes (label: kind, result)
	// KBDraftDefects counts KB entries RunLore's own draft-time report found a
	// defect in and FILED ANYWAY (label: defect). It is the only number that tells
	// a healthy catalog apart from one silently filling with entries recall can
	// never match: Curations{kind="pr",result="opened"} counts the pull request as
	// a success either way, and the damage compounds — every unusable entry is
	// permanent catalog weight that never repays its cost.
	//
	// The two `defect` values are never folded together, because they want opposite
	// responses. `unrecallable_resource` is silent forever: the entry merges, and
	// recall's structural match can never agree with its index. `merge_gate` is
	// loud: the draft fails `lore validate-kb`, so its pull request cannot merge and
	// a human meets it at review time regardless.
	//
	// Written by kbvalidate.WarnDraft, which is what covers BOTH entry writers by
	// construction — curator.Curate and thread.Responder's standalone-note route —
	// and why the vocabulary names the ENTRY's defect rather than anything about the
	// path that drafted it. At most one increment per drafted entry per defect,
	// however many fields or gate rules that one entry trips: an entry with two
	// unusable index keys is still one unusable entry, and a count of entries is
	// what reads against the count of entries filed.
	KBDraftDefects        metric.Int64Counter
	CatalogInvalidEntries metric.Int64Counter // structurally-invalid entries found at catalog load
	CatalogEmbedDegraded  metric.Int64Counter // catalog reloads that left hybrid recall without vectors (embed failure — recall silently BM25-only until it clears)

	// AlertRuleDegraded counts alert_rule calls that answered with an "unavailable"
	// note instead of the firing rule's expression (label: reason, class).
	// The tool degrades gracefully by design — a rule definition is corroborating
	// context, never the primary evidence, so it must never fail an investigation —
	// but that makes every degradation a STRING, which ToolCalls records as
	// result="ok". A deployment whose backend serves no rules endpoint is therefore
	// metrically identical to one where the tool works, while every investigation on
	// it silently loses the feature: this counter is the only series that separates
	// them.
	// `reason` names the path that fired; `class` says what to do about it — systemic
	// (no_capability, backend_error, no_rules: the tool is dead for EVERY
	// investigation until config or the backend changes — alert on it) versus routine
	// (unmatched_alert: this one incident's alertname has no rule here, which is
	// normal and must never page).
	AlertRuleDegraded metric.Int64Counter

	// AuditWriteFailures counts action-log records that could not be written: an action
	// refused, or a result lost after it ran (label-free).
	AuditWriteFailures metric.Int64Counter

	// DecisionConfidence is the calibrated confidence a decision model returned, by
	// consumer. It is the distribution a threshold is read OFF: shadow mode exists to
	// fill this histogram so the live bar is chosen from data rather than invented. The
	// rerank consumer also labels each sample by choice (none|candidate): confidence
	// that nothing matches and confidence that a named candidate does are different
	// distributions, and the bar belongs to the second.
	DecisionConfidence metric.Float64Histogram
	// DecisionShadow counts shadow-mode comparisons (labels: consumer, agreement =
	// agree|disagree|error), which is what says whether a backend is ready to go live.
	DecisionShadow metric.Int64Counter
}

// NewMetrics builds the instrument set from the global meter provider.
func NewMetrics() *Metrics {
	m := otel.Meter(scope)
	ctr := func(name, desc string) metric.Int64Counter {
		c, _ := m.Int64Counter("runlore_"+name, metric.WithDescription(desc))
		return c
	}
	hist := func(name, desc string) metric.Int64Histogram {
		h, _ := m.Int64Histogram("runlore_"+name, metric.WithDescription(desc))
		return h
	}
	histF := func(name, desc string) metric.Float64Histogram {
		h, _ := m.Float64Histogram("runlore_"+name, metric.WithDescription(desc))
		return h
	}
	return &Metrics{
		AlertsReceived:              ctr("alerts_received_total", "incidents passing Decide into the coalescer"),
		AlertsCoalesced:             ctr("alerts_coalesced_total", "incidents folded into an existing batch"),
		AlertsSuppressed:            ctr("alerts_suppressed_total", "incidents dropped by cooldown"),
		AlertsUnrouted:              ctr("alerts_unrouted_total", "Alerts that could not be routed to a configured cluster"),
		InvestigationsStarted:       ctr("investigations_started_total", "investigations actually begun"),
		InvestigationsThrottled:     ctr("investigations_throttled_total", "requests held back because the hourly cap had no free slot"),
		InvestigationsDropped:       ctr("investigations_dropped_total", "investigations given up (model failed, refused, no free slot) or cut short by a spend ceiling"),
		DeliveriesAbandoned:         ctr("deliveries_abandoned_total", "findings and notices that never reached a destination: a failure that cannot be retried, notify.retry_for exhausted, more than 100 waiting, or shutdown"),
		InvestigationBudgetTrips:    ctr("investigation_budget_trips_total", "spend ceilings crossed during an investigation (label: reason=tokens_request|tokens_total|cost, stage=nudge|kill)"),
		InvestigationsCancelled:     ctr("investigations_cancelled_total", "queued (not yet started) investigations cancelled: the incident resolved before its investigation began (triggers.incidents.cancel_queued_on_resolve)"),
		GitOpsFailuresDebounced:     ctr("gitops_failures_debounced_total", "GitOps failures dropped as transient: cleared within the debounce window before investigating"),
		IncidentsDebounced:          ctr("incidents_debounced_total", "firing alerts dropped as self-resolving: a matching resolved webhook arrived within the incident debounce window before investigating"),
		IncidentsDroppedOnShutdown:  ctr("incidents_dropped_on_shutdown_total", "firing alerts LOST: still held in the incident debounce window when the process shut down — accepted (200 to Alertmanager) but never investigated, and not retried until Alertmanager's repeat_interval"),
		MentionsDroppedOnSaturation: ctr("mentions_dropped_on_saturation_total", "chat mentions LOST — Slack app_mention or a Matrix addressed thread message: the concurrent handler pool was saturated when the human's `@runlore note:` arrived, accepted but never processed (Slack: acked 200, never retried; Matrix: /sync's position token already advanced, never redelivered); the human is told to retry via a best-effort in-thread reply"),
		ThreadNotesWritten:          ctr("thread_notes_written_total", "knowledge writes landed from an `@runlore note:` thread reply, via CommentOnPR or OpenPR (label: route)"),
		ThreadWritesThrottled:       ctr("thread_writes_throttled_total", "thread note writes denied by internal/thread's global per-hour forge-write window and told to retry"),
		ThreadChatCalls:             ctr("thread_chat_calls_total", "model calls made by the chat layer, granted by internal/thread.Budget"),
		ThreadChatTokens:            ctr("thread_chat_tokens_total", "tokens the chat layer spent, from provider-reported usage, or a conservative estimate when the provider reported none"),
		ThreadChatDenied:            ctr("thread_chat_denied_total", "chat calls denied by internal/thread.Budget (label: ceiling — \"calls\" or \"tokens\")"),
		ToolOutputTruncatedBytes:    ctr("tool_output_truncated_bytes_total", "bytes elided by output truncation"),
		HistoryCompactions:          ctr("history_compactions_total", "mid-loop tool-output history compaction events"),
		HistoryElidedBytes:          ctr("history_elided_bytes_total", "tool-output bytes elided by mid-loop compaction"),
		HistorySummarizations:       ctr("history_summarizations_total", "compaction events whose elided batch was replaced by a model-produced digest"),
		HistorySummarizeFallbacks:   ctr("history_summarize_fallbacks_total", "summarize-mode compactions that fell back to plain elision (summarizer error/refusal/truncation)"),
		ModelAnswers:                ctr("model_answers_total", "answers asked of a model through one tool (label: call, result=tool|json|second_ask|none)"),
		RecallHits:                  ctr("recall_hits_total", "KB instant-recall short-circuits (label: result)"),
		RecallTokensSpent:           ctr("recall_tokens_spent_total", "model tokens (input incl. cached + output) actually spent by delivered recall short-circuits: the LLM reranker plus the adversarial verify pass"),
		RecallRejections:            ctr("recall_rejections_total", "recalls rejected before short-circuit (label: reason)"),
		CoalesceBatchSize:           hist("coalesce_batch_size", "incidents per flushed batch"),
		InvestigationTokens:         hist("investigation_tokens_estimated", "per-investigation token estimate (investigation loop only; excludes the adversarial verify phase)"),

		InvestigationModelCalls:        hist("investigation_model_calls", "model completions per investigation (loop + verify; label: result)"),
		InvestigationInputTokens:       hist("investigation_input_tokens", "provider-reported input tokens per investigation, including cached (loop + verify; label: result)"),
		InvestigationOutputTokens:      hist("investigation_output_tokens", "provider-reported output tokens per investigation (loop + verify; label: result)"),
		InvestigationCachedInputTokens: hist("investigation_cached_input_tokens", "input tokens served from cache per investigation (loop + verify; label: result)"),
		InvestigationCostUSD:           histF("investigation_cost_usd", "estimated per-investigation cost in USD (only when model.pricing is configured; label: result)"),
		RecallScore:                    histF("recall_score", "BM25 score at the recall decision point"),
		CurationDedupScore:             histF("curation_dedup_score", "catalog top-hit BM25 score at the curation dedup decision"),
		OutcomesOpened:                 ctr("outcomes_opened_total", "investigations recorded in the outcome ledger (label: kind)"),
		IncidentsResolved:              ctr("incidents_resolved_total", "resolve events that matched an open investigation"),
		RecallOutcome:                  ctr("recall_outcome_total", "resolved incidents whose answer was a recall (label: result)"),
		IncidentResolutionSeconds:      histF("incident_resolution_seconds", "open→resolve duration in seconds"),

		InvestigationDuration:       histF("investigation_duration_seconds", "wall-clock duration of an investigation (label: result)"),
		InvestigationGroundingRatio: histF("investigation_grounding_ratio", "fraction of cited evidence bullets traced to tool output during verify (0-1; label: recalled)"),
		InvestigationsCompleted:     ctr("investigations_completed_total", "investigations that finished (label: result)"),
		ToolCalls:                   ctr("tool_calls_total", "investigation tool calls (label: tool, result)"),
		ToolCallDuration:            histF("tool_call_duration_seconds", "investigation tool call latency in seconds (label: tool)"),
		ModelRequests:               ctr("model_requests_total", "LLM completion requests (label: provider, result)"),
		ModelRequestDuration:        histF("model_request_duration_seconds", "LLM completion latency in seconds (label: provider)"),
		ModelResponsesTruncated:     ctr("model_responses_truncated_total", "LLM completions cut off at the output-token ceiling — the provider stop/finish reason indicated truncation (label: provider)"),
		ModelInputTokens:            ctr("model_input_tokens_total", "total LLM input tokens, including cached (label: provider)"),
		ModelCachedInputTokens:      ctr("model_cached_input_tokens_total", "LLM input tokens served from cache (label: provider)"),
		Curations:                   ctr("curations_total", "curation outcomes written to the forge (label: kind, result)"),
		KBDraftDefects: ctr("kb_draft_defects_total", "KB entries filed with a defect found at draft time, from either entry writer — "+
			"counted once per entry per defect (label: defect — \"unrecallable_resource\": the recall index is not shaped namespace/name, "+
			"so recall can never match the entry; \"merge_gate\": the draft fails `lore validate-kb`, so its PR cannot merge)"),
		CatalogInvalidEntries: ctr("catalog_invalid_entries_total", "structurally-invalid entries surfaced at catalog load"),
		CatalogEmbedDegraded:  ctr("catalog_embed_degraded_total", "catalog reloads that left hybrid recall without vectors (embed failure)"),
		AuditWriteFailures:    ctr("audit_write_failures_total", "action-log records that could not be written"),
		AlertRuleDegraded:     ctr("alert_rule_degraded_total", "alert_rule tool calls that answered with an \"unavailable\" note instead of the firing rule's expression (label: reason=no_capability|backend_error|no_rules|unmatched_alert, class=systemic|routine)"),

		DecisionConfidence: histF("decision_model_confidence", "calibrated confidence returned by the decision model (labels: consumer; choice=none|candidate on the rerank and same_cause consumers)"),
		DecisionShadow:     ctr("decision_model_shadow_total", "shadow-mode comparisons against the live backend (labels: consumer, agreement)"),
	}
}

// RegisterRuntimeGauges registers async gauges for build info and leadership. Call
// once after Setup (when a real provider is installed); with the no-op provider it
// is a harmless no-op. isLeader may be nil (always reports standby). It exposes:
//   - runlore_build_info{version} = 1  (for `absent()` liveness + version display)
//   - runlore_leader = 1 when this replica is the elected leader, else 0
func RegisterRuntimeGauges(version string, isLeader func() bool) error {
	m := otel.Meter(scope)
	if _, err := m.Int64ObservableGauge("runlore_build_info",
		metric.WithDescription("build info; constant 1 carrying a version label"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(1, metric.WithAttributes(attribute.String("version", version)))
			return nil
		}),
	); err != nil {
		return err
	}
	_, err := m.Int64ObservableGauge("runlore_leader",
		metric.WithDescription("1 when this replica is the elected leader, else 0"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			var v int64
			if isLeader != nil && isLeader() {
				v = 1
			}
			o.Observe(v)
			return nil
		}),
	)
	return err
}

// RegisterAuditHealthGauge registers runlore_audit_healthy, 1 while the action log can
// be written and 0 while it cannot. health reports observed=false on a replica that does
// not hold the log, which then exports nothing.
func RegisterAuditHealthGauge(health func() (healthy, observed bool)) error {
	_, err := otel.Meter(scope).Int64ObservableGauge("runlore_audit_healthy",
		metric.WithDescription("1 while the action log can be written, else 0 (leader only)"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			healthy, observed := health()
			if !observed {
				return nil
			}
			var v int64
			if healthy {
				v = 1
			}
			o.Observe(v)
			return nil
		}),
	)
	return err
}

// ClusterHealth reports the live connectivity and GitOps watcher state of a
// configured cluster for runlore_cluster_up and runlore_cluster_watch_up.
type ClusterHealth struct {
	Up      bool
	Watched bool
	WatchUp bool
}

// RegisterClusterGauges registers async gauges for per-cluster health:
//   - runlore_cluster_up{cluster} = 1 when the cluster is reachable, else 0
//   - runlore_cluster_watch_up{cluster} = 1 when the cluster's GitOps watcher is running,
//     else 0 (emitted only for entries with Watched == true)
//
// snapshot may be nil or return an empty map, in which case nothing is observed.
func RegisterClusterGauges(snapshot func() map[string]ClusterHealth) error {
	m := otel.Meter(scope)
	if _, err := m.Int64ObservableGauge("runlore_cluster_up",
		metric.WithDescription("1 when the configured cluster is reachable, else 0"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if snapshot == nil {
				return nil
			}
			for name, st := range snapshot() {
				var v int64
				if st.Up {
					v = 1
				}
				o.Observe(v, metric.WithAttributes(attribute.String("cluster", name)))
			}
			return nil
		}),
	); err != nil {
		return err
	}
	_, err := m.Int64ObservableGauge("runlore_cluster_watch_up",
		metric.WithDescription("1 when the configured cluster's GitOps watcher is running, else 0"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if snapshot == nil {
				return nil
			}
			for name, st := range snapshot() {
				if !st.Watched {
					continue
				}
				var v int64
				if st.WatchUp {
					v = 1
				}
				o.Observe(v, metric.WithAttributes(attribute.String("cluster", name)))
			}
			return nil
		}),
	)
	return err
}
