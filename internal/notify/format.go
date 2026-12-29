// SPDX-License-Identifier: Apache-2.0

// Package notify delivers completed investigations to chat (Slack, Matrix).
package notify

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/provenance"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/thread"
)

// curateErrorRunes caps the rendered curate-failure reason. It is a DIAGNOSTIC pointer,
// not the payload: the full error is in the logs and the failure is counted by
// runlore_curations_total{result="error"}, so the card only needs enough to tell an
// operator which class of failure it was (auth, rate limit, validation). Deliberately
// well under Slack's 3000-char section limit, because this line shares that budget with
// the entire finding it is appended to.
//
// 300 and not the ~120 a "which class was it" pointer sounds like it needs, because
// truncate cuts the HEAD: a wrapped Go error puts the diagnosis LAST
// ("open PR: github GET /repos/o/r/git/ref/heads/main: status 403: Resource not
// accessible by integration" is already 118 runes with a two-character owner/repo), so a
// 120-rune cap would reliably keep the call site and drop the status and the message —
// the only two things an operator can act on. The soft-wrap forgery a tighter cap would
// have addressed is closed by the inline code span instead (see curateFailureReason).
const curateErrorRunes = 300

// curateFailureReason renders inv.CurateError into the one form every surface prints,
// or "" when there is nothing to report. Both call sites go through it so the Slack
// card and Format cannot drift into telling a human two different things — the drift
// that made the first version of this fix miss the Slack card entirely, which is the
// exact surface #506 reports.
//
// redact → strip backticks → flatten → cap. The first three are thread.SafeErrorText,
// which is where that pipeline now lives; see its doc comment for what each one answers
// and why the order is not free. The cap stays HERE because the two surfaces that
// publish a forge error bound it in different units for different reasons: this counts
// runes against a Slack section limit, and internal/thread counts bytes against a chat
// message budget it shares with a note quote.
//
// It calls that helper rather than keeping this pipeline local, and the reason is the
// drift this comment used to document from the wrong side. The paragraph below argued
// that publishing a forge error was already precedented because "internal/thread already
// posts err.Error() from the same forge client into the same room, uncapped and
// unredacted" — which was true, and was a defect there rather than a licence here. Both
// surfaces now go through one function, so the next measure added to either reaches
// both.
//
// The inline code span the callers add is the fourth measure, and it is what flattening
// alone does not buy: a reason this long soft-wraps in every client, and a continuation
// line starts at the left margin with no quote bar (unlike thread.QuoteUntrusted, whose
// "> " prefix survives wrapping). A padded body could otherwise put a forged
// "📚 Knowledge base: https://evil…" at the start of a visual line. Inside a code span it
// is <code> on Matrix and monospaced-with-a-background on Slack — visibly not RunLore's
// own voice — and it degrades to literal backticks on the CLI, a surface with one reader
// who ran the command themselves.
//
// The forge's own words are kept rather than classified into "auth / rate limit /
// validation" deliberately. Classifying would need a parser over forge error strings —
// a second, narrower copy of a vocabulary this package does not own, the same drift the
// paragraph above exists to avoid — and it would drop "Resource not accessible by
// integration", the half that told the operator the fix was a GitHub App permission and
// not a broken token. If server-supplied topology (internal DNS, RFC1918, a GHE proxy
// banner) is judged too much for a chat room, that is a property of every forge error
// RunLore publishes anywhere and belongs in redact as a topology filter at the single
// egress chokepoint — not as a special case on this one line.
func curateFailureReason(inv providers.Investigation) string {
	if inv.CurateError == "" {
		return ""
	}
	return truncate(thread.SafeErrorText(inv.CurateError), curateErrorRunes)
}

// maxUncheckedShown caps the "not checked:" lines a finding shows: a run against a
// broken backend can collect one per query, and the model's own gaps follow them.
const maxUncheckedShown = 5

