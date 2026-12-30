// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// OutcomeStats reports per-entry recall outcomes for confidence decay.
// *outcome.Ledger satisfies it.
type OutcomeStats interface {
	OpenCounts() (map[string]outcome.Aggregate, error)
	// ResolveChannelLive reports whether a ground-truth resolve signal can actually
	// arrive. Resolve-based decay reads post-recall silence as failure, which is only
	// sound when a resolve was possible; see outcome.Ledger.ResolveChannelLive for the
	// deployments where it is not, and outcomeGate for what is withheld when it is false.
	ResolveChannelLive() bool
}

// Recall short-circuits an investigation when the knowledge catalog already has a
// trustworthy answer for the symptom — skipping the slow, paid ReAct loop. From a
// wider candidate set it keeps only entries whose stored resource structurally
// agrees with the alert's workload (a workload-less request agrees only with
// resource-less entries — the scopeless tier), then requires a clear margin over
// the runner-up among those agreeing candidates, plus (in the loop) the
// adversarial verify pass.
// An entry matched through a resource it does not blame (alert_resource,
// affected_resources) answers only once Culprit shows the blamed one failing.
// Confidence is derived from those signals, never asserted — scores are
// corpus-dependent and a stale hit must not silently replace an investigation.
type Recall struct {
	Catalog              catalog.ScoredSearcher
	MinScore             float64 // similarity floor for the top hit
	MarginGap            float64 // top hit must beat the runner-up by at least this
	SoloFloor            float64 // confident bar when there is only one hit
	RequireWorkloadMatch bool    // true = exact namespace+workload (also disables scopeless matching); false = namespace-level agreement is enough

	// Hybrid, when non-nil AND it has vectors, switches recall to fused BM25+embedding
	// retrieval gated on COSINE similarity (HybridMinScore / HybridMarginGap) instead
	// of the BM25 thresholds above. nil (or no vectors) ⇒ BM25 recall, unchanged.
	Hybrid          catalog.HybridSearcher
	HybridMinScore  float64 // cosine floor for the top hit (hybrid mode)
	HybridMarginGap float64 // cosine margin over the runner-up (hybrid mode)

	// Rerank, when non-nil, REPLACES the BM25-magnitude fire gate (SoloFloor/MarginGap)
	// with an LLM reranker: it ranks the top-K structurally-agreeing candidates and
	// short-circuits only on the reranker's CALIBRATED, corpus-INDEPENDENT match
	// confidence. nil ⇒ the BM25-magnitude gate is used, byte-for-byte unchanged. The
	// structural pre-filter, outcome decay, confirm and verify steps are identical
	// either way — the reranker only changes WHICH signal decides the fire. ON by
	// default (catalog.instant_recall.rerank: nil ⇒ on). See the Reranker doc for the
	// full rationale.
	Rerank *Reranker

	// Culprit looks at an entry's blamed resource before recall answers an alert that
	// is on another resource of that entry. nil ⇒ such an alert is always investigated.
	Culprit CulpritChecker

	Outcome      OutcomeStats // optional; nil ⇒ no outcome decay
	OutcomePrior float64      // k — Beta prior strength for decay (e.g. 2.0)
	OutcomeFloor float64      // reject the recall when the outcome factor drops below this (e.g. 0.5)

	// StaleAfter down-weights (never rejects) a recall whose freshness date
	// (last_validated, else timestamp) is older than this horizon. 0 ⇒ disabled, so
	// a catalog with no dates and an unset horizon behaves byte-for-byte as before.
	StaleAfter time.Duration
	// Now is an injectable clock for the age gate (the Lifecycle.Now pattern); nil ⇒
	// time.Now. Tests set a fixed clock; production leaves it nil.
	Now func() time.Time

	Metrics *telemetry.Metrics // optional; nil-safe — instruments are no-op when provider is unset
	Log     *slog.Logger       // optional; nil-safe — log line omitted when unset
}

// recallCandidateK is the internal lexical candidate window. Recall fetches this
// many hits, then structurally pre-filters them, so an entry matching the alert's
// workload is reachable even when other workloads' entries score higher on symptom
// text alone.
const recallCandidateK = 20

// maxOutcomeFallback bounds how many ADDITIONAL structurally-agreeing candidates
// the outcome-decay gate may consider after rejecting the winner (magnitude mode).
// Small and fixed: each fallback candidate is held to the conservative solo bar,
// so depth buys little beyond the first couple of runners-up.
const maxOutcomeFallback = 2

// staleFactor is the single multiplicative step applied to a recalled entry's
// confidence when it is older than Recall.StaleAfter. One step-down, no curve zoo:
// staleness only lowers delivered confidence, it never rejects (confirm/verify stay
// the hard gates).
const staleFactor = 0.75

