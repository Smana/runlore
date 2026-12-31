// SPDX-License-Identifier: Apache-2.0

// Package curator is the file-time learning gate: it dedups a finding against the
// catalog and open PRs, gates on quality, and drafts a merge-ready PR for novel,
// quality findings. Uncertain/low-quality findings produce NO repo artifact (the
// chat delivery already informed the human). It never opens issues — the only
// issues are knowledge-gap issues, opened by the curate agent (Phase 2).
package curator

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/kbvalidate"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/samecause"
	"github.com/Smana/runlore/internal/telemetry"
)

// ConfirmationSink records that a FRESH investigation independently reached an
// existing catalog entry's conclusion (identical DupFingerprint) — the recovery
// evidence that lets a contested entry's outcome factor climb back (see
// outcome.Ledger.Confirm, which satisfies this). Optional and nil-safe, like
// Metrics: a curator without a ledger simply keeps today's behavior.
type ConfirmationSink interface {
	Confirm(entry, triggerKey, dupFP string, at time.Time) error
}

// Related-knowledge bounds: how many BM25 neighbors a drafted PR shows the
// reviewer, and the noise floor below which a "neighbor" is lexical debris.
// The floor is deliberately low — BM25 absolute scores are corpus-dependent
// (see the recall margin gate), so the top-k cap does the real limiting and
// the floor only drops near-zero matches on genuinely novel incidents.
const (
	relatedK     = 5
	relatedFloor = 0.2
)

// Curator is the file-time learning gate. It dedups, quality-gates, and drafts a
// merge-ready PR for novel quality findings; everything else produces no repo
// artifact.
type Curator struct {
	Forge         providers.CurationForge
	Catalog       catalog.ScoredSearcher // nil ⇒ no catalog dedup
	Metrics       *telemetry.Metrics     // optional; nil-safe — dedup score unrecorded when unset
	DupScore      float64                // catalog BM25 dup threshold
	MinConfidence float64                // quality gate: minimum overall confidence
	// SkipVerdicts holds verdicts that must NOT draft a KB PR (e.g. no_action).
	// A nil/empty map draws no distinction — every verdict is eligible, preserving
	// pre-gate behaviour.
	SkipVerdicts  map[providers.Verdict]bool
	Confirmations ConfirmationSink // optional; nil-safe — dedup matches are recovery evidence
	// Comparer, when set, replaces the fingerprint and dup_score gates: the finding is
	// compared by cause with the records on the same resource (see curateByCause).
	// Nil ⇒ the BM25 path. The two bars below apply to its answer.
	Comparer           samecause.Comparer
	DedupSkipAbove     float64
	DedupAnnotateAbove float64
	// Proposer takes a new affected resource of a merged entry. Nil means log only.
	Proposer AffectedProposer
	// RejectionWindow is how long a plain close of a KB PR keeps its cause from being
	// filed again. A not-kb-worthy or wontfix close has no end. By-cause path only.
	RejectionWindow time.Duration
	Repeats         RepeatSink // optional; nil records no repeat, so the cooldown never grows
	// Unfiled holds a self-healed incident back until it returns. Nil files it at once. By-cause
	// path only.
	Unfiled UnfiledStore
	// ScopeEnvironments, when true (multi-cluster mode), populates Environments on
	// drafted entries from inv.Environment when non-empty. Clusters is never set.
	ScopeEnvironments bool
	Log               *slog.Logger
}