// dataGapLines is the "Data gaps" list of a finding: what RunLore could not check,
// capped, then the gaps the model wrote. Lines are raw; each surface escapes them.
func dataGapLines(inv providers.Investigation) []string {
	var lines []string
	for i, u := range inv.Unchecked {
		if i == maxUncheckedShown {
			lines = append(lines, fmt.Sprintf("and %d more", len(inv.Unchecked)-i))
			break
		}
		lines = append(lines, "not checked: "+u)
	}
	return append(lines, inv.DataGaps...)
}

// inconclusiveAccountHeader labels the account an `inconclusive` verdict owes its
// reader when the card has no Why to be the answer instead: what stopped the
// investigation. It reuses the verdict's own ❓ deliberately — the reader is being
// told what that badge MEANS on this card, not shown a second, unrelated section.
const inconclusiveAccountHeader = "*❓ Why this is inconclusive*"

// unaccountedInconclusiveNotice is what a card says in place of that account when
// the payload supplies none — providers.Investigation.UnaccountedInconclusive.
//
// It exists because the alternative shipped live on 2026-08-18: a card whose entire
// body was "❓ Inconclusive — <a definite conclusion about self-healed node churn>"
// and "⚪ confidence not stated". No Why, no evidence, no next steps, and nothing in
// the thread either, because there was nothing to put there. The verdict says "I
// could not determine the cause"; the title states a cause. A reader has no way to
// tell which half to believe, and the honest answer — neither — was the one thing
// the card did not say.
//
// So it says it. Not a guess at what the model meant, and not a suppression of the
// title (the conclusion may well be right; the sibling KubeNodeUnreachable
// investigation reached the same one at 75% with full evidence): a plain statement
// that nothing on this card backs it, which is exactly what makes an incomplete run
// distinguishable from a finding.
//
// It says "this RUN produced", not "this card carries", and the difference is
// load-bearing: the card may well carry an answer this run did not reach. A
// recurring incident stamps Prior (block 3, "Seen before ×N" with the merged
// entry's cause and human-reviewed resolution) and a kb_search hit stamps
// MatchedKnowledge (block 4) regardless of what the fresh run concluded, so a bare
// `inconclusive` on a recurrence renders a prior cause three blocks above this
// notice. Claiming the card carries nothing would tell the on-call to disregard an
// answer that is on screen. The claim scoped to the run is true in every case.
const unaccountedInconclusiveNotice = "⚠️ *No account given* — the investigation reported no cause, " +
	"no open question and no data gap, so this run produced neither an answer nor a reason it could not " +
	"reach one. Treat it as an incomplete run, not a finding."