// buildRecallQuery constructs the BM25 query text for a recall lookup from a
// Request. It is the single seam between "what the incident says" and "what the
// lexical index is asked" — extracted so the retrieval quality can be measured
// directly (see recalleval_test.go) rather than only observed through the gate.
//
// It queries the symptom (title + message) PLUS the discriminating structured
// entity: the workload ref (namespace + normalized name) and — when it adds
// anything — the alertname. WHY the enrichment:
//
// A real label-derived Kubernetes alert (KubePodNotReady, pod=harbor-registry-…)
// carries a GENERIC alertname as its title and a terse-or-empty annotation as its
// message; the object that actually identifies the incident (namespace/name) lives
// only in the labels and drove nothing but the structural pre-filter. So the raw
// title+message query is ~1–2 generic tokens against a differently-worded runbook
// ("Harbor Registry Down due to IAM Access Key Quota Limit") — the classic
// vocabulary-mismatch problem. Measured live it scored 0.096, far below the
// production solo_floor (4.0), so recall never fired despite a perfect KB entry;
// the recalleval harness reproduces this (4 identity-in-the-label cases return zero
// BM25 hits). Folding the workload ref into the QUERY — LM/entity expansion in
// front of BM25, the best-evidenced fix — gives the retriever the terms the runbook
// actually shares ("tooling", "harbor-registry"), lifting those cases from zero-hit
// to rank #1.
//
// Deliberate boundaries: the name is NORMALIZED to its resource IDENTITY — the pod
// hash stripped so a per-pod alert matches the controller-family runbook, and an ARN
// collapsed to the identifier its CloudWatch dimension carries so the retrieval that
// FEEDS the structural gate can no longer disagree with it about which spellings name
// one resource. Ingestion already does the ARN half for alert-derived requests; this
// covers the ones that never went through it (the CLI path) and keeps this query
// builder identical to curator.Fingerprint, which normalizes the same way;
// the alertname is appended only when it is NOT already the title, so a label alert
// (title == alertname) is not double-counted; and the ref is additive, so the
// GitOps-failure source — whose title already carries "Kind/Name" — is not harmed
// (its extra namespace token is at worst neutral). Empty parts are dropped so the
// query never carries stray whitespace.
func buildRecallQuery(req Request) string {
	parts := make([]string, 0, 5)
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	add(req.Title)
	add(req.Message)
	add(req.Workload.Namespace)
	add(providers.NormalizeResourceName(req.Workload.Name))
	if an := req.Labels["alertname"]; an != req.Title {
		add(an)
	}
	return strings.Join(parts, " ")
}

// lookup returns the matched entry and a DERIVED confidence when a recall is
// trustworthy enough to short-circuit, else (nil, 0). The BM25 score is always
// recorded (even on rejection) so the thresholds can be tuned from live data. It is a
// thin wrapper over lookupWithUsage with no spend channel — kept for callers (and
// tests) that neither bound nor account for the per-investigation total.
func (r *Recall) lookup(ctx context.Context, req Request) (*catalog.Entry, float64) {
	e, conf, _ := r.lookupWithUsage(ctx, req, nil)
	return e, conf
}