// Curate applies the three-step gate. It returns the created PR ref, or an empty
// ref when the finding was coalesced (duplicate) or dropped (below the bar).
func (c *Curator) Curate(ctx context.Context, inv providers.Investigation) (providers.Ref, error) {
	if inv.Cluster != "" {
		scoped := *c
		scoped.Log = logging.WithCluster(c.Log, inv.Cluster)
		c = &scoped
	}
	// A recall is a match against an existing entry — not novel; never re-curate it
	// (chat delivery still happens upstream). Avoids drafting near-duplicate PRs.
	if inv.Recalled {
		c.Log.Info("skipping curation of a recalled finding (cache hit, not novel)", "title", inv.Title)
		return providers.Ref{}, nil
	}

	// Verdict gate: an operator can configure benign verdicts (e.g. no_action) to
	// stay out of the KB review queue — chat delivery already informed the human, so
	// no repo artifact (PR or coalesce comment) is created. Sits alongside the quality
	// and dedup gates; nil/empty map ⇒ every verdict is eligible (backward-compatible).
	if c.SkipVerdicts[inv.Verdict] {
		c.Log.Info("skipping curation: verdict configured to skip a KB PR (chat-only)",
			"verdict", inv.Verdict, "title", inv.Title)
		return providers.Ref{}, nil
	}

	// 1. quality gate FIRST — a finding below the bar (e.g. unverified) produces NO
	// repo artifact at all: not a PR, and not a coalesce comment on an existing PR.
	// Gating before dedup keeps the open-PR coalesce path from posting an unreviewed
	// finding onto a verified PR.
	if !meetsBar(inv, c.MinConfidence) {
		c.Log.Info("finding below the quality bar; chat-only, no KB artifact",
			"confidence", inv.Confidence, "root_causes", len(inv.RootCauses))
		return providers.Ref{}, nil
	}

	if c.Comparer != nil {
		return c.curateByCause(ctx, inv)
	}

	// 2. dedup — catalog exact fingerprint first (deterministic identity, no
	// threshold to tune), then catalog BM25 (observe the top-hit score on every
	// check), then open PRs
	if e, found := findFingerprintInScope(c.Catalog, DupFingerprint(inv), inv.Environment, inv.Cluster); found {
		c.Log.Info("finding matches a catalog entry's fingerprint; not filing", "entry", e.Title, "path", e.Path)
		// Recovery evidence: a fresh investigation independently re-derived this
		// entry's conclusion — exactly what a standing 👎 forces.
		c.confirm(e.Path, inv)
		return providers.Ref{}, nil
	}
	nov := Novelty{Catalog: c.Catalog, DupScore: c.DupScore}
	hits, herr := nov.Hits(ctx, inv, relatedK)
	if herr != nil {
		c.Log.Warn("dedup: catalog search failed", "err", herr)
	} else {
		var inScope []catalog.ScoredEntry
		for _, h := range hits {
			if h.Entry.InScope(inv.Environment, inv.Cluster) {
				inScope = append(inScope, h)
			}
		}
		if len(inScope) > 0 {
			if c.Metrics != nil {
				c.Metrics.CurationDedupScore.Record(ctx, inScope[0].Score)
			}
			// Log the score on EVERY dedup decision, not only when the gate fires.
			//
			// dup_score cannot be tuned by observation unless the below-threshold case is
			// visible, and previously only the firing branch logged. A deployment where the
			// gate never fires therefore produced no score data at all — and the
			// curation_dedup_score histogram cannot fill that gap, because its lowest
			// boundary above zero is 5, which is also the default threshold: every
			// non-firing observation collapses into one bucket.
			//
			// Not hypothetical. On a ~50-entry catalog measured 2026-08-14 the BM25 scores
			// run sub-1 (a live instant-recall hit scored 0.494) against the default
			// dup_score of 5.0, so the gate is effectively inert: RunLore re-filed an entry
			// for a fault the catalog already documented, under the same resource. Nothing
			// in the operator's data could have told them what to set instead.
			//
			// Info rather than Debug: curation is infrequent (5 decisions in 30 days on that
			// deployment), so this is a handful of lines, and it is the only way to answer
			// "what should dup_score be?".
			if inScope[0].Score >= c.DupScore {
				c.Log.Info("dedup: duplicates a catalog entry; not filing",
					"entry", inScope[0].Entry.Title, "path", inScope[0].Entry.Path,
					"score", inScope[0].Score, "dup_score", c.DupScore)
				return providers.Ref{}, nil
			}
			c.Log.Info("dedup: top hit below dup_score; filing",
				"top_entry", inScope[0].Entry.Title, "path", inScope[0].Entry.Path,
				"score", inScope[0].Score, "dup_score", c.DupScore)
		}
	}
	if n, ok, err := c.duplicateOpenPR(ctx, inv); err != nil {
		c.Log.Warn("dedup: list open PRs failed", "err", err)
	} else if ok {
		// n came from ListPRsByLabel, so it is a PR/MR number — a repeat goes on the
		// PR, never on an issue (on GitLab the two number spaces are disjoint).
		if err := c.Forge.UpsertRepeatComment(ctx, n, repeatOf(inv, time.Now())); err != nil {
			c.recordCuration(ctx, "pr", "error")
			return providers.Ref{}, fmt.Errorf("repeat comment: %w", err)
		}
		c.Log.Info("finding coalesced onto an open PR", "pr", n)
		c.recordCuration(ctx, "pr", "coalesced")
		return providers.Ref{}, nil
	}

	return c.file(ctx, inv, hits, nil, nil)
}

