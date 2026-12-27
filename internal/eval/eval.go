// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/embed"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

// HybridRecallConfig configures hybrid (BM25 + embedding cosine) instant recall for
// the replay runner. Built from config.Catalog.InstantRecall + config.Model.Embeddings
// in internal/app/eval.go, or injected directly in tests.
type HybridRecallConfig struct {
	Embedder  catalog.Embedder
	MinScore  float64 // cosine floor (0 ⇒ production default 0.80)
	MarginGap float64 // cosine margin over runner-up (0 ⇒ production default 0.05)
}

const (
	defaultHybridMinScore  = 0.80
	defaultHybridMarginGap = 0.05
)

// Runner replays cases through the investigation loop with a given model.
type Runner struct {
	Model providers.ModelProvider
	Log   *slog.Logger
	// Spend is the per-investigation ceiling set handed to every replayed loop. Its
	// zero value runs every case unbounded against the operator's paid model, which
	// is what this runner did before it had the field.
	Spend Spend
	// Hybrid, when non-nil with a non-nil Embedder, attaches the embedder to each
	// per-case catalog fixture and arms cosine-gated hybrid recall (matching
	// production BuildCatalog + BuildModelAndTools).
	Hybrid *HybridRecallConfig
	// Review runs the adversarial review on every case, not only on those with a
	// catalog. Rules delivers the rules' score (investigation.confidence: rules).
	Review, Rules bool
	// Answers, when set, counts how the model answered each question.
	Answers *AnswerCounter
	// OnCaseDone, when set, is called after each case finishes its n repeats, in
	// case order. RunN is sequential and holds every result until the whole campaign
	// ends, so without this a nightly run emits nothing for its entire duration —
	// which left an eval that was being killed at the 20-minute mark looking
	// indistinguishable from one that was merely slow. Progress only; the campaign
	// value is unaffected.
	OnCaseDone func(done, total int, a CaseAggregate)
}

// Run-error notes: the two Result.Missing entries that mean a repeat never produced
// an answer to score at all, as opposed to answering something that was then judged
// wrong. Report.Errored keys on these prefixes to tell a broken run apart from a
// genuine zero, so producer and consumer share these constants instead of matching
// literals across files — the coupling is a compiler edge, not a string coincidence.
const (
	noteInvestigationError  = "investigation error: "
	noteCatalogFixtureError = "catalog fixture load error: "
)