// inconclusiveAccount returns the lead line and the bullets a card renders to
// account for an `inconclusive` verdict, or ("", nil) when it owes none.
//
// `lead` is the section's FIRST LINE, and it has two shapes: normally the header
// the bullets sit under, but on the unaccounted arm the standalone notice, with no
// bullets to follow it. Callers must render lead first and the bullets (possibly
// none) under it — which is what makes the two arms one code path.
//
// It owes one exactly when the verdict is inconclusive AND no root cause will
// render: with a cause on the card the reader has the answer whatever the label says
// (the mislabel #471 documents — "a recurrence of a fault you DID identify is NOT
// inconclusive"), and a conclusive verdict has nothing to account for. What is owed
// is the model's own open questions and data gaps, in that order — the channels
// every synthesised stop in internal/investigate (budget kill, timeout, refusal,
// non-convergence) writes its blocker into — falling back to the notice above when
// it gave neither.
//
// This is the one place the Slack SUMMARY renders data gaps, against the rule that
// they belong only in the threaded detail. That rule is about fold space: gaps must
// not push the answer below "Show more". On this card there IS no answer to push
// down, and the gap is the closest thing to one the run produced — a reader who has
// to open a thread to learn that RBAC blocked the pod logs is reading a card that
// told them nothing.
func inconclusiveAccount(inv providers.Investigation) (lead string, bullets []string) {
	if inv.Verdict != providers.VerdictInconclusive || len(inv.RootCauses) > 0 {
		return "", nil
	}
	// slices.Concat rather than append(inv.Unresolved, inv.DataGaps...): the latter
	// would stomp the caller's backing array when Unresolved has spare capacity.
	bullets = slices.Concat(inv.Unresolved, dataGapLines(inv))
	// Sources not checked are RunLore's bookkeeping, not the model's account: a
	// refutation still explains the verdict better than they do.
	if len(inv.Unresolved) == 0 && len(inv.DataGaps) == 0 && (len(inv.RuledOut) > 0 || len(bullets) == 0) {
		// The RuledOut fallback. The verify pass is the reason this is not simply the
		// notice: applyVerdicts (internal/investigate/verify.go) moves every REJECTED
		// hypothesis into RuledOut with its disproving reason, empties RootCauses and
		// forces the verdict to `inconclusive` — without touching Unresolved or DataGaps.
		// Verify is on by default at every call site, so a run whose reviewer refuted all
		// of the model's hypotheses arrives here having accounted for itself perfectly
		// well, and the notice would call it an incomplete run while the thread reply
		// listed the refutations. What is ruled out IS the reason this run reached no
		// answer, so it is the account when it is the only one — and it stays a fallback,
		// never merged into the list above, because "what it is not" is worth fold space
		// only when there is no "why don't you know" to spend it on.
		//
		// The predicate on the contract deliberately excludes RuledOut (see
		// providers.Investigation.UnaccountedInconclusive): it answers "did the MODEL
		// contradict itself", which is what the loop logs at submit time, before verify
		// can rewrite anything. This answers the later, different question "is there
		// anything the READER can use", so the two must not be the same test.
		if len(inv.RuledOut) == 0 {
			return unaccountedInconclusiveNotice, nil
		}
		bullets = slices.Clone(inv.RuledOut)
	}
	return inconclusiveAccountHeader, bullets
}

// unaccountedForReader reports whether nothing the delivered notification can show
// accounts for an `inconclusive` verdict — the contract predicate AND no ruled-out
// hypotheses, for the reason spelled out in inconclusiveAccount. Format consults it
// directly because that message has no fold and prints the honest-limit lists in
// full below, so it needs the notice decision without the rendering.
func unaccountedForReader(inv providers.Investigation) bool {
	return inv.UnaccountedInconclusive() && len(inv.RuledOut) == 0 && len(inv.Unchecked) == 0
}

// noRemedyNotice is what a delivered notification says when its verdict tells the
// on-call to act and it has nothing to show them. Naming the gap keeps the
// actionability signal — a human should still look — without promising a remedy
// that does not exist, and lets the reader tell an ABSENT remedy from a failed
// render, which is what the live 2026-08-24 card could not do.
const noRemedyNotice = "*🛠 No next steps proposed* — the verdict says a human should act, but the " +
	"investigation did not supply a remedy. Work from the analysis above and any data gaps in the thread."

// remedyMissingForReader reports whether nothing the delivered notification can
// show accounts for a verdict that tells the on-call to act.
//
// It is the reader-side counterpart to providers.Investigation.ActionWithoutRemedy,
// split for the same reason as unaccountedForReader above.
//
// The difference is load-bearing, and the shipped card fixtures prove it. Both
// `seen_before` (a human-reviewed resolution quoted from the KB entry) and
// `matched_runbook` (a matched entry with its URL) carry an action verdict and no
// suggested_action of their own — and both render a remedy the reader can follow,
// several blocks ABOVE where this notice would print. Announcing that the
// investigation supplied no remedy there would point the on-call away from an
// answer that is on screen.
func remedyMissingForReader(inv providers.Investigation) bool {
	if !inv.ActionWithoutRemedy() {
		return false
	}
	if p := inv.Prior; p != nil && strings.TrimSpace(p.Resolution) != "" {
		return false
	}
	return inv.MatchedKnowledge == nil
}