// file drafts the entry and opens its PR: the third step of both paths. hits is the
// reviewer's related-knowledge list; suspect, when set, is the record the PR is marked
// a possible duplicate of, and returned the earlier sighting of a self-healed fault.
func (c *Curator) file(ctx context.Context, inv providers.Investigation, hits []catalog.ScoredEntry, suspect *providers.RelatedEntry, returned *providers.Returned) (providers.Ref, error) {
	// 3. draft a merge-ready PR (labels: runlore + triggered; the curate agent
	// later advances solved/resolved/ready-to-merge — Phase 2, not here)
	entry := draftKBEntry(inv)
	if c.ScopeEnvironments && inv.Environment != "" {
		entry.Environments = []string{inv.Environment}
	}
	// Reviewer context: the finding is novel, so its BM25 neighborhood is
	// precisely what the reviewer needs to double-check that call.
	entry.Related = relatedEntries(hits)
	// SuspectedDuplicate is review metadata for the PR description only — never Body,
	// which is committed into the catalog file, so a merged entry never carries a
	// stale review note.
	entry.SuspectedDuplicate = suspect
	entry.Returned = returned
	if c.Comparer != nil && len(inv.RootCauses) > 0 {
		entry.Cause = redact.Secrets(inv.RootCauses[0].Summary)
	}
	// The draft-time report the thread path also runs (kbvalidate.WarnDraft): it
	// never blocks the PR, so it sits before OpenPR rather than gating it. Metrics
	// travels with it (nil-safe) because the counter is what makes a defect
	// alertable, and recordCuration below scores this very PR "opened" whether or
	// not the entry inside it can ever be recalled.
	kbvalidate.WarnDraft(ctx, c.Log, c.Metrics, entry)
	ref, err := c.Forge.OpenPR(ctx, entry)
	if err != nil {
		c.recordCuration(ctx, "pr", "error")
		return providers.Ref{}, fmt.Errorf("open PR: %w", err)
	}
	c.Log.Info("curated as PR", "url", ref.URL, "confidence", inv.Confidence)
	c.recordCuration(ctx, "pr", "opened")
	return ref, nil
}

// fingerprintFinder is the optional exact-identity dedup surface of the catalog
// (implemented by *catalog.Catalog). Kept an optional type-assert — like
// providers.GitOpsInspector — so ScoredSearcher fakes and remote indexes without
// fingerprint support keep working unchanged.
type fingerprintFinder interface {
	FindFingerprint(fp string) (catalog.Entry, bool)
}

// scopedFingerprintFinder is the scope-aware exact-identity dedup surface
// implemented by *catalog.Catalog so an out-of-scope entry with the same
// fingerprint cannot shadow an in-scope one.
type scopedFingerprintFinder interface {
	FindFingerprintInScope(fp, environment, cluster string) (catalog.Entry, bool)
}

// findFingerprintInScope looks up an in-scope entry matching fp. It prefers a
// scope-aware lookup (or full entry scan via entryLister) over the unscoped
// FindFingerprint so an out-of-scope entry carrying the same fingerprint never
// shadows an in-scope entry ordered after it.
func findFingerprintInScope(cat catalog.ScoredSearcher, fp, environment, cluster string) (catalog.Entry, bool) {
	if fp == "" || cat == nil {
		return catalog.Entry{}, false
	}
	if sf, ok := cat.(scopedFingerprintFinder); ok {
		return sf.FindFingerprintInScope(fp, environment, cluster)
	}
	if el, ok := cat.(entryLister); ok {
		for _, e := range el.Entries() {
			if e.Fingerprint == fp && e.InScope(environment, cluster) {
				return e, true
			}
		}
		return catalog.Entry{}, false
	}
	if ff, ok := cat.(fingerprintFinder); ok {
		if e, found := ff.FindFingerprint(fp); found && e.InScope(environment, cluster) {
			return e, true
		}
	}
	return catalog.Entry{}, false
}