func (r *Runner) runOne(ctx context.Context, c Case) Result {
	counter, counted := r.Model.(UsageCounter)
	var before providers.Usage
	if counted {
		before = counter.Total()
	}

	tools := make([]investigate.Tool, 0, len(c.Tools))
	for name, output := range c.Tools {
		tools = append(tools, staticTool{name: name, output: output})
	}
	// When the case ships a catalog fixture, seed instant recall + the verify pass so
	// the replay exercises the closed recall→verify loop exactly as production does
	// (BuildModelAndTools). Cases without a fixture replay with no recall, unchanged.
	var recall *investigate.Recall
	reloadSink := &embed.UsageSink{}
	if c.hasCatalog() {
		var emb catalog.Embedder
		if r.Hybrid != nil {
			emb = r.Hybrid.Embedder
		}
		cat, err := c.buildCatalogWithEmbedder(embed.WithUsageSink(ctx, reloadSink), emb)
		if err != nil {
			return Result{Name: c.Name, Missing: []string{noteCatalogFixtureError + err.Error()}}
		}
		// kb_search is offered on catalog EXISTENCE, which is the rule production uses:
		// BuildModelAndTools appends KBSearchTool whenever the catalog is non-nil, above
		// and independent of both instant recall and the commons. Gating it on
		// commons_dir instead would invent a second rule and leave the replay arm
		// disagreeing with production AND with the live arm, which takes its BaseTools
		// straight from BuildModelAndTools — a catalog_dir case would then replay a tool
		// surface no deployment ever ships (after verify withdraws a recalled entry,
		// production's model can still look the entry up; the replay's could not).
		//
		// For a commons case this is additionally the ONLY route by which the corpus can
		// reach the model at all, since recall refuses commons entries by provenance.
		tools = append(tools, investigate.KBSearchTool{Catalog: cat})
		rc := c.recallConfig()
		recall = &investigate.Recall{
			Catalog:              cat,
			MinScore:             rc.MinScore,
			MarginGap:            rc.MarginGap,
			SoloFloor:            rc.SoloFloor,
			RequireWorkloadMatch: rc.RequireWorkloadMatch,
			OutcomePrior:         rc.OutcomePrior,
			OutcomeFloor:         rc.OutcomeFloor,
		}
		if r.Hybrid != nil && r.Hybrid.Embedder != nil {
			recall.Hybrid = cat
			recall.HybridMinScore = cmp.Or(rc.HybridMinScore, r.Hybrid.MinScore, defaultHybridMinScore)
			recall.HybridMarginGap = cmp.Or(rc.HybridMarginGap, r.Hybrid.MarginGap, defaultHybridMarginGap)
		}
	}
	var got providers.Investigation
	var decision investigate.RecallDecision
	done := false
	li := &investigate.LoopInvestigator{
		Model:    r.Model,
		Tools:    tools,
		Log:      r.Log,
		Recall:   recall,
		Verify:   r.Review || recall != nil, // recall is untrusted; verify guards it (the property under test)
		OnRecall: func(d investigate.RecallDecision) { decision = d },

		RulesConfidence: r.Rules,
		// The same ceilings the production loop runs under: a case that would be
		// nudged or hard-killed in production must be here too, or the campaign
		// scores a loop no deployment ever runs.
		MaxTokensPerInvestigation: r.Spend.MaxTokensPerInvestigation,
		MaxCostPerInvestigation:   r.Spend.MaxCostPerInvestigation,
		Pricing:                   r.Spend.Pricing,
		Verifier:                  r.Spend.Verifier,
		OnComplete: func(inv providers.Investigation) {
			got, done = inv, true
		},
	}
	if r.Answers != nil {
		li.Metrics = r.Answers.metrics
		if recall != nil {
			recall.Metrics = r.Answers.metrics
		}
	}
	// DisplayName, never Name: the slug is a file name, and one that names the answer
	// ("hpa-ceiling-saturation") would open the seed prompt with it before a single
	// tool is called. Production seeds the alert's own title, so replay does too.
	req := investigate.Request{Source: investigate.SourceAlert, Title: c.DisplayName(), Message: c.Prompt, Workload: c.workload()}
	if err := li.Investigate(ctx, req); err != nil {
		return Result{Name: c.Name, Missing: []string{noteInvestigationError + err.Error()}}
	}
	if !done {
		return Result{Name: c.Name, Missing: []string{"no findings (loop did not submit)"}}
	}
	res := Score(c.Name, got, c.Expected)
	res.finding = &got
	res.RecallFired = decision.Fired
	res.RecallShortCircuit = decision.ShortCircuited
	if miss := checkRecall(c.ExpectRecall, decision); miss != "" {
		res.Pass = false
		res.Missing = append(res.Missing, miss)
	}
	// Attribute per-run token usage: completion delta (when Model is a UsageCounter)
	// plus any embedding tokens billed during catalog reload and hybrid recall lookup.
	_, reloadEmbedTokens := reloadSink.Totals()
	if counted {
		delta := usageDelta(before, counter.Total())
		// got.Usage.InputTokens = loop + verify + query-embed; subtracting the completion
		// delta isolates query-embed tokens without double-counting model calls.
		queryEmbedTokens := max(0, got.Usage.InputTokens-delta.InputTokens)
		delta.InputTokens += reloadEmbedTokens + queryEmbedTokens
		res.Usage = delta
	} else if reloadEmbedTokens > 0 || got.Usage.InputTokens > 0 || got.Usage.OutputTokens > 0 {
		res.Usage = providers.Usage{
			InputTokens:       got.Usage.InputTokens + reloadEmbedTokens,
			OutputTokens:      got.Usage.OutputTokens,
			CachedInputTokens: got.Usage.CachedInputTokens,
		}
	}
	return res
}

// checkRecall verifies the case's expect_recall assertion against the observed
// decision. It returns "" when the expectation holds (or is unset), else a
// human-readable mismatch string appended to Missing so the failure explains itself.
func checkRecall(want string, d investigate.RecallDecision) string {
	got := "rejected"
	switch {
	case d.Fired && d.ShortCircuited:
		got = "short_circuit"
	case d.Fired && d.VerifyUnavailable:
		// Distinct from "withdrawn" below: the entry fired but the fail-closed gate
		// forced the fall-through because verify itself could not run — not because it
		// reviewed the entry and rejected it. Collapsing this into "withdrawn" is
		// exactly the ambiguity this branch exists to remove — see
		// RecallDecision.VerifyUnavailable. Without it, a flapping verify endpoint
		// would still satisfy expect_recall: withdrawn and publish a green result that
		// means something entirely different from a genuine adversarial rejection.
		got = "verify_unavailable"
	case d.Fired:
		got = "withdrawn"
	}
	switch want {
	case "":
		return ""
	case "short_circuit", "withdrawn", "rejected", "verify_unavailable":
		if got != want {
			return fmt.Sprintf("expect_recall=%s but recall %s", want, got)
		}
	case "fired":
		if !d.Fired {
			return "expect_recall=fired but recall did not fire (rejected)"
		}
	default:
		return fmt.Sprintf("unknown expect_recall value %q", want)
	}
	return ""
}

