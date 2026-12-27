// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"math"

	"github.com/Smana/runlore/internal/providers"
)

// Spend-ceiling reasons. Every ceiling feeds the SAME two-rung ladder (ask for
// submit_findings, once more if needed, then hard-kill with result="budget_exceeded"), so
// the reason is what tells an operator WHICH ceiling stopped a run — on the metric
// label, the log line and the delivered unresolved entry.
//
// The set is deliberately closed at these three, and stays closed as new spend is
// brought under the ceilings. A reason names the KNOB TO RAISE, not the call site that
// happened to cross it: hybrid-recall query embeddings and the tokens of a completion
// that failed mid-flight are both counted into the running total now (see
// aggregateUsage), and an overrun driven by either is still answered by raising
// max_tokens_per_investigation — so both report tokens_total. An "embed" or
// "failed_call" reason would split one ceiling across several metric series and point
// an operator at knobs that do not exist.
//
// Nor is there a third STAGE. The recall reranker's pre-call check (Recall.affordRerank)
// declines to spend but does not stop the run — the loop's own ladder stops it one step
// later, with these same two rungs. Recording a rung there as well would report one
// stop twice; a declined rerank is a recall REJECTION (rerank_over_budget), which is
// where an operator already looks to learn why a rerank did not happen.
const (
	// budgetReasonRequestTokens: the next request on its own would exceed
	// requestBudget(MaxTokensPerInvestigation) — a quarter of the run's budget.
	// Caught before it is sent.
	budgetReasonRequestTokens = "tokens_request"
	// budgetReasonTotalTokens: the tokens this investigation has ALREADY spent
	// (provider-reported, loop + verify) exceed MaxTokensPerInvestigation.
	budgetReasonTotalTokens = "tokens_total"
	// budgetReasonCost: the estimated USD this investigation has already spent
	// exceeds MaxCostPerInvestigation.
	budgetReasonCost = "cost"
)

// Ladder rungs, used as the `stage` label on the budget-trip metric: a ceiling is
// tripped twice before a run dies, and the two are operationally different — a
// nudge still delivers real findings, a kill delivers an unresolved stub.
const (
	budgetStageNudge = "nudge"
	budgetStageKill  = "kill"
)

// spentTokens is the running per-investigation token total a ceiling is compared
// against: provider-reported input (which INCLUDES cached — see providers.Usage)
// plus output, summed over every model call the investigation has made so far.
// Same arithmetic as the recall_tokens_spent_total counter, so "tokens spent"
// means one thing across RunLore.
func spentTokens(t providers.UsageTotals) int { return t.InputTokens + t.OutputTokens }

// budgetKillResult synthesises an unresolved investigation for use when a spend
// ceiling's hard-kill fires (nudge fired, model did not submit findings in time).
// reason names the ceiling so the delivered finding says which limit was hit — an
// operator reading only the notification should not have to correlate a log line
// to know whether to raise tokens or dollars.
func budgetKillResult(req Request, reason string) providers.Investigation {
	which := "per-request token budget (a quarter of investigation.max_tokens_per_investigation)"
	switch reason {
	case budgetReasonTotalTokens:
		which = "cumulative token budget (investigation.max_tokens_per_investigation)"
	case budgetReasonCost:
		which = "estimated cost ceiling (investigation.max_cost_per_investigation)"
	}
	return providers.Investigation{
		Title:       req.Title,
		Resource:    req.Workload,
		Fingerprint: req.Fingerprint,
		Verdict:     providers.VerdictInconclusive,
		Unresolved: []string{
			"investigation stopped: " + which + " exceeded after nudge (model did not submit findings in time)",
		},
	}
}

// timeoutResult synthesises an unresolved investigation for use when the
// per-investigation deadline (LoopInvestigator.Timeout) fires before the loop
// submitted findings — so a hung git clone/diff or a slow model is reported, not
// silently retried into the same hang.
func timeoutResult(req Request) providers.Investigation {
	return providers.Investigation{
		Title:       req.Title,
		Resource:    req.Workload,
		Fingerprint: req.Fingerprint,
		Verdict:     providers.VerdictInconclusive,
		Unresolved: []string{
			"investigation stopped: per-investigation deadline exceeded before findings were submitted (e.g. a hung git clone/diff or a slow model)",
		},
	}
}

