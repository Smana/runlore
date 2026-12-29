// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/ask"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/untrusted"
)

// verifyPrompt drives an adversarial review of an investigation's root causes —
// the defence against plausible-but-wrong findings (correlation passed off as
// causation, suggesting a revert of an unread change, ignoring a matching runbook).
const verifyPrompt = `You are a skeptical senior SRE reviewing another engineer's incident root causes.
Be adversarial: your job is to catch wrong-but-confident conclusions before they are published.

For EACH proposed root cause, judge it ONLY on the evidence given:
- reject — if it rests on correlation ("started after X") without a verified causal link, names a
  change whose diff was never read, blames a subsystem only because its tool errored, or contradicts
  the evidence. A guess does not become a root cause by being plausible.
- downgrade — plausible and partially evidenced, but not verified end-to-end (lower its confidence).
- keep — backed by concrete, causal evidence (e.g. the change was read AND matches the observed
  failure, or a logged error directly explains it).

Groundedness: each cited piece of evidence is numbered [0], [1], ... and must trace to a tool result
in the transcript excerpt below. If a root cause's evidence cannot be found in the transcript, treat
it as unverified — reject or downgrade it. Absence of a tool result is not itself proof against a
cause (the excerpt is bounded and may omit some results), so weigh it alongside the other evidence
rather than rejecting solely on a missing line. For each kept or downgraded root cause, list in
ungrounded_evidence the 0-based indices of any cited evidence items that do not trace to the tool
transcript excerpt (empty array when all cited items trace).

For each cause also answer: failure_seen (a tool result shows the failure itself), link_seen (a
tool result shows how the cause leads to it, beyond timing) and depends_on_gaps (the numbers of
the listed gaps the cause rests on, else empty).

A resource_spec line with spec.suspend: true, crossplane.io/paused: "true" or spec.replicas: 0 shows
an object that was stopped on purpose, and supports a cause that says so. An event marked [pod gone]
or [pod terminating] is about a pod that no longer runs: it does not show a failure happening now. An
object listed as a gap was not read: never take it as not paused.

Call submit_verdicts once: one verdict per root cause by index, with a calibrated confidence,
ungrounded_evidence indices, those answers and a short reason.` + "\n\n" + untrusted.SystemNotice

// recalledCausePrompt goes with a recalled finding, whose one cause is the text of a
// knowledge-base entry. Such an entry often lists the causes a symptom can have, and
// judging the list as if it were one claim lowered right answers.
const recalledCausePrompt = `This cause was recalled from a knowledge-base entry, and may list several possible causes. Do not
lower it because it lists more than one. Judge whether the tool transcript shows ONE of them now:
- it does: that one is what you judge. State it in applies, in one short sentence that names the
  object and what was seen.
- it shows none of them: downgrade, and leave applies empty.
- it contradicts them all: reject.
`

const submitVerdictsName = "submit_verdicts"

// submitVerdictsSpec is the structured-output tool for the verification pass.
func submitVerdictsSpec() providers.ToolSpec {
	return providers.ToolSpec{
		Name:        submitVerdictsName,
		Description: "Record your adversarial verdict on each proposed root cause.",
		Schema: `{"type":"object","properties":{"verdicts":{"type":"array","items":{"type":"object","properties":` +
			`{"index":{"type":"integer"},"verdict":{"type":"string","enum":["keep","downgrade","reject"]},` +
			`"confidence":{"type":"number"},"reason":{"type":"string"},` +
			`"ungrounded_evidence":{"type":"array","items":{"type":"integer"}},` +
			`"failure_seen":{"type":"boolean"},"link_seen":{"type":"boolean"},` +
			`"depends_on_gaps":{"type":"array","items":{"type":"integer"}},"applies":{"type":"string"}},` +
			`"required":["index","verdict","failure_seen","link_seen"]}}},"required":["verdicts"]}`,
	}
}

type verdict struct {
	Index              int     `json:"index"`
	Verdict            string  `json:"verdict"`
	Confidence         float64 `json:"confidence"`
	Reason             string  `json:"reason"`
	UngroundedEvidence []int   `json:"ungrounded_evidence"`
	// Raw, so that an answer of the wrong type reads as "no" and loses nothing else.
	FailureSeen   json.RawMessage `json:"failure_seen"`
	LinkSeen      json.RawMessage `json:"link_seen"`
	DependsOnGaps json.RawMessage `json:"depends_on_gaps"`
	// Applies is asked for on a recalled cause only (see recalledCausePrompt).
	Applies string `json:"applies"`
}