// lookupWithUsage is lookup plus an optional spend channel: when a Reranker would run,
// the channel's ceiling is consulted BEFORE its paid completion and that completion's
// usage is accumulated into the channel's totals after it (nil ⇒ neither, which is
// exactly the old behaviour). The retrieval gate logic is identical to lookup — spend
// never changes WHICH entry wins, only whether the paid ranking step is affordable at
// all. The third return lists the entry paths the outcome gate (Gate 3) rejected this
// lookup (nil when none) so the caller's near-miss lead can exclude them.
func (r *Recall) lookupWithUsage(ctx context.Context, req Request, spend *recallSpend) (*catalog.Entry, float64, []string) {
	if r == nil || r.Catalog == nil {
		return nil, 0, nil
	}
	query := buildRecallQuery(req)
	// Mode select: hybrid (BM25+embedding, cosine-gated) when an embedder-backed
	// catalog is live, else BM25 — unchanged. The gate logic below is identical; only
	// the candidate source and the thresholds differ.
	minScore, marginGap, soloFloor := r.MinScore, r.MarginGap, r.SoloFloor
	var hits []catalog.ScoredEntry
	var err error
	if r.Hybrid != nil && r.Hybrid.HasVectors() {
		minScore, marginGap, soloFloor = r.HybridMinScore, r.HybridMarginGap, r.HybridMinScore
		hits, err = r.Hybrid.SearchHybrid(ctx, query, recallCandidateK)
	} else {
		hits, err = r.Catalog.SearchScored(query, recallCandidateK)
	}
	if err != nil || len(hits) == 0 {
		return nil, 0, nil
	}

	// Structural pre-filter: keep candidates whose stored resource agrees with the
	// alert's workload, preserving lexical order. Pre-filtering (rather than checking
	// only the top hit) lets a structurally-correct entry win even when wrong-workload
	// entries score higher on symptom tokens. Inactive entries (retired/draft) are
	// dropped here — filtering once at the single candidate source means the winner
	// AND every outcomeFallback runner-up (which walk this same slice) are guaranteed
	// active, so a retired entry can never fire on any path.
	var agreeing []catalog.ScoredEntry
	for _, h := range hits {
		// Commons entries ground kb_search; they NEVER answer an incident on their own.
		//
		// This has to be a structural check, not an inference from resource-lessness.
		// The reasoning everywhere else — "a resource-less entry can never agree with a
		// workload-carrying alert" — is true but incomplete: resourceAgrees has a
		// matchScopeless tier for requests that carry NO workload at all (PagerDuty, a
		// generic webhook, Grafana without Kubernetes labels), and a resource-less
		// commons entry agrees with exactly those. So a generic playbook could
		// short-circuit a real incident with textbook advice, which is the single
		// outcome the commons was designed never to produce.
		//
		// Enforced here rather than in resourceAgrees because it is a provenance rule,
		// not a scoping rule: the entry is disqualified by WHERE IT CAME FROM, however
		// well it matches.
		if h.Entry.Commons {
			continue
		}
		if !entryActive(h.Entry) {
			continue
		}
		if !entryInScope(h.Entry, req.Environment, req.Cluster) {
			continue
		}
		if entryAgrees(req.Workload, h.Entry, r.RequireWorkloadMatch) != matchNone {
			agreeing = append(agreeing, h)
		}
	}
	if len(agreeing) == 0 {
		if r.Metrics != nil {
			r.Metrics.RecallScore.Record(ctx, hits[0].Score) // best lexical score, for miss visibility
		}
		r.reject(ctx, "no_resource_match")
		return nil, 0, nil
	}

	// Retrieval's own best score, read before the reorder below moves it.
	best := agreeing[0].Score
	agreeing = blamedFirst(req.Workload, agreeing, r.RequireWorkloadMatch)
	winner := agreeing[0]
	score := winner.Score
	if r.Metrics != nil {
		r.Metrics.RecallScore.Record(ctx, score)
	}

	// The fire gate produces the recalled entry `e` and its confidence `conf`. Two
	// mutually-exclusive gates set them:
	//   - Reranker gate (default): a CALIBRATED, corpus-independent match confidence.
	//   - BM25-magnitude gate (`rerank: false`): the classic margin/solo-floor logic, unchanged.
	var e catalog.Entry
	var conf float64
	var margin float64 // meaningful only in the magnitude gate; 0 (and logged as such) under rerank
	if r.Rerank != nil {
		// Cost guard: the reranker is a paid LLM call placed in front of the "free"
		// short-circuit, so only spend it when retrieval surfaced something plausible —
		// the best structurally-agreeing candidate must clear a trivial retrieval-score
		// floor. Below it, retrieval found nothing worth reranking; fall through to a full
		// investigation WITHOUT making the call (asserted by the cost-guard test).
		if best < r.Rerank.MinScore {
			r.reject(ctx, "rerank_no_signal")
			return nil, 0, nil
		}
		// Rank only the top-K structurally-agreeing candidates (bounded for cost). They
		// are in lexical order, blamed matches first (blamedFirst).
		k := r.Rerank.K
		if k <= 0 || k > len(agreeing) {
			k = len(agreeing)
		}
		// Cost guard 2 — the SPEND ceiling, consulted BEFORE the call rather than after
		// it. The MinScore guard above asks "is this call worth making"; this one asks
		// "can this investigation pay for it". Both fall through the same way.
		if !r.affordRerank(ctx, req, agreeing[:k], spend) {
			return nil, 0, nil
		}
		matched, mconf, ok := r.Rerank.rank(ctx, req, agreeing[:k], spend)
		// Fire ONLY on a calibrated confidence at or above the (corpus-independent)
		// threshold. A no-match / low-confidence / hallucinated-id verdict falls through —
		// the false-recall guard (a wrong or absent match is worse than no recall).
		if !ok || mconf < r.Rerank.fireThreshold() {
			r.reject(ctx, "rerank_low_confidence")
			return nil, 0, nil
		}
		e = matched
		// The reranker's confidence IS a calibrated match confidence — use it directly as
		// the recall confidence, still capped below 1.0 (a cache hit never asserts
		// certainty). Outcome decay below can only lower it further.
		conf = clampF(mconf, 0, 0.90)
	} else {
		// Gate — margin among the structurally-agreeing candidates: a clear winner for
		// this workload, not merely the top lexical hit. A lone agreeing hit must clear
		// both the solo floor and the min score.
		match := entryAgreement(req.Workload, winner.Entry, r.RequireWorkloadMatch)
		strength := match.strength
		// An entry that only lists the resource as affected is no rival to one that
		// blames it: counting it would make an alert on the blamed resource harder to
		// recall each time another cause listed that resource.
		rivals := agreeing[1:]
		if match.culprit {
			rivals = slices.DeleteFunc(slices.Clone(rivals), func(h catalog.ScoredEntry) bool {
				return !entryAgreement(req.Workload, h.Entry, r.RequireWorkloadMatch).culprit
			})
		}
		margin = score
		confident := score >= soloFloor && score >= minScore
		if len(rivals) > 0 {
			margin = score - rivals[0].Score
			confident = score >= minScore && margin >= marginGap
		}
		// A scopeless match carries zero structural evidence, so the margin gate alone
		// is too weak: regardless of how many candidates agree, a scopeless winner must
		// ALSO clear the solo floor + min score, exactly like a lone hit.
		if strength == matchScopeless {
			confident = confident && score >= soloFloor && score >= minScore
		}
		if !confident {
			r.reject(ctx, "low_margin")
			return nil, 0, nil
		}
		e = winner.Entry
		conf = deriveRecallConfidence(score, margin, strength)
	}
	// Outcome decay (Gate 3), with a bounded runner-up fallback: a decayed winner
	// must not disable instant recall while a healthy corrected entry sits right
	// behind it. The winner is gated exactly as before; on a low_outcome rejection
	// the fallback (outcomeFallback) considers a few further candidates under the
	// SAME gate. The third return lists every outcome-rejected path so the caller's
	// near-miss lead can exclude them — an entry the gate just rejected must not
	// resurface as a "possibly-related lead".
	if r.Outcome != nil {
		counts, cerr := r.Outcome.OpenCounts()
		if cerr != nil {
			if r.Log != nil {
				r.Log.Warn("recall: outcome stats unavailable; skipping decay", "err", cerr)
			}
		} else {
			f, ok := r.outcomeGate(counts, e.Path)
			if !ok {
				r.reject(ctx, "low_outcome")
				return r.outcomeFallback(ctx, req, agreeing, counts, minScore, soloFloor, spend, []string{e.Path})
			}
			conf = clampF(conf*f, 0, 0.90)
		}
	}
	// Age down-weight: an entry no human has validated within StaleAfter carries its
	// years visibly. One multiplicative step — never a rejection: confirm and verify
	// remain the hard gates against a genuinely drifted answer, this only stops a
	// five-year-old runbook looking as confident as yesterday's. Freshness is
	// last_validated, else timestamp; a dateless or unparseable entry is exempt
	// (fail-safe: absent fields = pre-staleness behavior). It follows outcome decay so
	// the track-record floor rejection keeps priority (track record beats calendar).
	if r.StaleAfter > 0 {
		now := time.Now
		if r.Now != nil {
			now = r.Now
		}
		fresh := e.LastValidated
		if fresh == "" {
			fresh = e.Timestamp
		}
		if t, ok := catalog.ParseEntryDate(fresh); ok && now().Sub(t) > r.StaleAfter {
			conf = clampF(conf*staleFactor, 0, 0.90)
			if r.Log != nil {
				r.Log.Info("recall: stale entry down-weighted", "entry_id", e.Path, "validated", fresh, "stale_after", r.StaleAfter)
			}
		}
	}
	if r.Log != nil {
		r.Log.Info("instant recall decision",
			"alert", req.Title, "entry_id", e.Path, "score", score, "margin", margin, "confidence", conf)
	}
	return &e, conf, nil
}