// verdictBadge maps a model verdict to its emoji + human label. Empty/unknown
// verdicts return ("", "") and are rendered nowhere — never invent a verdict.
func verdictBadge(v providers.Verdict) (emoji, label string) {
	switch v {
	case providers.VerdictNoAction:
		return "✅", "No action needed"
	case providers.VerdictActionSuggested:
		return "🛠", "Action suggested"
	case providers.VerdictActionRequired:
		return "🔥", "Action required"
	case providers.VerdictInconclusive:
		return "❓", "Inconclusive"
	}
	return "", ""
}

// Format renders an Investigation as a concise markdown-ish message used by all
// notifiers (CLI, Matrix). Its ordering and de-duplication deliberately mirror
// the Slack card (slack.go's summaryBlocks) — the two must never diverge in
// what they claim: title → verdict, alone → confidence, shown exactly once
// (+ recall disambiguation when a recalled entry's own confidence differs from
// the delivered one) → seen-before/recall context → matched-known-runbook →
// root causes (the "why", rendered in full — there is no thread to defer to
// here) → honest limits (unresolved / ruled out / data gaps — kept, unlike the
// Slack SUMMARY card: this single flat message has no thread for them to live
// in instead) → suggested actions → trigger-time metadata (resource/alert
// facts/started) — orienting detail, so it drops below the answer and the
// action rather than leading with it → footer (verified / KB link / usage).
//
// Invariant: every literal this function emits (labels, separators, bullets)
// avoids the three mrkdwn-meta chars & < >. The Slack fallback is
// escapeMrkdwn(Format(inv)) — only untrusted content (evidence, summaries) may
// carry those chars, so escaping leaves the scaffolding intact. Use · • and
// *bold*; TestFormatScaffoldingHasNoMrkdwnMeta guards it.
func Format(inv providers.Investigation) string {
	var b strings.Builder
	// The title anchors the message the same way the Slack header does — without
	// it, a CLI/Matrix reader has no idea which incident this text describes.
	fmt.Fprintf(&b, "🔍 %s\n", displayTitle(thread.SingleLine(inv.Title)))
	// The model verdict is the headline actionability call, alone — the title
	// line above already named the incident.
	if emoji, label := verdictBadge(inv.Verdict); label != "" {
		fmt.Fprintf(&b, "%s Verdict: %s\n", emoji, label)
	}
	// Confidence — shown once. confidenceBadge is the SAME function Slack calls,
	// so the two never headline different numbers for the same investigation.
	emoji, level, pct, stated := confidenceBadge(inv)
	confLine := confidenceText(level, pct, stated)
	if badge := groundingBadge(inv); badge != "" {
		confLine += " · " + badge
	}
	fmt.Fprintf(&b, "%s %s\n", emoji, confLine)
	if note := recallConfidenceNote(inv, pct); note != "" {
		fmt.Fprintf(&b, "   (%s)\n", note)
	}
	if note := reviewNote(inv, pct); note != "" {
		fmt.Fprintf(&b, "   (%s)\n", note)
	}
	if inv.ConfidenceFacts != "" {
		fmt.Fprintf(&b, "   (%s)\n", inv.ConfidenceFacts)
	}
	// Seen-before block: only when this is a repeat of a known incident (a first
	// sighting — Occurrences ≤ 1, or 0 = ledger disabled — prints nothing). When
	// the completion pipeline found the merged KB entry for this incident
	// (Prior), the previous cause and human-reviewed resolution are quoted
	// inline — the zero-click payoff of the knowledge base; otherwise the
	// counter + link still tell the reader this is not new.
	if inv.Recalled && inv.Prior != nil {
		// Recall short-circuit: make the knowledge-base cache hit explicit (no fresh
		// investigation ran) and quote the known answer + its resolve-rate track record.
		p := inv.Prior
		b.WriteString("⚡ Instant recall — answered from your knowledge base, no investigation was run\n")
		if p.Cause != "" {
			fmt.Fprintf(&b, "   Known cause: %s\n", p.Cause)
		}
		if p.Resolution != "" {
			fmt.Fprintf(&b, "   Validated resolution: %s\n", p.Resolution)
		}
		if p.Recalls > 0 {
			fmt.Fprintf(&b, "   Resolve rate: %d/%d recalls resolved\n", p.Resolved, p.Recalls)
		}
		if ref := inv.PrevCuratedURL; ref != "" {
			fmt.Fprintf(&b, "   Knowledge-base entry: %s\n", ref)
		} else if p.EntryPath != "" {
			fmt.Fprintf(&b, "   Knowledge-base entry: %s\n", p.EntryPath)
		}
	} else if inv.Occurrences > 1 {
		fmt.Fprintf(&b, "📚 Seen before: ×%d — last investigated %s\n", inv.Occurrences, inv.LastOccurrence.UTC().Format(time.RFC3339))
		if p := inv.Prior; p != nil {
			if p.Cause != "" {
				fmt.Fprintf(&b, "   Prior cause: %s\n", p.Cause)
			}
			if p.Resolution != "" {
				fmt.Fprintf(&b, "   Prior resolution: %s\n", p.Resolution)
			}
			if p.Recalls > 0 {
				fmt.Fprintf(&b, "   Resolve rate: %d/%d recalls resolved\n", p.Resolved, p.Recalls)
			}
		}
		if inv.PrevCuratedURL != "" {
			fmt.Fprintf(&b, "Previous conclusion: %s\n", inv.PrevCuratedURL)
		}
	}
	// Existing-KB match: a full investigation whose kb_search matched a known
	// runbook/entry at clear-match strength — visible proof RunLore already had
	// knowledge for this incident. Suppressed when Prior (recurrence) is set: the
	// Seen-before block above already covers it. The scaffolding here carries no
	// mrkdwn-meta (& < >); the untrusted title/ref stay unescaped like every other
	// field Format emits (the notifier escapes the whole output).
	if mk := inv.MatchedKnowledge; mk != nil && inv.Prior == nil {
		ref := matchedEntryURL(mk)
		if ref == "" {
			ref = mk.Path
		}
		// Em-dash (not "(ref)") so a bare URL is readable without surrounding
		// punctuation that would attach to the URL in a copy-paste.
		if ref != "" {
			fmt.Fprintf(&b, "📚 Matches known runbook: %s — %s\n", mk.Title, ref)
		} else {
			fmt.Fprintf(&b, "📚 Matches known runbook: %s\n", mk.Title)
		}
	}
	writeOperations(&b, inv.Actions)
	for i, rc := range inv.RootCauses {
		// An unstated per-cause confidence renders as nothing rather than "(0%)" —
		// same reason as the headline; see confidenceText.
		switch {
		case rc.Unreviewed:
			fmt.Fprintf(&b, "%d. *%s* (not reviewed)\n", i+1, rc.Shown())
		case rc.Confidence > 0:
			fmt.Fprintf(&b, "%d. *%s* (%.0f%%)\n", i+1, rc.Shown(), rc.Confidence*100)
		default:
			fmt.Fprintf(&b, "%d. *%s*\n", i+1, rc.Shown())
		}
		// The change the root cause pins the incident on — previously rendered only
		// in the Slack blocks, so Matrix/webhook/CLI readers never saw it.
		if rc.ChangeRef != "" {
			if provenance.SafeHTTPS(rc.ChangeURL) {
				fmt.Fprintf(&b, "   What changed: %s (%s)\n", rc.ChangeRef, rc.ChangeURL)
			} else {
				fmt.Fprintf(&b, "   What changed: %s\n", rc.ChangeRef)
			}
		}
		for _, p := range validProvenanceLinks(rc.Provenance) {
			fmt.Fprintf(&b, "   ↳ %s: %s\n", p.Label, p.URL)
		}
		for j, e := range rc.Evidence {
			if rc.Grounding.IsUngrounded(j) {
				fmt.Fprintf(&b, "   • %s (unverified)\n", e)
			} else {
				fmt.Fprintf(&b, "   • %s\n", e)
			}
		}
		if rc.SuggestedAction != "" {
			label := providers.SuggestionRisk("", rc.SuggestedAction).Label()
			fmt.Fprintf(&b, "   → suggested: %s%s\n", rc.SuggestedAction, label)
		}
	}
	// This flat message already prints the open questions, ruled-out hypotheses and
	// data gaps below, so a genuine inconclusive accounts for itself here without
	// help. Only the self-contradicting shape needs saying out loud — otherwise this
	// message, like the Slack card the notice was written for, is a verdict label with
	// nothing behind it. Placed above the honest-limit sections it stands in for, and
	// gated on unaccountedForReader rather than the raw contract predicate so it can
	// never print immediately above a *Ruled out:* section enumerating the very
	// reasons it just claimed do not exist.
	if unaccountedForReader(inv) {
		b.WriteString(unaccountedInconclusiveNotice + "\n")
	}
	// The action-verdict counterpart, and it renders HERE for the reason Format's doc
	// comment gives: this message feeds Matrix, the webhook text and the CLI, and its
	// ordering "must never diverge" from the Slack card in what it claims. Gating the
	// Slack block and not this one would have left every non-Slack channel showing the
	// 2026-08-24 defect unfixed.
	if remedyMissingForReader(inv) {
		b.WriteString(noRemedyNotice + "\n")
	}
	if len(inv.Unresolved) > 0 {
		b.WriteString("*Unresolved:*\n")
		for _, u := range inv.Unresolved {
			fmt.Fprintf(&b, "   • %s\n", u)
		}
	}
	// Honest limits: hypotheses actively disproved, and signals we could not get.
	// Both mirror the Unresolved section's shape and are omitted when empty.
	if len(inv.RuledOut) > 0 {
		b.WriteString("*Ruled out:*\n")
		for _, r := range inv.RuledOut {
			fmt.Fprintf(&b, "   • %s\n", r)
		}
	}
	if gaps := dataGapLines(inv); len(gaps) > 0 {
		b.WriteString("*Data gaps:*\n")
		for _, d := range gaps {
			fmt.Fprintf(&b, "   • %s\n", d)
		}
	}
	if slices.ContainsFunc(inv.Actions, func(a providers.Action) bool { return a.Op == "" }) {
		b.WriteString("*Suggested actions* (not executed — apply manually):\n")
		for _, a := range inv.Actions {
			if a.Op == "" {
				fmt.Fprintf(&b, "   • %s%s\n", noted(a), providers.SuggestionRisk(a.Op, a.Description).Label())
			}
		}
	}
	// Trigger-time metadata — resource, alert facts, incident start. Orienting
	// detail, not the thing to lead with, so it sits below the answer (root
	// causes) and the action (suggested steps) rather than above them, mirroring
	// the Slack card's move.
	// resourceLine, not Resource.Ref(): the namespace an alert-driven investigation
	// carries is the exporter's, not the object's. See resourceRef.
	if line := resourceLine(inv.Resource); line != "" {
		fmt.Fprintf(&b, "Resource: %s\n", line)
	}
	if meta := metadataLine(inv); meta != "" {
		fmt.Fprintf(&b, "%s\n", meta)
	}
	if !inv.StartedAt.IsZero() {
		fmt.Fprintf(&b, "Started: %s\n", inv.StartedAt.UTC().Format(time.RFC3339))
	}
	// Footer — provenance: verification, the KB link, and the usage/cost summary.
	// Appended ONLY to the shared delivery message — never to the curated KB body
	// (the curator builds its own body and does not call Format), so cost never
	// pollutes the knowledge base.
	if inv.Verified {
		b.WriteString("✓ verified\n")
	}
	if inv.CuratedURL != "" {
		fmt.Fprintf(&b, "📚 Knowledge base: %s\n", inv.CuratedURL)
	}
	// The mirror of the line above, and the reason it exists: an EMPTY CuratedURL is
	// ambiguous. It is the normal state for a finding below curate.min_confidence or
	// carrying a skip_verdicts verdict — by far the common case — so "no KB link" cannot
	// tell a human whether the learning loop is working. Without this line a failed write
	// is indistinguishable from a skipped one, which is how a 403 ran unnoticed on a live
	// deployment until an operator happened to write a thread note (that path DOES report
	// it). The counter for alerting already exists: runlore_curations_total{result="error"}.
	//
	// The Slack card renders the same fact in its footer (slack.go, summaryBlocks step 8);
	// both go through curateFailureReason, which is where the safety measures and the
	// reasoning for them live.
	if reason := curateFailureReason(inv); reason != "" {
		fmt.Fprintf(&b, "⚠️ Could not save to the knowledge base: `%s`\n", reason)
	}
	if foot := usageFooter(inv.Usage); foot != "" {
		fmt.Fprintf(&b, "%s\n", foot)
	}
	return b.String()
}