// refusalResult synthesises an unresolved investigation for when the model declines
// the turn — a provider safety/refusal stop reason (CompletionResponse.Refused()).
// The incident is reported as unresolved (no guessed root cause) rather than retried
// into the same refusal or misread as an empty prose turn.
func refusalResult(req Request) providers.Investigation {
	return providers.Investigation{
		Title:       req.Title,
		Resource:    req.Workload,
		Fingerprint: req.Fingerprint,
		Verdict:     providers.VerdictInconclusive,
		Unresolved: []string{
			"investigation stopped: the model declined to respond (safety-filtered or refused); no root cause was produced",
		},
	}
}

// estimateTokens is providers.EstimateTokens — the ~4 chars/token heuristic over
// everything re-sent each step (system prompt, full tool schemas, message history
// including the assistant tool-call JSON) — under this package's own name, which
// the loop, compaction and their tests all read in terms of. It moved to
// internal/providers when internal/thread needed the same measurement for its
// chat budget; a second copy of a token heuristic would only drift from this one.
//
// This estimate drives the PRE-request budget guard, so by itself it cannot use
// provider-reported usage (which only exists post-response, on
// CompletionResponse.Usage) — that is tokenCalibration's job: it scales this
// heuristic by the actual/heuristic ratio observed on the previous completion.
// Uncalibrated, it remains an under-estimate of the true wire size (it ignores
// JSON envelope/role overhead) but the right order of magnitude, which is what
// the hard-kill needs.
func estimateTokens(system string, msgs []providers.Message, tools []providers.ToolSpec) int {
	return providers.EstimateTokens(system, msgs, tools)
}

// tokenCalibration anchors the chars/4 pre-request heuristic to reality: after
// each completion whose provider reported usage, it records the ratio between the
// actual prompt size (Usage.InputTokens, which includes cached tokens) and the
// heuristic estimate computed for that same request, then scales subsequent
// estimates by it. A ratio survives compaction and append-only growth alike
// because it captures the heuristic's systematic bias (tokenizer density, JSON
// envelope/role overhead), not an absolute context size. The zero value is
// uncalibrated: estimates fall back to the pure heuristic, so providers that
// never report usage behave exactly as before.
type tokenCalibration struct {
	// ratio is actual InputTokens ÷ heuristic estimate from the most recent
	// completion that reported usage; 0 means uncalibrated. Floored at 1 on
	// observe, so the anchored estimate is never below the raw heuristic and the
	// budget guard can only fire EARLIER than uncalibrated, never later.
	ratio float64
}

// observe records the actual/heuristic ratio for a completed request: heuristic
// is estimateTokens computed for the request as sent, usage is the provider's
// report for it. Zero usage (provider didn't report) or a non-positive heuristic
// leaves the calibration unchanged.
func (c *tokenCalibration) observe(heuristic int, usage providers.Usage) {
	if heuristic <= 0 || usage.InputTokens <= 0 {
		return
	}
	r := float64(usage.InputTokens) / float64(heuristic)
	if r < 1 {
		r = 1 // safety floor: never estimate below the raw heuristic
	}
	c.ratio = r
}

// estimate returns the usage-anchored request-size estimate: estimateTokens
// scaled (rounded up) by the last observed actual/heuristic ratio. Uncalibrated,
// it is exactly the raw heuristic.
func (c *tokenCalibration) estimate(system string, msgs []providers.Message, tools []providers.ToolSpec) int {
	est := estimateTokens(system, msgs, tools)
	if c.ratio > 1 {
		est = int(math.Ceil(float64(est) * c.ratio))
	}
	return est
}

// heuristicTarget converts a token target expressed in anchored (real) tokens
// into the raw-heuristic space that compactHistory measures in, so a calibrated
// loop compacts down to a real target rather than an under-counted one.
// Uncalibrated, the target passes through unchanged.
func (c *tokenCalibration) heuristicTarget(target int) int {
	if c.ratio > 1 {
		return int(float64(target) / c.ratio)
	}
	return target
}