// outcomeFallback runs after the fire-gate winner was rejected by outcome decay
// (Gate 3). It considers a BOUNDED number of further structurally-agreeing
// candidates, each subject to the same outcome gate, and returns the first healthy
// one — or (nil, 0, rejected) so the caller falls through to a full investigation
// with the rejected paths reported. Magnitude mode holds every fallback candidate
// to the CONSERVATIVE solo bar (soloFloor AND minScore): the margin-over-runner-up
// argument justified only the original winner, so a skipped-winner candidate gets
// the same bar as a lone hit.
func (r *Recall) outcomeFallback(ctx context.Context, req Request, agreeing []catalog.ScoredEntry, counts map[string]outcome.Aggregate, minScore, soloFloor float64, spend *recallSpend, rejected []string) (*catalog.Entry, float64, []string) {
	if r.Rerank != nil {
		// The rank verdict names ONE candidate, so a fallback needs a second — and
		// FINAL — rank call over the remaining candidates. Bounded by construction:
		// low_outcome rejections are rare and each call is ~1-2k tokens on the
		// verify tier. The same cost guard as the first call applies.
		remaining := make([]catalog.ScoredEntry, 0, len(agreeing))
		for _, cand := range agreeing {
			if !slices.Contains(rejected, cand.Entry.Path) {
				remaining = append(remaining, cand)
			}
		}
		if len(remaining) == 0 || remaining[0].Score < r.Rerank.MinScore {
			return nil, 0, rejected
		}
		k := r.Rerank.K
		if k <= 0 || k > len(remaining) {
			k = len(remaining)
		}
		// The SECOND rank call of this investigation, so unlike the first it has real
		// prior spend to be measured against — the first call's tokens are already in the
		// running total by now.
		if !r.affordRerank(ctx, req, remaining[:k], spend) {
			return nil, 0, rejected
		}
		matched, mconf, ok := r.Rerank.rank(ctx, req, remaining[:k], spend)
		if !ok || mconf < r.Rerank.fireThreshold() {
			r.reject(ctx, "rerank_low_confidence")
			return nil, 0, rejected
		}
		f, ok := r.outcomeGate(counts, matched.Path)
		if !ok {
			r.reject(ctx, "low_outcome")
			return nil, 0, append(rejected, matched.Path)
		}
		conf := clampF(clampF(mconf, 0, 0.90)*f, 0, 0.90)
		if r.Log != nil {
			r.Log.Info("instant recall runner-up fired after outcome rejection (re-rank)",
				"alert", req.Title, "entry_id", matched.Path, "rejected", rejected, "confidence", conf)
		}
		return &matched, conf, rejected
	}
	limit := min(len(agreeing), 1+maxOutcomeFallback)
	for _, cand := range agreeing[1:limit] {
		if cand.Score < soloFloor || cand.Score < minScore {
			continue // blamed matches come first, so a later one may score higher
		}
		f, ok := r.outcomeGate(counts, cand.Entry.Path)
		if !ok {
			r.reject(ctx, "low_outcome")
			rejected = append(rejected, cand.Entry.Path)
			continue
		}
		strength := entryAgrees(req.Workload, cand.Entry, r.RequireWorkloadMatch)
		// margin 0: a fallback candidate gets no decisive-winner bonus.
		conf := clampF(deriveRecallConfidence(cand.Score, 0, strength)*f, 0, 0.90)
		if r.Log != nil {
			r.Log.Info("instant recall runner-up fired after outcome rejection",
				"alert", req.Title, "entry_id", cand.Entry.Path, "rejected", rejected, "confidence", conf)
		}
		e := cand.Entry
		return &e, conf, rejected
	}
	return nil, 0, rejected
}