// staticTool replays a case's recorded evidence to the model, regardless of args.
type staticTool struct {
	name, output string
}

func (t staticTool) Name() string                                 { return t.name }
func (t staticTool) Description() string                          { return "Returns recorded evidence for: " + t.name }
func (t staticTool) Schema() string                               { return `{"type":"object","properties":{}}` }
func (t staticTool) Call(context.Context, string) (string, error) { return t.output, nil }

// NewStaticTool exposes the replay tool (fixed recorded output regardless of args)
// for reuse OUTSIDE the eval package — notably the `lore demo investigate` command,
// which drives the real loop against these fakes with no cluster. Additive: it does
// not change how runOne constructs its own staticTools.
func NewStaticTool(name, output string) investigate.Tool {
	return staticTool{name: name, output: output}
}

// FakeTools returns the case's recorded evidence as replay tools (one per entry in
// c.Tools), the same fakes runOne wires into the loop. Exposed additively so the demo
// command can build the identical zero-cluster tool set from a fixture.
func (c Case) FakeTools() []investigate.Tool {
	tools := make([]investigate.Tool, 0, len(c.Tools))
	for name, output := range c.Tools {
		tools = append(tools, staticTool{name: name, output: output})
	}
	return tools
}

// Symptom returns the case's incident description (the loop's seed prompt). Exposed so
// the demo can build the investigation Request from a fixture without reaching into
// unexported fields.
func (c Case) Symptom() string { return c.Prompt }

// DisplayName returns the incident title the loop is seeded with, in replay, in the
// comparison and in the demo: the case's alert_title when set, else its name. See
// Case.AlertTitle for why the distinction is load-bearing on the instant-recall path,
// and runOne for why the seed must never see the slug.
func (c Case) DisplayName() string { return cmp.Or(c.AlertTitle, c.Name) }

// AffectedWorkload returns the case's affected workload (zero when unset), so the demo
// can seed the Request.Workload exactly as runOne does.
func (c Case) AffectedWorkload() providers.Workload { return c.workload() }

// CaseAggregate is the k-of-n verdict for one case over N replay repeats.
type CaseAggregate struct {
	Name        string
	Runs        int
	PassRate    float64  // fraction of repeats whose Result.Pass is true
	Reached     bool     // PassRate >= evalMinPassRate
	Flaky       bool     // PassRate in (1-evalMinPassRate, evalMinPassRate): runs disagree
	Confidence  float64  // median confidence over repeats
	Missing     []string // union of missing keywords/entities across repeats
	OverClaimed []string // union of over-claimed distractors across repeats

	// FailedClaims are what the FAILING repeats blamed, first-seen order, deduped on
	// exact text and capped at maxFailedClaims; see Result.Claim. Exact-text dedup means
	// the cap, not the dedup, decides what a reader sees when repeats disagree in
	// wording. Empty only when EVERY repeat passed — a 4/5 case is Reached and still
	// carries its loser's claim.
	FailedClaims []string

	// Gated echoes the case's `gate:` field: true (the default) means this case votes
	// on the nightly -fail-under threshold. False marks a measurement case whose
	// failure is a finding rather than a regression — it still runs, still scores and
	// still appears in the report, but GateError skips it. See Case.Gate.
	Gated bool

	// Recall telemetry aggregated over the repeats (cases with a catalog fixture only):
	// HasRecall marks the case as recall-exercising, ExpectRecall echoes its assertion,
	// and the counters say in how many of the N repeats recall fired / short-circuited.
	HasRecall          bool
	ExpectRecall       string
	RecallFired        int
	RecallShortCircuit int

	// InputTokens / OutputTokens are the MEDIAN provider-reported spend per run for
	// this case — the basis of the published cost-per-investigation figure. Zero when
	// the model does not report usage.
	InputTokens  int
	OutputTokens int

	// GroundingMedian is the median evidence grounding ratio across repeats that
	// measured grounding (Result.GroundingTotal > 0); nil when no repeat measured it.
	GroundingMedian *float64
}