// reviewContext is what the loop knows that the review and its scoring need.
type reviewContext struct {
	shown []changeResult // every result of the tools that show changes, kept apart from the compacted history
	gaps  []string       // the gaps as numbered for the review; set by verifyFindings
	// afford reports whether a request of this many tokens still fits the spending
	// limits. nil means no limit.
	afford func(estimate int) bool
}

func parseVerdicts(args string) ([]verdict, error) {
	var v struct {
		Verdicts []verdict `json:"verdicts"`
	}
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		return nil, err
	}
	return v.Verdicts, nil
}

// verifyFindings runs one adversarial review pass over the investigation's root
// causes, rejecting correlation-only/unverified claims and downgrading unproven
// ones before delivery/curation. The verify completion's token usage is accumulated
// into totals (when non-nil) so the per-investigation cost includes the verify pass.
// transcript is the tool history the reviewer may treat as verified fact: the loop's
// accumulated messages on the full path, confirmRecall's current-state results on the
// recall short-circuit. A bounded, redacted excerpt of its tool results is fed to the
// reviewer so groundedness ("does this cause trace to a tool result?") can be checked
// rather than merely asserted.
//
// Passing nil is a claim, not merely an option: it says nothing here is independently
// verified, which leaves the groundedness rule with nothing to check against, so the
// reviewer can only downgrade. Reserve it for when that is actually true — handing nil
// to a path that DID gather evidence downgrades sound findings on principle, as the
// recall path once did (see confirmRecall).
//
// A call that fails or gives no usable verdict is made once more, spending limits
// permitting. After that every cause is marked Unreviewed.
//
// The second return, verified, reports whether an adversarial review actually
// happened: true when the returned investigation reflects a completed review
// (including the trivial case of no root causes to review — there is nothing an
// adversarial pass could reject), false when the review could not be completed (a
// model error, or a response with no usable verdicts) and inv is returned as given,
// its causes marked Unreviewed.
//
// Callers differ in how load-bearing that signal is, and MUST differ deliberately:
//   - The full-investigation call site (loop.go, after the ReAct loop) may ignore
//     verified and keep findings as-is on failure. There, the findings were already
//     built from independently-gathered tool evidence before verify ever ran — verify
//     is a second opinion on real evidence, not the only check, so losing a real
//     finding to a down reviewer would be the worse failure mode. Best-effort is
//     correct there.
//   - The recall short-circuit call site (tryRecall, loop.go) MUST treat
//     verified==false as a forced fall-through to a full investigation. There is no
//     independently-gathered evidence on that path — the "as-is" investigation is text
//     and confidence lifted directly from a possibly-poisoned catalog entry, and verify
//     is the ENTIRE adversarial check. Passing it through unreviewed on a model error
//     would let untrusted catalog content bypass review by the simple expedient of the
//     reviewer being unavailable.
func (li *LoopInvestigator) verifyFindings(ctx context.Context, req Request, inv providers.Investigation, transcript []providers.Message, totals *providers.UsageTotals, rc reviewContext) (result providers.Investigation, verified bool) {
	if len(inv.RootCauses) == 0 {
		return inv, true
	}
	// Route the adversarial pass to a cheaper/faster model when one is configured;
	// otherwise reuse the main investigation model. Verify always runs (the honesty
	// guarantee) — this only lowers its cost, it never disables it.
	m := li.Verifier.modelOr(li.Model)
	rc.gaps = renderGaps(gapsFrom(ctx))
	requests := 0
	afford := func(estimate int) bool { return rc.afford == nil || rc.afford(estimate) }
	question := ask.Request{
		Call:     "review",
		System:   verifyPrompt,
		Messages: []providers.Message{{Role: "user", Content: renderForReview(req, inv, transcript, rc.gaps)}},
		Tool:     submitVerdictsSpec(),
		Metrics:  li.Metrics,
		// Count every review completion toward the per-investigation token/cost total,
		// failed ones included: a reviewer that reported its prompt cost and then died
		// mid-stream billed for those tokens all the same (see
		// CompletionResponse.CostOnly).
		Each: func(x ask.Exchange) {
			requests++
			if totals != nil {
				addUsage(totals, x.Response.Usage)
			}
		},
		// The second ask and the retry below share one limit of two requests.
		Again: func(estimate int) bool { return requests < 2 && afford(estimate) },
	}
	for {
		verds := li.askReviewer(ctx, m, question, req, len(inv.RootCauses))
		if verds != nil {
			return applyVerdicts(li, req, inv, verds, transcriptExcerpt(transcript) != "", rc), true
		}
		first := ask.First(question)
		if requests >= 2 || ctx.Err() != nil ||
			!afford(estimateTokens(first.System, first.Messages, first.Tools)) {
			break
		}
	}
	causes := slices.Clone(inv.RootCauses)
	for i := range causes {
		causes[i].Unreviewed = true
	}
	inv.RootCauses = causes
	return inv, false
}