// nearMiss returns the top STRUCTURALLY-AGREEING candidate for a request, or nil.
// It is consulted by the loop ONLY when the confidence gate did NOT fire: the fire
// path discards every candidate on rejection, yet the structural pre-filter may have
// found an entry whose stored resource agrees with the alert's workload — a
// possibly-related past incident worth surfacing to the model as an UNVERIFIED lead
// (see the seed prompt's near-miss block) rather than throwing away.
//
// It reuses the SAME candidate window + structural pre-filter as lookupWithUsage —
// agreement is the only bar (no margin/solo-floor/outcome gate), because this is a
// hint to shape the prompt, never an answer: the returned entry is framed as
// untrusted and unverified, is subject to the same egress/ingress redaction as alert
// text, and (like instant recall) is gated off under actions.mode=auto by the
// caller. nil-safe; nil ⇒ no agreeing candidate (nothing to inject).
func (r *Recall) nearMiss(ctx context.Context, req Request) *catalog.Entry {
	return r.nearMissExcluding(ctx, req)
}

// nearMissExcluding is nearMiss with entries skipped by path. The verify-rejection
// path passes the entry verify has just refuted against live state — re-offering it
// as a "possibly-related lead" would hand the model the very hypothesis that was
// proven wrong — AND every path the outcome-decay gate (Gate 3) rejected this lookup:
// a decayed entry must not resurface as a lead either. Every other candidate remains
// eligible.
func (r *Recall) nearMissExcluding(ctx context.Context, req Request, exclude ...string) *catalog.Entry {
	if r == nil || r.Catalog == nil {
		return nil
	}
	query := buildRecallQuery(req)
	var hits []catalog.ScoredEntry
	var err error
	if r.Hybrid != nil && r.Hybrid.HasVectors() {
		hits, err = r.Hybrid.SearchHybrid(ctx, query, recallCandidateK)
	} else {
		hits, err = r.Catalog.SearchScored(query, recallCandidateK)
	}
	if err != nil || len(hits) == 0 {
		return nil
	}
	skip := make(map[string]bool, len(exclude))
	for _, p := range exclude {
		if p != "" {
			skip[p] = true
		}
	}
	for _, h := range hits {
		if skip[h.Entry.Path] {
			continue
		}
		// A retired/draft entry is not a lead: an entry retired for being wrong must
		// not be re-injected as a "possibly-related" hint any more than it may fire.
		if !entryActive(h.Entry) {
			continue
		}
		if !entryInScope(h.Entry, req.Environment, req.Cluster) {
			continue
		}
		if nearMissEntryAgrees(req.Workload, h.Entry, r.RequireWorkloadMatch) != matchNone {
			e := h.Entry
			return &e
		}
	}
	return nil
}

// entryActive reports whether an entry may participate in recall. Only the two
// known inactive states are excluded — an absent or foreign status stays active
// (OKF §9 tolerance), so pre-status catalogs behave byte-for-byte as before.
func entryActive(e catalog.Entry) bool {
	s := strings.TrimSpace(strings.ToLower(e.Status))
	return s != "retired" && s != "draft"
}

// nearMissAgrees is the structural gate for a NEAR-MISS, and it is deliberately looser
// than resourceAgrees.
//
// resourceAgrees guards INSTANT RECALL, which short-circuits the loop and presents a
// catalog entry as the answer. Refusing two distinct named workloads there is correct
// and must stay: auto-applying a pod's runbook to a HelmRelease alert would be wrong.
//
// A near-miss is not an answer. It is an UNVERIFIED lead, framed as such in the seed
// ("verify against live state, do not assume it applies"), redacted like alert text,
// and already disabled under actions.mode=auto. Judging it by the bar that protects an
// auto-executed action throws away the catalog's value at exactly the moment it is
// needed.
//
// The tier this adds is same-namespace/different-workload. Two named workloads in one
// namespace are very often the SAME incident seen from different objects, one step
// apart in the ownership chain: an alert on the HelmRelease `tooling/harbor` and a past
// incident filed on the pod `tooling/harbor-registry` are the same failure. Under
// resourceAgrees that pair is matchNone — so the entry is invisible to recall AND to
// the near-miss, and a full paid investigation runs beside a catalog that holds the
// answer. Observed live.
//
// requireWorkload is an explicit operator demand for exact agreement; it is honoured
// here too, so an operator who has asked for strictness does not silently get this tier.
// nearMissEntryAgrees is where the three recall fixes compose: a near-miss is judged by
// the LOOSE gate (nearMissAgrees — it is a lead, not an answer) applied to BOTH resources
// an entry carries (the fault locus, the resource the originating alert fired on, and
// those its cause affects). The stronger tier wins.
func nearMissEntryAgrees(reqW providers.Workload, e catalog.Entry, requireWorkload bool) matchStrength {
	best := nearMissAgrees(reqW, e.Resource, requireWorkload)
	if e.AlertResource != "" {
		if s := nearMissAgrees(reqW, e.AlertResource, requireWorkload); s > best {
			best = s
		}
	}
	for _, ref := range e.AffectedResources {
		best = max(best, nearMissAgrees(reqW, ref, requireWorkload))
	}
	return best
}