// writeOperations lists the actions that name an operation, above the model's account:
// a transport that cuts a long message keeps its head. The operation line is RunLore's
// (action.Describe); the description is the model's, marked and held to one line.
func writeOperations(b *strings.Builder, actions []providers.Action) {
	for _, a := range actions {
		if a.Op == "" {
			continue
		}
		heading := "Action"
		if a.ApprovalID != "" {
			heading = "Proposed action"
		}
		fmt.Fprintf(b, "*%s:* %s%s\n", heading, action.Describe(a), providers.SuggestionRisk(a.Op, a.Description).Label())
		if note := thread.SingleLine(a.ServerNote); note != "" {
			fmt.Fprintf(b, "   %s\n", note)
		}
		if u := action.CommitURL(a); u != "" {
			b.WriteString(commitLine(u) + "\n")
		}
		if a.ApprovalID != "" {
			fmt.Fprintf(b, "   approve: POST /actions/%s/approve\n", a.ApprovalID)
		}
		if a.NotOffered != "" {
			fmt.Fprintf(b, "   ⚠️ Not offered for approval: %s\n", thread.SingleLine(a.NotOffered))
		}
		if words := modelWords(a.Description); words != "" {
			fmt.Fprintf(b, "   model's words: %s\n", words)
		}
	}
}