// askReviewer asks for one review. It returns nil when the request failed or gave no
// verdict on any actual cause.
func (li *LoopInvestigator) askReviewer(ctx context.Context, m providers.ModelProvider, question ask.Request,
	req Request, causes int) []verdict {
	answer, err := ask.Ask(ctx, m, question)
	if err != nil && !errors.Is(err, ask.ErrNoAnswer) {
		li.Log.Warn("verify pass failed; keeping findings as-is", "title", req.Title, "err", err)
		return nil
	}
	verds, _ := parseVerdicts(answer.Args) // no answer parses to none
	if len(verds) == 0 {
		// The model responded but produced no verdict for the reviewer to apply (no
		// answer, or one with garbled or empty verdicts) — no review actually happened,
		// the same practical outcome as an error. Logged distinctly so this degenerate
		// case is not silently indistinguishable from a genuine approval.
		li.Log.Warn("verify pass returned no usable verdicts; keeping findings as-is", "title", req.Title, "err", err)
		return nil
	}
	// Non-empty is not the same as "a review happened": a response whose indices all
	// fall outside [0, causes) — {"verdicts":[{"index":7,"verdict":"reject"}]} against a
	// one-cause investigation — reviewed NOTHING. On the recall path that would let
	// catalog text short-circuit an incident stamped `Verified: true`.
	//
	// Most likely with a weak model on a local server, which is when a fail-closed gate
	// matters most.
	for _, v := range verds {
		if v.Index >= 0 && v.Index < causes {
			return verds
		}
	}
	li.Log.Warn("verify pass returned verdicts that reference no actual root cause; treating as unreviewed",
		"title", req.Title, "verdicts", len(verds), "root_causes", causes)
	return nil
}