func nearMissAgrees(reqW providers.Workload, entryResource string, requireWorkload bool) matchStrength {
	if s := resourceAgrees(reqW, entryResource, requireWorkload); s != matchNone {
		return s
	}
	entryResource = plainRef(entryResource)
	if requireWorkload {
		return matchNone
	}
	if reqW.Namespace == "" || entryResource == "" {
		return matchNone
	}
	// Same namespace, different named workload — a lead, never an answer. The
	// namespace boundary is the limit: a hint from an unrelated namespace is noise.
	if strings.HasPrefix(entryResource, reqW.Namespace+"/") {
		return matchNamespace
	}
	return matchNone
}

// affordRerank reports whether this investigation may pay for a rank call over cands,
// consulting the spend ceiling BEFORE the completion is sent. It is the checking half
// of the rule Reranker.rank spends under; the two used to be one-sided, so the ceiling
// was first read on the way back out with the money already gone.
//
// A refusal falls through exactly as a no-match does, which is deliberate and is what
// keeps this inside the EXISTING ladder rather than beside it: declining the rerank
// does not stop the run, it hands the run to the full loop, whose first enforceBudget
// step sees the same crossed ceiling and fires the same nudge→kill rungs with the same
// reason. Firing a rung here as well would report one stop twice on
// runlore_investigation_budget_trips_total and inflate the nudge rate; recording it as
// a recall REJECTION instead puts it beside rerank_no_signal and rerank_low_confidence,
// where an operator already looks to learn why a rerank did not happen.
func (r *Recall) affordRerank(ctx context.Context, req Request, cands []catalog.ScoredEntry, spend *recallSpend) bool {
	// Gated whatever the backend, including jev, whose rank call itself spends no LLM
	// tokens: the recall it produces still runs confirmRecall and verifyFindings, which
	// are paid completions the ceiling never sees, so letting a crossed ceiling fire a
	// free rank call would have it buy a verify it was about to refuse.
	reason := spend.refuses(r.Rerank.requestEstimate(req, cands))
	if reason == "" {
		return true
	}
	r.reject(ctx, "rerank_over_budget")
	if r.Log != nil {
		r.Log.Warn("recall reranker skipped: the investigation's spend ceiling is already crossed; "+
			"falling through to a full investigation (which the budget ladder will stop)",
			"title", req.Title, "ceiling", reason, "candidates", len(cands))
	}
	return false
}

// reject records a rejection reason (nil-safe).
func (r *Recall) reject(ctx context.Context, reason string) {
	if r.Metrics != nil {
		r.Metrics.RecallRejections.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
	}
}

type matchStrength int

const (
	matchNone matchStrength = iota
	// matchScopeless is the weakest agreeing tier: BOTH sides carry no workload
	// scope at all. It exists so workload-less incident sources (PagerDuty carries
	// no Kubernetes namespace/name) can still recall hand-written runbooks and
	// curated Playbooks that are themselves resource-less. It provides zero
	// structural evidence, so the gate and the derived confidence treat it as
	// strictly weaker than any scoped tier.
	matchScopeless
	matchNamespace
	matchExact
)

// entryAgrees reports how strongly an alert's workload agrees with an ENTRY, on any
// of the resources it carries. See entryAgreement for which one, which decides whether
// recall may answer without looking at the blamed resource.
func entryAgrees(reqW providers.Workload, e catalog.Entry, requireWorkload bool) matchStrength {
	return entryAgreement(reqW, e, requireWorkload).strength
}

// agreement is how an alert's workload matches an entry, and through which role.
type agreement struct {
	strength matchStrength
	// culprit is true when the alert is on the resource the entry blames. When false,
	// the alert is only on something that cause can affect, which may be failing for
	// another reason: the blamed resource must show the fault before the entry answers.
	culprit bool
}

// entryAgreement matches an alert against the resources an entry carries:
//
//   - Resource          — where the fault was FOUND (the investigation's conclusion)
//   - AlertResource     — where the ALERT that produced the entry FIRED (when different)
//   - AffectedResources — what else the same cause hits
//
// Recall arrives with an alert's workload and nothing else, so an entry indexed only by
// its fault locus is unreachable from the alerts that would surface it. The other two
// are additional ways to agree, never replacements. The strongest tier wins, and the
// blamed resource wins a tie. Affected refs match exactly: no namespace tier.
func entryAgreement(reqW providers.Workload, e catalog.Entry, requireWorkload bool) agreement {
	best := agreement{resourceAgrees(reqW, e.Resource, requireWorkload), true}
	if e.AlertResource != "" {
		if s := resourceAgrees(reqW, e.AlertResource, requireWorkload); s > best.strength {
			best = agreement{s, false}
		}
	}
	for _, ref := range e.AffectedResources {
		if s := resourceAgrees(reqW, ref, true); s > best.strength {
			best = agreement{s, false}
		}
	}
	return best
}