// noted is a suggestion with what RunLore says about it in front.
func noted(a providers.Action) string {
	return strings.TrimSpace(thread.SingleLine(a.ServerNote) + " " + a.Description)
}

// commitLine is shared with the Matrix renderer, which turns this exact line into a link.
func commitLine(url string) string { return "   commit: " + url }

// modelWords flattens model text, so that it cannot start a line of its own.
func modelWords(s string) string { return strings.TrimSpace(thread.SingleLine(s)) }

// groundingBadge renders "3/3 evidence traced" or "2/3 evidence traced — 1 unverified",
// returning "" when inv.Grounding == nil or inv.Grounding.Total == 0. Shared by Format,
// Slack, and Matrix so all three render identical copy. Uses no mrkdwn-meta chars (& < >).
func groundingBadge(inv providers.Investigation) string {
	g := inv.Grounding
	if g == nil || g.Total <= 0 {
		return ""
	}
	unverified := g.Total - g.Traced
	if unverified <= 0 {
		return fmt.Sprintf("%d/%d evidence traced", g.Traced, g.Total)
	}
	return fmt.Sprintf("%d/%d evidence traced — %d unverified", g.Traced, g.Total, unverified)
}

// metadataLine assembles the trigger-time facts stamped on the investigation
// into one compact " · "-joined line (e.g. "Alert: HarborDown · severity
// critical · env prod · cluster eu-west-1 · tenant platform"). Only non-empty
// parts appear, so a source that carries none of them yields "" and the caller
// omits the line. All separators/labels are mrkdwn-safe (no & < >).
func metadataLine(inv providers.Investigation) string {
	parts := make([]string, 0, 5)
	if inv.AlertName != "" {
		parts = append(parts, "Alert: "+inv.AlertName)
	}
	if inv.Severity != "" {
		parts = append(parts, "severity "+inv.Severity)
	}
	if inv.Environment != "" {
		parts = append(parts, "env "+inv.Environment)
	}
	// The tenant is dropped when it only repeats the cluster — see scopeIdentity,
	// which the Slack card's header and Cluster field also go through.
	cluster, tenant := scopeIdentity(inv.Cluster, inv.Tenant)
	if cluster != "" {
		parts = append(parts, "cluster "+cluster)
	}
	if tenant != "" {
		parts = append(parts, "tenant "+tenant)
	}
	return strings.Join(parts, " · ")
}