// applyVerdicts rewrites the investigation per the review: rejected root causes
// move to RuledOut and downgraded ones get a lower confidence. The verify pass
// is the honesty guarantee (docs/design.md:203) — it may only keep confidence
// equal or LOWER it, never raise. So a verdict's confidence is applied as a
// monotonic floor (min with the score the hypothesis entered with), both
// per-hypothesis and for the recomputed overall confidence.
//
// Each judged cause is also scored by the rules (see Facts), except on a recalled
// finding, whose confidence the recall pipeline computes. RulesConfidence says which of
// the two scores is delivered. A cause the review did not mention cannot lead while a
// judged one exists.
func applyVerdicts(li *LoopInvestigator, req Request, inv providers.Investigation, verds []verdict, hasTranscript bool, ctx reviewContext) providers.Investigation {
	byIndex := map[int]verdict{}
	for _, v := range verds {
		byIndex[v.Index] = v
	}
	// Capture the pre-verify overall so the recompute below can only lower it.
	preVerifyOverall := inv.Confidence
	kept := make([]providers.Hypothesis, 0, len(inv.RootCauses))
	from := make([]int, 0, len(inv.RootCauses)) // from[k] is the index kept[k] entered with
	for i, rc := range inv.RootCauses {
		before, entered := len(kept), rc.Confidence
		v, ok := byIndex[i]
		// Normalize before comparing. The switch below has no fall-through for an
		// unrecognized verdict, so "KEEP", "approve" or a stray space used to match
		// no case at all and DROP the root cause silently — on the full-investigation
		// path that discards a real, evidenced finding and forces the verdict to
		// inconclusive, with nothing logged to say why.
		verd := strings.ToLower(strings.TrimSpace(v.Verdict))
		rc.Unreviewed = !ok
		if ok && !inv.Recalled {
			scoreCause(&rc, v, hasTranscript, ctx)
		}
		switch {
		case !ok || verd == "keep":
			// A keep carrying a confidence may only lower the score, never raise
			// it; a keep with no/zero confidence leaves the original untouched.
			if ok && clamp01(v.Confidence) > 0 {
				rc.Confidence = min(rc.Confidence, clamp01(v.Confidence))
			}
			if ok && hasTranscript && len(rc.Evidence) > 0 {
				rc.Grounding = buildGrounding(v.UngroundedEvidence, len(rc.Evidence))
			}
			kept = append(kept, rc)
		case verd == "downgrade":
			if clamp01(v.Confidence) > 0 {
				rc.Confidence = min(rc.Confidence, clamp01(v.Confidence))
			} else {
				rc.Confidence /= 2
			}
			if hasTranscript && len(rc.Evidence) > 0 {
				rc.Grounding = buildGrounding(v.UngroundedEvidence, len(rc.Evidence))
			}
			kept = append(kept, rc)
		case verd == "reject":
			// A rejected hypothesis is honesty about what was disproven, not an open
			// question for a human — it belongs in RuledOut (with the disproving
			// reason), not Unresolved.
			inv.RuledOut = append(inv.RuledOut, fmt.Sprintf("%s — %s", rc.Summary, v.Reason))
			li.Log.Info("verify: rejected root cause", "title", req.Title, "summary", rc.Summary, "reason", v.Reason)
		default:
			// An unrecognized verdict is a reviewer malfunction, not a judgement about
			// the finding. Keep the cause — silently deleting evidence because the
			// reviewer said something unparseable is the worst available answer — and
			// log loudly enough that the malfunction is visible.
			li.Log.Warn("verify: unrecognized verdict; keeping the root cause unchanged",
				"title", req.Title, "verdict", v.Verdict, "summary", rc.Summary)
			kept = append(kept, rc)
		}
		if len(kept) > before {
			from = append(from, i)
			k := &kept[len(kept)-1]
			if inv.Recalled && hasTranscript {
				k.Applies = strings.TrimSpace(v.Applies)
			}
			if k.Confidence < entered {
				reason := strings.TrimSpace(v.Reason)
				if verd == "downgrade" { // a keep's reason says why the cause is right
					k.LoweredFrom, k.ReviewReason = entered, reason
				}
				li.Log.Info("verify: lowered confidence", "title", req.Title, "verdict", verd,
					"from", entered, "to", k.Confidence, "reason", redact.Secrets(reason))
			}
		}
	}
	rules := li.RulesConfidence && !inv.Recalled
	kept, inv.Actions = sortByScore(kept, from, inv.Actions, len(inv.RootCauses), rules)
	inv.RootCauses = kept
	inv.SelfHealed = transientCause(kept) // the top cause may be the one the review dropped
	if len(kept) == 0 && inv.Verdict != "" {
		// Everything the model concluded was refuted by the adversarial pass — an
		// actionable verdict would be a confident claim with no surviving support.
		inv.Verdict = providers.VerdictInconclusive
	}
	// A cause nobody judged adds nothing to the score while a judged one survived.
	reviewedTop := len(kept) > 0 && !kept[0].Unreviewed
	var modelMax, ruleMax float64
	var tracedSum, totalSum int
	for _, rc := range kept {
		if !reviewedTop || !rc.Unreviewed {
			modelMax = max(modelMax, rc.Confidence)
		}
		if !rc.Unreviewed {
			ruleMax = max(ruleMax, rc.RuleConfidence)
		}
		if rc.Grounding != nil {
			tracedSum += rc.Grounding.Traced
			totalSum += rc.Grounding.Total
		}
	}
	if totalSum > 0 {
		inv.Grounding = &providers.EvidenceGrounding{Traced: tracedSum, Total: totalSum}
	} else {
		inv.Grounding = nil
	}
	// Never raise the model's overall above what it was before the review.
	inv.ModelConfidence = min(preVerifyOverall, modelMax)
	inv.Confidence = inv.ModelConfidence
	inv.Reviewed = true
	inv.Verified = reviewedTop
	switch {
	case inv.Recalled:
		inv.ActionConfidence = inv.Confidence
	case len(kept) > 0 && !reviewedTop:
		inv.ActionConfidence = 0 // nothing runs on a finding that says "not reviewed"
	default:
		// The lower of the two, so the rules can never make RunLore act where the
		// model's score would not.
		inv.ActionConfidence = min(inv.ModelConfidence, ruleMax)
	}
	if rules && reviewedTop {
		for i := range kept {
			if !kept[i].Unreviewed {
				kept[i].Confidence = kept[i].RuleConfidence
			}
		}
		inv.Confidence = ruleMax
		inv.ConfidenceFacts = kept[0].Facts
	}
	return inv
}