// Campaign is the aggregate of a multi-repeat replay run.
type Campaign struct {
	N          int
	Aggregates []CaseAggregate
}

// ReachedCases counts cases whose pass-rate met the k-of-n bar.
func (c Campaign) ReachedCases() int {
	n := 0
	for _, a := range c.Aggregates {
		if a.Reached {
			n++
		}
	}
	return n
}

// PassRate is the fraction of cases that reached RCA (0 for empty).
func (c Campaign) PassRate() float64 {
	if len(c.Aggregates) == 0 {
		return 0
	}
	return float64(c.ReachedCases()) / float64(len(c.Aggregates))
}

// GatedTotal counts the cases that vote on the nightly -fail-under threshold, and
// GatedReached how many of those reached RCA. They exist alongside PassRate /
// ReachedCases rather than replacing them: the published scorecard reports every case
// that RAN, gate-bearing or not, because a measurement case's number is the point of
// running it. Only the gate narrows its view. The two agree unless some case sets
// `gate: false`.
func (c Campaign) GatedTotal() int {
	n := 0
	for _, a := range c.Aggregates {
		if a.Gated {
			n++
		}
	}
	return n
}

// GatedReached counts gate-bearing cases whose pass-rate met the k-of-n bar.
func (c Campaign) GatedReached() int {
	n := 0
	for _, a := range c.Aggregates {
		if a.Gated && a.Reached {
			n++
		}
	}
	return n
}

// GatedPassRate is the fraction of gate-bearing cases that reached RCA — the number
// -fail-under is compared against. Zero gate-bearing cases returns 1: a campaign made
// entirely of measurements has nothing to regress, and reporting 0 there would fail
// every such run.
func (c Campaign) GatedPassRate() float64 {
	total := c.GatedTotal()
	if total == 0 {
		return 1
	}
	return float64(c.GatedReached()) / float64(total)
}

// FlakyNames lists cases whose repeats disagreed too much to trust.
func (c Campaign) FlakyNames() []string {
	var names []string
	for _, a := range c.Aggregates {
		if a.Flaky {
			names = append(names, a.Name)
		}
	}
	return names
}

// RunN replays every case n times and returns the aggregated campaign. It stops
// early on a cancelled context, so the campaign reports the cases it actually ran.
func (r *Runner) RunN(ctx context.Context, cases []Case, n int) Campaign {
	if n < 1 {
		n = 1
	}
	camp := Campaign{N: n}
	for _, c := range cases {
		// A campaign-wide halt (Ctrl-C, or CampaignBudget tripping its ceiling and
		// cancelling) must stop the walk. Without it the run keeps starting cases it
		// cannot pay for and records each as a broken run — the same wall-clock spent,
		// and a report that reads as a total failure rather than a truncated campaign.
		if ctx.Err() != nil {
			break
		}
		a := r.aggregateCase(ctx, c, n)
		camp.Aggregates = append(camp.Aggregates, a)
		if r.OnCaseDone != nil {
			r.OnCaseDone(len(camp.Aggregates), len(cases), a)
		}
	}
	return camp
}

func (r *Runner) aggregateCase(ctx context.Context, c Case, n int) CaseAggregate {
	results := make([]Result, 0, n)
	for i := 0; i < n; i++ {
		results = append(results, r.runOne(ctx, c))
	}
	return aggregateResults(c, results)
}

// usageDelta returns the spend between two cumulative snapshots. The counter only
// grows, so a negative result is impossible; clamping is unnecessary.
func usageDelta(before, after providers.Usage) providers.Usage {
	return providers.Usage{
		InputTokens:       after.InputTokens - before.InputTokens,
		OutputTokens:      after.OutputTokens - before.OutputTokens,
		CachedInputTokens: after.CachedInputTokens - before.CachedInputTokens,
		CacheWriteTokens:  after.CacheWriteTokens - before.CacheWriteTokens,
	}
}