// usageFooter renders the per-investigation model usage as one line:
//
//	N model calls · X in / Y out tokens (Z% cached)
//
// and appends " · ~$C.CC" only when pricing was configured (Usage.Priced).
// Returns "" when no model call was made (e.g. a pure recall short-circuit), so
// the footer is simply omitted.
func usageFooter(u providers.UsageTotals) string {
	if u.ModelCalls == 0 {
		return ""
	}
	cachedPct := 0
	if u.InputTokens > 0 {
		cachedPct = int(float64(u.CachedInputTokens)/float64(u.InputTokens)*100 + 0.5)
	}
	s := fmt.Sprintf("%d model calls · %d in / %d out tokens (%d%% cached)",
		u.ModelCalls, u.InputTokens, u.OutputTokens, cachedPct)
	if u.Priced {
		s += fmt.Sprintf(" · ~$%.2f", u.CostUSD)
	}
	return s
}

// FormatProgress renders an interim progress update as a concise plain-text
// status line, shared by notifiers (Slack fallback; Matrix/webhook later). The
// fields are untrusted (title + model interim text), so a mrkdwn-parsing notifier
// escapes the composed output before sending.
func FormatProgress(up providers.ProgressUpdate) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Investigating: %s — step %d/%d\n", up.Title, up.Step, up.MaxSteps)
	if s := progressToolsSummary(up.ToolsUsed); s != "" {
		fmt.Fprintf(&b, "Tools used: %s\n", s)
	}
	if t := strings.TrimSpace(up.Interim); t != "" {
		fmt.Fprintf(&b, "%s\n", t)
	}
	return b.String()
}