// scoreCause records what the rules make of one judged cause. Code establishes what was
// cited, whether the blamed change's diff was read and that something was read at all;
// the rest is the reviewer's answers.
func scoreCause(rc *providers.Hypothesis, v verdict, hasTranscript bool, ctx reviewContext) {
	depends := gapNumbers(v.DependsOnGaps, len(ctx.gaps))
	ref := strings.TrimSpace(rc.ChangeRef)
	f := Facts{
		FailureSeen:  hasTranscript && yes(v.FailureSeen),
		LinkSeen:     hasTranscript && yes(v.LinkSeen),
		Cited:        len(rc.Evidence),
		BlamesChange: blamesChange(ref),
		ChangeRead:   changeRead(ref, ctx.shown),
		DependsOnGap: len(depends) > 0,
	}
	if hasTranscript {
		f.Traced = buildGrounding(v.UngroundedEvidence, f.Cited).Traced
	}
	rc.RuleConfidence, rc.Facts = f.Score(), f.String()
	rc.Gaps = nil
	for _, i := range depends {
		rc.Gaps = append(rc.Gaps, ctx.gaps[i])
	}
}

// sortByScore orders the surviving causes, judged ones first and then by the delivered
// score (the rules' when rules is set, the model's breaking ties), and carries the actions with them:
// kept[k] was cause from[k] of total. An action of a rejected cause is dropped — a
// remediation motivated by a rejected hypothesis must not survive the review (the exact
// failure the verify pass exists to prevent) — and so is one that names no cause, once any
// cause was rejected.
func sortByScore(kept []providers.Hypothesis, from []int, actions []providers.Action, total int, rules bool) ([]providers.Hypothesis, []providers.Action) {
	order := make([]int, len(kept))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		x, y := kept[a], kept[b]
		if x.Unreviewed != y.Unreviewed {
			if x.Unreviewed {
				return 1
			}
			return -1
		}
		if rules {
			if c := cmp.Compare(y.RuleConfidence, x.RuleConfidence); c != 0 {
				return c
			}
		}
		return cmp.Compare(y.Confidence, x.Confidence)
	})
	sorted := make([]providers.Hypothesis, len(kept))
	moved := map[int]int{} // index before the review -> index after it
	for i, k := range order {
		sorted[i] = kept[k]
		moved[from[k]] = i
	}
	rejected := len(kept) < total
	var out []providers.Action
	for _, a := range actions {
		cause := a.Cause
		// A revert with no commit of its own takes its cause's (resolveRevertTargets).
		// Unnumbered, that cause is the model's first, not whichever leads after the sort.
		if cause == nil && !rejected && a.Op == "revert_pr" && a.ChangeRef == "" && total > 0 {
			cause = new(int)
		}
		if cause == nil {
			if !rejected {
				out = append(out, a)
			}
			continue
		}
		if i, ok := moved[*cause]; ok {
			a.Cause = &i
			out = append(out, a)
		}
	}
	return sorted, out
}

// buildGrounding constructs a server-validated EvidenceGrounding from the
// reviewer's reported ungrounded indices, clamping to [0, total) and
// deduplicating/sorting so hallucinated indices can never push Traced negative.
func buildGrounding(raw []int, total int) *providers.EvidenceGrounding {
	ungrounded := clampUngrounded(raw, total)
	return &providers.EvidenceGrounding{
		Traced:            total - len(ungrounded),
		Total:             total,
		UngroundedIndices: ungrounded,
	}
}