// overBudget reports whether est exceeds budget. budget <= 0 means unlimited.
func overBudget(est, budget int) bool { return budget > 0 && est > budget }

// requestBudgetFraction is the share of an investigation's whole token budget that
// ONE request may take: a ceiling has to fund at least four full-size requests to be
// a run budget at all.
//
// The two quantities need separate thresholds because they are separate failures with
// separate fixes. "This run has spent too much in total" is answered by raising
// max_tokens_per_investigation; "this single request is too big" is answered by
// shrinking a request — max_tool_output_bytes, compaction — and raising the run budget
// does not help. Comparing one request against the whole run's budget states that a
// single request may consume the entire investigation, which bounds nothing, and drags
// mid-loop compaction down with it: compaction triggers at 0.7x whatever bounds one
// request, so pointed at the cumulative number its trigger sits at 0.7x a figure the
// run's ACCUMULATED spend reaches first. On a monotonically growing transcript
// sum(est_i) crosses the ceiling long before any single est_i reaches 0.7 of it, so
// the ladder always fires first and compaction is unreachable at every configuration.
//
// A quarter, rather than an operator-facing knob: this is a structural relationship
// between two quantities, not a preference. It also derives, rather than duplicates,
// the bound the per-request check has always used — at the shipped default it is 100
// 000 tokens with compaction at 70 000, exactly the pair in force before the ceiling
// became cumulative, so this changes what one request may cost for nobody. The fraction
// is small enough that a growing transcript reaches the compaction trigger with the run
// budget still largely unspent: measured at the shipped max_tool_output_bytes,
// compaction fires on the sixth request with 186 758 of 400 000 tokens spent (the
// figure TestCompactionFiresBeforeTheCumulativeCeiling drives, and asserts is under the
// ceiling).
const requestBudgetFraction = 0.25

// requestBudget converts an investigation's cumulative token budget into the ceiling
// on ONE request. cumulative <= 0 (unlimited) passes straight through, so an operator
// who opted out with -1 is not handed a derived bound they never asked for.
func requestBudget(cumulative int) int {
	if cumulative <= 0 {
		return 0
	}
	return int(float64(cumulative) * requestBudgetFraction)
}

// overCostBudget reports whether an investigation's accumulated estimated spend
// exceeds ceiling, in USD. ceiling <= 0 means no cost ceiling.
//
// The Priced guard states the contract rather than relying on a coincidence:
// CostUSD is 0 both for "this run has cost nothing yet" and for "no model.pricing
// is configured, so no cost was ever computed", and only the first is a figure that
// may be compared. aggregateUsage happens to leave the unpriced case at 0 today, so
// the guard changes no outcome — but a comparison that reads CostUSD without asking
// whether it means anything is the shape of the bug where an unpriced deployment
// believes a ceiling is in force.
func overCostBudget(spent providers.UsageTotals, ceiling float64) bool {
	return ceiling > 0 && spent.Priced && spent.CostUSD > ceiling
}

// findingsAsk closes every message that asks for the findings. Nothing forces the
// tool, so it also says what else counts as an answer.
const findingsAsk = "Call submit_findings once, or reply with only the same JSON object. No other tool will run."

// budgetNudge is the single-use message injected once when a spend ceiling is
// crossed, prompting the model to wrap up now.
const budgetNudge = "⚠️ token budget reached — submit your best current hypotheses and the evidence gathered so far now. " + findingsAsk

// findingsReminder is the one repeat of the question, after a reply without findings.
const findingsReminder = "No findings were received. " + findingsAsk

// proseNudge answers a reply in prose while the investigation is still open.
const proseNudge = "Record your conclusion now by calling the submit_findings tool (ranked root_causes with evidence, plus anything unresolved), or reply with only the same JSON object. Do not answer in prose."

// finalStepNudge is injected on the loop's LAST step (only one request remaining)
// when the token-budget path has not already asked, so a non-converging model records a
// degraded verdict on its final turn instead of exhausting the step budget in
// silence (mitigates issue #234's blast radius).
const finalStepNudge = "This is your FINAL step — you have no tool calls remaining. Record your conclusion NOW: give your best current hypothesis with an honest (low, if unverified) confidence, or explicitly mark the incident unresolved. " + findingsAsk