// progressToolsSummary renders the tools-used map as a stable, name-sorted
// "name×count" list (e.g. "kb_search×1, what_changed×2"). Returns "" for an empty
// map so callers can omit the line.
func progressToolsSummary(used map[string]int) string {
	if len(used) == 0 {
		return ""
	}
	names := make([]string, 0, len(used))
	for n := range used {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s×%d", n, used[n]))
	}
	return strings.Join(parts, ", ")
}

const maxRenderedProvenanceLinks = 5

// validProvenanceLinks filters links to validated HTTPS URLs with non-empty
// labels and caps the result at maxRenderedProvenanceLinks (5).
func validProvenanceLinks(links []providers.ProvenanceLink) []providers.ProvenanceLink {
	if len(links) == 0 {
		return nil
	}
	out := make([]providers.ProvenanceLink, 0, min(len(links), maxRenderedProvenanceLinks))
	for _, p := range links {
		if len(out) >= maxRenderedProvenanceLinks {
			break
		}
		if p.Label == "" || !provenance.SafeHTTPS(p.URL) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// matchedEntryURL returns mk.URL with mk.SectionAnchor appended when both are
// safe HTTPS; otherwise returns mk.URL unchanged.
func matchedEntryURL(mk *providers.MatchedEntry) string {
	if mk == nil || mk.URL == "" {
		return ""
	}
	return provenance.AppendAnchor(mk.URL, mk.SectionAnchor)
}