// clampUngrounded filters raw to valid indices in [0, total), sorts, and
// deduplicates them. Returns nil when no valid ungrounded indices remain.
func clampUngrounded(raw []int, total int) []int {
	if len(raw) == 0 || total <= 0 {
		return nil
	}
	valid := make([]int, 0, len(raw))
	for _, idx := range raw {
		if idx >= 0 && idx < total {
			valid = append(valid, idx)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	slices.Sort(valid)
	return slices.Compact(valid)
}

// renderForReview presents the incident + ranked root causes (with their evidence)
// for the adversarial reviewer to judge, followed by a bounded, redacted excerpt of
// the tool transcript so groundedness can be verified against the actual tool output.
func renderForReview(req Request, inv providers.Investigation, transcript []providers.Message, gaps []string) string {
	var b strings.Builder
	incident := fmt.Sprintf("Incident: %s. Workload: %s/%s. Reason: %s.",
		req.Title, req.Workload.Namespace, req.Workload.Name, req.Reason)
	fmt.Fprintf(&b, "%s\n\n", untrusted.Wrap("incident", incident))
	if inv.Recalled {
		b.WriteString(recalledCausePrompt + "\n")
	}
	b.WriteString("Proposed root causes to review:\n")
	var causes strings.Builder
	for i, rc := range inv.RootCauses {
		fmt.Fprintf(&causes, "[%d] (confidence %.2f) %s\n", i, rc.Confidence, rc.Summary)
		if rc.ChangeRef != "" {
			fmt.Fprintf(&causes, "    change_ref: %s\n", rc.ChangeRef)
		}
		for j, e := range rc.Evidence {
			fmt.Fprintf(&causes, "    [%d] %s\n", j, e)
		}
	}
	b.WriteString(untrusted.Wrap("proposed_findings", strings.TrimSuffix(causes.String(), "\n")))
	b.WriteByte('\n')
	if len(gaps) > 0 {
		var list strings.Builder
		for i, g := range gaps {
			fmt.Fprintf(&list, "[%d] %s\n", i, g)
		}
		fmt.Fprintf(&b, "\nGaps (what could not be read):\n%s\n",
			untrusted.Wrap("gaps", strings.TrimSuffix(list.String(), "\n")))
	}
	if ex := transcriptExcerpt(transcript); ex != "" {
		fmt.Fprintf(&b, "\nTool transcript excerpt (every tool result in order, long ones cut in the middle — "+
			"check each cited evidence against it):\n%s", untrusted.Wrap("tool_transcript", ex))
	}
	return b.String()
}

// MaxTranscriptExcerptBytes hard-caps the tool-transcript excerpt fed into the verify pass,
// and into the eval judge, so that the judge sees what the review saw.
// The reviewer lists each cited item it cannot trace and marks the cause down for it, so this
// must hold the evidence of a whole investigation: at 4000 it held the last two or three
// results, and correct findings came back with most of their evidence untraced. About 16k
// tokens, well under what the loop itself sends in one request.
const MaxTranscriptExcerptBytes = 64_000

// excerptCut marks where the middle of a long tool result was left out.
const excerptCut = "\n… [cut] …\n"

// transcriptExcerpt builds a bounded excerpt of the tool results in a loop's message
// history, for grounding the verify pass. Every result is in it, in order, behind the name of
// its tool: short ones whole, long ones cut in the middle to an equal share of
// MaxTranscriptExcerptBytes. Tool output is ALREADY redacted when it enters history (loop.go's
// egress boundary); redact.Secrets is re-applied here, before the cut can split a secret, as
// idempotent defense in depth. Returns "" when there are no tool results — a loop that
// concluded without calling a tool, or a recall whose confirm step gathered nothing (a
// confirmed recall DOES carry results; see confirmRecall).
func transcriptExcerpt(transcript []providers.Message) string {
	// Collect tool-result contents with a short call-name label (from the assistant
	// turn that requested them) so the reviewer can tell which tool produced what.
	names := map[string]string{} // ToolCallID -> tool name
	for _, m := range transcript {
		for _, tc := range m.ToolCalls {
			names[tc.ID] = tc.Name
		}
	}
	var blocks []string
	var sizes []int
	for _, m := range transcript {
		if m.Role != "tool" {
			continue
		}
		raw := untrusted.Unwrap(m.Content)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		block := fmt.Sprintf("[%s] %s", cmp.Or(names[m.ToolCallID], "tool"), redact.Secrets(raw))
		blocks, sizes = append(blocks, block), append(sizes, len(block)+1) // +1 for the join newline
	}
	share := excerptShare(sizes, MaxTranscriptExcerptBytes) - 1
	for i, b := range blocks {
		if len(b) > share {
			blocks[i] = cutMiddle(b, share)
		}
	}
	return strings.Join(blocks, "\n")
}

// excerptShare returns the most bytes one result may take for all of them to fit the budget:
// what short results leave unused goes to the long ones.
func excerptShare(sizes []int, budget int) int {
	sizes = slices.Sorted(slices.Values(sizes))
	for i, n := range sizes {
		if left := len(sizes) - i; n*left > budget {
			return budget / left
		}
		budget -= n
	}
	if len(sizes) == 0 {
		return 0
	}
	return sizes[len(sizes)-1]
}

// cutMiddle shortens s to at most n bytes, keeping its start and its end: a listing leads with
// what matters, a log ends with it.
func cutMiddle(s string, n int) string {
	keep := n - len(excerptCut)
	if keep <= 0 {
		return strings.ToValidUTF8(s[:max(n, 0)], "")
	}
	return strings.ToValidUTF8(s[:keep-keep/2], "") + excerptCut + strings.ToValidUTF8(s[len(s)-keep/2:], "")
}