// recordCuration increments the curations_total counter (nil-safe). kind is the
// forge artifact (e.g. "pr"); result is opened | coalesced | rejected | unfiled | error.
func (c *Curator) recordCuration(ctx context.Context, kind, result string) {
	if c.Metrics == nil {
		return
	}
	c.Metrics.Curations.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", kind), attribute.String("result", result)))
}

// duplicateOpenPR reports an open KB PR whose stored dedup fingerprint matches this
// finding's — deterministic identity (resource + cause), not the LLM's free-text
// title. An empty fingerprint (no resource and no cause) never matches.
func (c *Curator) duplicateOpenPR(ctx context.Context, inv providers.Investigation) (int, bool, error) {
	want := DupFingerprint(inv)
	if want == "" {
		return 0, false, nil
	}
	prs, err := c.Forge.ListPRsByLabel(ctx, "runlore")
	if err != nil {
		return 0, false, err
	}
	for _, pr := range prs {
		if providers.ParseFingerprintMarker(pr.Body) == want {
			return pr.Number, true, nil
		}
	}
	return 0, false, nil
}

// MeetsBar reports whether inv passes Curate's first two gates, the verdict and the quality bar: a
// finding that fails either is never drafted, whatever the dedup gates would say.
func (c *Curator) MeetsBar(inv providers.Investigation) bool {
	return !c.SkipVerdicts[inv.Verdict] && meetsBar(inv, c.MinConfidence)
}

// meetsBar is the file-time QUALITY gate (not the merge condition): an
// adversarially-reviewed, confident root cause with cited evidence AND a provenance
// anchor (a causing change or a fixing action). The resolved/accepted MERGE
// condition is enforced later by the curate agent + the human.
func meetsBar(inv providers.Investigation, minConf float64) bool {
	if !inv.Verified {
		return false // only findings that survived the adversarial review reach the shared catalog
	}
	if inv.Confidence < minConf || len(inv.RootCauses) == 0 {
		return false
	}
	top := inv.RootCauses[0]
	if top.Summary == "" || len(top.Evidence) == 0 {
		return false
	}
	// Provenance: actionable knowledge, not a symptom restatement — anchored to a
	// causing change (ChangeRef) or a fixing action (SuggestedAction).
	return top.ChangeRef != "" || top.SuggestedAction != ""
}

// toRelatedEntry maps one scored catalog hit to the reviewer-context shape shared
// by the Related list and SuspectedDuplicate.
func toRelatedEntry(h catalog.ScoredEntry) providers.RelatedEntry {
	return providers.RelatedEntry{Path: h.Entry.Path, Title: h.Entry.Title, Resource: h.Entry.Resource, Score: h.Score}
}

// relatedEntries maps the draft-time search hits to the PR's reviewer-context
// list, dropping noise-floor matches. Order (best first) is preserved.
func relatedEntries(hits []catalog.ScoredEntry) []providers.RelatedEntry {
	var out []providers.RelatedEntry
	for _, h := range hits {
		if h.Score < relatedFloor {
			continue
		}
		out = append(out, toRelatedEntry(h))
	}
	return out
}

// repeatOf is the sighting recorded on the open PR. The cause and the resource are model and
// alert text, redacted here because internal/providers imports no internal package.
// SameCause stays false: only the trigger matched.
func repeatOf(inv providers.Investigation, at time.Time) providers.Repeat {
	resource := inv.AlertResource.Ref()
	if resource == "" {
		resource = inv.Resource.Ref()
	}
	var cause string
	if len(inv.RootCauses) > 0 {
		cause = inv.RootCauses[0].Summary
	}
	return providers.Repeat{
		At: at, Resource: redact.Secrets(resource), Cause: redact.Secrets(cause), Confidence: inv.Confidence,
	}
}