// resourceAgrees reports how strongly the alert's workload agrees with an entry's
// stored resource. requireWorkload demands an exact namespace+name match — which
// also disables the scopeless tier (a scopeless pair can never provide one).
func resourceAgrees(reqW providers.Workload, entryResource string, requireWorkload bool) matchStrength {
	entryResource = plainRef(entryResource)
	// Scopeless tier: a request with NO workload at all may agree ONLY with entries
	// that are themselves resource-less. This never loosens scoped matching — a
	// request carrying ANY scope hint (namespace, or even a bare name) falls through
	// to the unchanged rules below, where a resource-less entry never agrees.
	if reqW.Namespace == "" && reqW.Name == "" {
		if entryResource == "" && !requireWorkload {
			return matchScopeless
		}
		return matchNone
	}
	if entryResource == "" || reqW.Namespace == "" {
		return matchNone
	}
	if refsAgree(reqW, entryResource) {
		return matchExact
	}
	if requireWorkload {
		return matchNone
	}
	// Namespace-level agreement only when one side is a bare namespace — never two
	// distinct named workloads (that would defeat disambiguation).
	if entryResource == reqW.Namespace { // entry is a bare namespace; reqW is in it
		return matchNamespace
	}
	if reqW.Name == "" && strings.HasPrefix(entryResource, reqW.Namespace+"/") { // reqW is a bare namespace; entry named in it
		return matchNamespace
	}
	return matchNone
}

// plainRef drops the kind of an entry's typed resource, "kind.group://namespace/name":
// an alert has no such kind to compare it with. An object without a namespace keeps
// its kind, because its name alone would read as a namespace.
func plainRef(ref string) string {
	if _, path, typed := strings.Cut(ref, "://"); typed && strings.Contains(path, "/") {
		return path
	}
	return ref
}

// refsAgree reports whether two rendered "namespace/name" resource refs name the
// same resource. Every way one resource can be SPELLED two ways is forgiven here,
// because each of them otherwise costs a full paid investigation beside a catalog
// that already holds the answer:
//
//   - The volatile pod-hash suffix. A pod-scoped alert (KubePodNotReady carries only
//     a `pod` label — no deployment/workload label) arrives with the full pod name,
//     e.g. tooling/harbor-registry-59598dbd57-ltkzw, while the KB entry stores the
//     controller family tooling/harbor-registry. Normalizing BOTH sides also matches
//     an entry written before the curator-side CORE-681 fix, which may itself still
//     carry a hash.
//   - The two spellings of a cloud resource, which is what this replaced a plain
//     string comparison for. A CloudWatch alert identifies one RDS instance by its
//     DBInstanceIdentifier dimension on one firing and by its full ARN on the next,
//     and the live catalog holds entries in both forms
//     ("observability/arn:aws:rds:…:db:compute-stages" beside short names).
//     Canonicalising new alerts at ingestion cannot reach those already-written
//     entries, so the gate itself compares names as cloud resource identities (see
//     providers.ResourceID).
//
// What is forgiven is the SPELLING, never the SCOPE. The request is compared as
// providers.Workload.ResourceID — the name resolved as a cloud identifier, qualified
// by the account and region ingestion stamped on the workload — so an alert from one
// AWS account no longer agrees with a catalog entry still filed under a full ARN in
// another. That comparison only became possible when the account stopped being
// carried inside the name: ingestion reduces the name to its bare identifier, so
// before it had a field of its own the request side was ALWAYS unqualified here and
// the qualifier check was vacuous for alert traffic. An absent qualifier still means
// unknown rather than different, so an alert that carries no account (every
// Kubernetes workload, and any stack whose rules omit the label) matches exactly as
// it did.
//
// Only the NAME half is normalized, never the namespace: the ref is cut on the FIRST
// "/" and Kubernetes namespaces never contain one, so a slash-style ARN in the name
// half survives whole. Both sides must be scoped the same way — a bare namespace and
// a named workload inside it are not an exact match; the caller decides that pair on
// its weaker namespace tier.
func refsAgree(reqW providers.Workload, b string) bool {
	ans, _, aScoped := strings.Cut(reqW.Ref(), "/")
	bns, bname, bScoped := strings.Cut(b, "/")
	if ans != bns || aScoped != bScoped {
		return false
	}
	if !aScoped {
		// Two bare namespaces (or two empties): ans == bns has already decided it.
		// Falling through would reach the same answer via two empty names, so this is
		// an intent marker and a short-circuit, not a case the comparison below would
		// get wrong.
		return true
	}
	// The request's name half is not re-cut out of the ref: reqW.ResourceID already
	// holds it, resolved and qualified, and a namespace never contains a "/". The
	// entry's name is read the way the request's Kind licenses (#513: a pod-scoped
	// request also agrees with an entry filed under a sibling StatefulSet replica).
	return reqW.AgreesWithEntryName(bname)
}