// aggregateResults folds the repeats of one case into its k-of-n aggregate. Pure —
// separated from the runner so the fold (including recall counting) is unit-testable.
func aggregateResults(c Case, results []Result) CaseAggregate {
	confs := make([]float64, 0, len(results))
	ins := make([]float64, 0, len(results))
	outs := make([]float64, 0, len(results))
	var groundings []float64
	missSet := map[string]struct{}{}
	ocSet := map[string]struct{}{}
	var failedClaims []string
	passes, fired, shortCircuits := 0, 0, 0
	for _, res := range results {
		if res.Pass {
			passes++
		} else if res.Claim != "" && len(failedClaims) < maxFailedClaims && !slices.Contains(failedClaims, res.Claim) {
			// Compared on FULL text, so two answers that agree for maxClaimBytes and then
			// diverge stay two answers; capClaim runs after the loop.
			failedClaims = append(failedClaims, res.Claim)
		}
		if res.RecallFired {
			fired++
		}
		if res.RecallShortCircuit {
			shortCircuits++
		}
		confs = append(confs, res.Confidence)
		ins = append(ins, float64(res.Usage.InputTokens))
		outs = append(outs, float64(res.Usage.OutputTokens))
		if r, ok := res.GroundingRatio(); ok {
			groundings = append(groundings, r)
		}
		for _, m := range res.Missing {
			missSet[m] = struct{}{}
		}
		for _, o := range res.OverClaimed {
			ocSet[o] = struct{}{}
		}
	}
	for i, c := range failedClaims {
		failedClaims[i] = capClaim(c)
	}
	rate := float64(passes) / float64(len(results))
	var groundingMed *float64
	if len(groundings) > 0 {
		m := medianFloat(groundings)
		groundingMed = &m
	}
	return CaseAggregate{
		Name:               c.Name,
		Runs:               len(results),
		PassRate:           rate,
		Reached:            rate >= evalMinPassRate,
		Flaky:              rate > 1-evalMinPassRate && rate < evalMinPassRate,
		Confidence:         medianFloat(confs),
		Missing:            sortedSet(missSet),
		OverClaimed:        sortedSet(ocSet),
		FailedClaims:       failedClaims,
		Gated:              c.gates(),
		HasRecall:          c.hasCatalog(),
		ExpectRecall:       c.ExpectRecall,
		RecallFired:        fired,
		RecallShortCircuit: shortCircuits,
		InputTokens:        int(medianFloat(ins)),
		OutputTokens:       int(medianFloat(outs)),
		GroundingMedian:    groundingMed,
	}
}

// maxClaimBytes caps one STORED claim and maxFailedClaims how many a case keeps: the
// report is a CI artifact read by hand, and a case whose repeats all disagree is itself
// the finding.
const (
	maxClaimBytes   = 600
	maxFailedClaims = 3
)

// capClaim marks the cut, so a reader can tell "the model stopped here" from "we cut it
// here". ToValidUTF8 drops the partial rune a byte cap leaves behind; the concatenation
// copies the substring, which is what releases the full claim's backing array.
func capClaim(s string) string {
	if len(s) <= maxClaimBytes {
		return s
	}
	return strings.ToValidUTF8(s[:maxClaimBytes], "") + " […]"
}

func sortedSet(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// GateError returns a non-nil error when the campaign's GATED pass-rate is below
// failUnder (which is only enforced when failUnder > 0). The message names the
// gate-bearing cases that did not reach RCA and any flaky cases, so CI logs explain
// the failure.
//
// It reads GatedPassRate, not PassRate: a case marked `gate: false` exists to produce
// a number whose low value is a finding, and letting it fail the nightly would report
// the measurement as a regression — while also consuming the single miss the threshold
// tolerates, leaving a real regression elsewhere nowhere to surface. Such cases still
// run and still appear in the report; they only lose the vote.
func GateError(c Campaign, failUnder float64) error {
	if failUnder <= 0 || c.GatedPassRate() >= failUnder {
		return nil
	}
	var missed []string
	for _, a := range c.Aggregates {
		if a.Gated && !a.Reached {
			missed = append(missed, a.Name)
		}
	}
	msg := fmt.Sprintf("eval gate failed: pass-rate %.0f%% < threshold %.0f%% (reached %d/%d)",
		c.GatedPassRate()*100, failUnder*100, c.GatedReached(), c.GatedTotal())
	if ungated := len(c.Aggregates) - c.GatedTotal(); ungated > 0 {
		msg += fmt.Sprintf("; %d measurement-only case(s) excluded from the gate", ungated)
	}
	if len(missed) > 0 {
		msg += "; missed: " + strings.Join(missed, ", ")
	}
	if fl := c.FlakyNames(); len(fl) > 0 {
		msg += "; flaky: " + strings.Join(fl, ", ")
	}
	return errors.New(msg)
}

// JSON renders the campaign as an indented report without provenance. Kept for
// callers that have no model/usage context; the nightly eval uses
// Campaign.Report(...).JSON() so the published report carries provenance.
func (c Campaign) JSON() ([]byte, error) {
	return c.Report("", "", providers.Usage{}, nil).JSON()
}