func clampF(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// outcomeGate applies outcome decay (Gate 3) to ONE candidate entry, given the
// OpenCounts snapshot the caller fetched once per lookup. It returns the decay
// factor to multiply into the recall confidence, and ok=false when the entry's
// track record falls below OutcomeFloor (the caller must not fire this entry).
// Fail-safe: an entry with no recall/feedback history returns (1, true) —
// absence of evidence never blocks a recall.
func (r *Recall) outcomeGate(counts map[string]outcome.Aggregate, path string) (float64, bool) {
	agg, ok := counts[path]
	if !ok {
		return 1, true
	}
	// Second fail-safe, same principle as the first: an entry that has been recalled
	// but has accumulated NO outcome of any kind — no resolve, no vote, no confirm —
	// while the deployment has never delivered a single resolve is not a failing entry.
	// It is an entry nobody can grade. Decaying it treats "we never asked" as "the
	// answer was wrong": with the default k=2 a single recall lands at 0.333, under the
	// 0.5 floor, and the entry is locked out permanently after ONE use. Withhold decay
	// until some ground truth exists — a human 👍/👎 still works here and is, per
	// docs/learning-loop.md, the only evidence these deployments can ever accumulate.
	//
	// Scoped tightly so the intended decay is untouched: the moment the entry earns any
	// evidence, OR the ledger observes any resolve at all, the full posterior applies —
	// including every unresolved recall banked up to that point. A genuinely stale entry
	// on a working resolve channel still decays exactly as before.
	if !agg.HasEvidence() && !r.Outcome.ResolveChannelLive() {
		return 1, true
	}
	f := agg.Factor(r.OutcomePrior)
	return f, f >= r.OutcomeFloor
}

// outcomeFactor decays a recall's confidence by its track record as the posterior
// mean of a symmetric Beta(k/2, k/2) prior over the success rate:
//
//	factor = (resolved + up + confirmWeight·confirms + k/2) /
//	         (recalls + up + down + confirmWeight·confirms + k)
//
// Human 👍/👎 feedback (up/down) are extra Bernoulli observations in the SAME
// posterior — a 👍 is one success, a 👎 one failure, each weighing exactly like a
// resolved/unresolved recall. That is deliberate: feedback is the only ground
// truth non-resolvable sources (GitOps failures) can ever accumulate, since their
// recalls are excluded from resolve-based decay (see outcome.applyOpenLocked).
//
// confirms are machine confirmations — fresh investigations that independently
// re-derived a contested entry's conclusion — folded in as recovery evidence at
// HALF a human observation (confirmWeight): a standing 👎 forces re-investigation,
// and two such confirmations bring a single-👎 entry back to the floor, so a human
// still outranks any single machine confirmation. The single definition of the
// formula lives on outcome.Aggregate.Factor; this thin delegate keeps the recall
// gate and the curate retirement pass reading the same decay.
//
// k is the total pseudo-observation count (the prior strength). With the default
// k=2 this is the documented Beta(1,1) posterior (resolved+up+1)/(recalls+up+down+2):
// an entry with no history sits at the prior mean 0.5, a consistently-resolving one
// asymptotes toward 1 without ever reaching it, and one that recalls-but-never-
// resolves decays fast (0.333 after a single unresolved recall — or a single 👎).
// Always in (0, 1) for k > 0, resolved ≤ recalls and non-negative votes. Entries
// with no recall or feedback history never reach this gate (they are absent from
// OpenCounts), so a brand-new entry is not punished by the 0.5 prior mean.
func outcomeFactor(recalls, resolved, up, down, confirms int, k float64) float64 {
	return outcome.Aggregate{Recalls: recalls, Resolved: resolved, FeedbackUp: up, FeedbackDown: down, Confirms: confirms}.Factor(k)
}

// deriveRecallConfidence turns the match signals into an explainable confidence,
// capped below 1.0 — a cache hit never asserts certainty. (Constants are the shape;
// tune via recall_score / recall_rejections.)
func deriveRecallConfidence(score, margin float64, strength matchStrength) float64 {
	base := 0.55
	if score > 0 {
		base = 0.55 + 0.30*clampF(margin/score, 0, 1) // decisive winner → up to 0.85
	}
	// Scopeless is the weakest tier: with zero structural evidence the confidence
	// rides on the lexical margin alone, so it starts lower AND is capped below
	// every scoped tier — a workload-less recall must never look as trustworthy as
	// a namespace- or workload-anchored one.
	if strength == matchScopeless {
		return clampF(base-0.10, 0.45, 0.70)
	}
	if strength == matchExact {
		base += 0.05
	}
	return clampF(base, 0.50, 0.90)
}

// citeEntry records which entry a recalled finding came from. It is called after the
// review: no tool result shows the match, so a reviewer asked to trace it could only call
// it unproven, and lowered every recalled answer for it.
func citeEntry(inv *providers.Investigation, path string) {
	if len(inv.RootCauses) > 0 {
		rc := &inv.RootCauses[0]
		rc.Evidence = append(slices.Clip(rc.Evidence), fmt.Sprintf("instant recall: matched knowledge-base entry %q", path))
	}
}

// recalledInvestigation builds findings directly from a catalog entry, using the
// derived recall confidence. It is explicit that this is a recalled match, not a
// fresh investigation.
func recalledInvestigation(req Request, e catalog.Entry, confidence float64) providers.Investigation {
	rc := providers.Hypothesis{
		Summary:    e.Title + " — " + e.Description,
		Confidence: confidence,
	}
	inv := providers.Investigation{
		Title:         req.Title,
		Confidence:    confidence,
		RootCauses:    []providers.Hypothesis{rc},
		Unresolved:    []string{"recalled from the catalog without a fresh investigation — confirm it still applies"},
		Recalled:      true,
		RecalledEntry: e.Path,
		Resource:      req.Workload,

		RecalledResources: append([]string{e.Resource}, e.AffectedResources...),
	}
	// Quote the entry's human-reviewed cause + resolution so the notification makes the
	// cache hit substantive (the "⚡ instant recall" block), not just a low-confidence
	// finding. The recall track record (resolve rate) is filled in downstream by
	// onInvestigationComplete, which has the outcome ledger. Best-effort: empty sections
	// simply render nothing.
	if cause, resolution := e.Section("Cause"), e.Section("Resolution"); cause != "" || resolution != "" {
		inv.Prior = &providers.PriorKnowledge{Cause: cause, Resolution: resolution, EntryPath: e.Path}
	}
	stampRequestFacts(&inv, req) // same trigger-time facts as the full-loop site, factored to prevent drift
	return inv
}
