// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/slackcard"
)

// RecurrenceStats reads the per-TriggerKey ledger snapshot behind
// LoopInvestigator.TriggerHistory, which serves both consumers of a trigger's past:
// the suppression gate below and the seed's known-recurrence block.
// *outcome.Ledger satisfies it.
type RecurrenceStats interface {
	Recurrence(triggerKey string) outcome.TriggerRecurrence
}

// RecurrenceGate is the one place that decides a trigger is not worth
// re-investigating right now, for either of two reasons: the MACHINE's cooldown
// (a conclusive answer landed moments ago) or a HUMAN's standing 🔕 silence
// (accurate, known, stop telling me). The two are independent — a silence works
// with Cooldown at 0 — and the human one is checked first; see decide.
//
// The cooldown half suppresses re-investigating a trigger that was conclusively
// investigated moments ago. Without it, nothing keys on TriggerKey before the
// paid loop: Alertmanager re-sends a still-firing alert every repeat_interval
// and a persistently-failing GitOps resource re-emits every informer resync
// (~10m), each re-running a full investigation that re-delivers the same answer
// as fresh noise — the recall short-circuit only helps once the KB PR is MERGED,
// so the human-review window is exactly when the repetition is worst.
//
// Inside that cooldown half — and NOT to be confused with the two REASONS above,
// which are the machine's cooldown and the human's silence — sit two independent
// FACTS read from the trigger's snapshot. The human silence turns on neither of
// them; conflating this pair is what broke the cooldown once already (#471):
//
//   - WHEN did we last look? The newest open of any kind, conclusive or not. The
//     quiet time (window) runs from there, because a full investigation was paid for at that
//     moment whatever it concluded.
//   - Is there an ANSWER worth not repeating? The newest CONCLUSIVE prior (verdict
//     no_action / action_suggested / action_required), which is not necessarily the
//     newest one. Anchoring this on the latest prior instead let a single run that
//     mislabelled a known recurrence as `inconclusive` erase an arbitrarily long
//     history of conclusive ones — and since the evidence does not change between
//     firings, neither does the mislabel, so the gate stayed disarmed and every
//     later firing bought a full investigation. Reading the newest conclusive prior
//     costs one run per mislabel instead of all of them.
//
// A trigger that has NEVER concluded still bypasses the COOLDOWN on every firing:
// there is no answer to stand on, and suppressing would leave the on-call with
// nothing. A standing 🔕 suppresses it anyway — that is the human reason, and it
// reads none of the two facts above; see decide for why that case is precisely the
// one an operator most wants muted.
//
// The gate is deliberately human-deferential in the other direction too: a standing
// 👎 on the trigger breaks the cooldown immediately — a human saying "that diagnosis
// is wrong" re-arms the very next occurrence. Against a 🔕 SILENCE the same 👎 is
// weighed by RECENCY rather than taken as an absolute veto: see decide.
//
// A suppressed occurrence makes no model call, sends no notification, and
// records no ledger open. (It does still consume a workqueue turn and a
// rate-limiter slot — the gate runs below Queue.process like its sibling, the
// recall short-circuit; the same accepted tradeoff for both.) Not recording
// the open is load-bearing — an open would slide the byTrigger newest-open
// timestamp and the cooldown would never lapse while the incident keeps
// firing. Anchored on the last REAL investigation, a persistent failure is
// re-investigated once per quiet time (with its recurrence count intact) instead
// of once per resync. The quiet time doubles while looks keep finding a known
// cause; see window. The flip side: the ledger keeps no durable record of
// suppressed firings (only the recurrence_suppressed metric and a log line see
// them) — a future consumer needing raw firing frequency is the moment to
// promote suppression to a first-class event kind, not before.
//
// The gate itself holds no ledger: LoopInvestigator.TriggerHistory reads the
// per-trigger snapshot once per investigation and hands it here, so the suppression
// decision and the seed's known-recurrence block are made from the same facts.
type RecurrenceGate struct {
	Cooldown time.Duration // 0 disables the COOLDOWN only; a human silence still applies
	Max      time.Duration // caps the back-off; at or below Cooldown the quiet time is fixed

	mu        sync.Mutex
	announced map[string]time.Time
}

// priorForTrigger reads the trigger's recurrence snapshot: what earlier
// investigations of this same incident concluded. Zero value — a clean "nothing
// known" that every consumer already handles — when no ledger is wired, the ledger
// is disabled, or the request carries no trigger key to group by.
func (li *LoopInvestigator) priorForTrigger(triggerKey string) outcome.TriggerRecurrence {
	if li.TriggerHistory == nil || triggerKey == "" {
		return outcome.TriggerRecurrence{}
	}
	return li.TriggerHistory.Recurrence(triggerKey)
}

// recurrenceDecision is WHY the gate did or did not suppress an occurrence. The
// gate's failure surface is "suppression silently stops happening", and a bare
// boolean cannot tell that apart from a quiet trigger: every firing looks the same
// from outside, and investigations_completed_total simply never gains a
// recurrence_suppressed sample (#471). Naming each outcome lets the caller log which
// branch a firing took, so the gate can be observed rather than inferred.
//
// These values are the gate's own vocabulary, deliberately NOT the metric label —
// investigations_completed_total{result=…} is a documented dashboard contract, and
// tying it to an internal reason name would mean a rename for clarity here silently
// breaks a dashboard there. The caller spells the label as a literal, as it does for
// every other result value.
type recurrenceDecision string

const (
	recurrenceOff            recurrenceDecision = "gate_off"            // no gate, no cooldown, or no trigger key
	recurrenceFirstLook      recurrenceDecision = "first_look"          // this trigger has never been investigated
	recurrenceCooldownLapsed recurrenceDecision = "cooldown_lapsed"     // the last look is older than the cooldown
	recurrenceNoAnswer       recurrenceDecision = "no_conclusive_prior" // looked recently, but never reached an answer
	recurrenceContested      recurrenceDecision = "contested_by_human"  // a standing 👎 re-arms investigation
	recurrenceSilenced       recurrenceDecision = "silenced_by_human"   // a human 🔕 stands: skip the paid loop
	recurrenceSuppressed     recurrenceDecision = "suppressed"          // the one decision that skips the paid loop
)

// suppressed reports whether d is a decision that skips the paid loop. Two now
// do: the machine's cooldown and the human's silence.
//
// This is the ONLY test of that question in the tree, by construction rather
// than by convention: LoopInvestigator.Investigate gates its early return on it
// and switches on the individual constants afterwards purely to pick the metric
// label and the log line. Gating on `== recurrenceSuppressed` instead would mean
// a decision added here later still bought a full investigation while every log
// line claimed it had been suppressed — which is precisely the failure the named
// decisions exist to make visible.
func (d recurrenceDecision) suppressed() bool {
	return d == recurrenceSuppressed || d == recurrenceSilenced
}

// decide reports whether req should be suppressed and why, given the trigger's
// prior-investigation snapshot. A pure function of (config, history, clock): now is
// a parameter so the decision matrix is testable without sleeping.
func (g *RecurrenceGate) decide(req Request, prior outcome.TriggerRecurrence, now time.Time) recurrenceDecision {
	if g == nil || req.TriggerKey == "" {
		return recurrenceOff
	}
	// A HUMAN silence, checked before the cooldown short-circuit below. Three
	// reasons the order is load-bearing:
	//
	//   - recurrence_cooldown defaults to 0 (off). Left below the short-circuit,
	//     the entire feature would be inert in a default install while the UI
	//     still confirmed each click — the worst possible failure mode.
	//   - A silence stands regardless of prior history, INCLUDING the
	//     no_conclusive_prior case the cooldown deliberately refuses to suppress.
	//     That case (a trigger that keeps coming back inconclusive, re-running the
	//     full paid loop on every firing) is exactly the one a human is most
	//     likely to want silenced.
	//   - It is the human's decision, so it outranks the machine's heuristics.
	//
	// Two escapes are checked here rather than at the click, because both can
	// become true AFTER a silence was recorded: a CRITICAL firing (a silence must
	// never mute a page — the same carve-out the debouncer makes, see
	// source/debounce.go) and a standing 👎 (a colleague saying the diagnosis is
	// wrong).
	//
	// The 👎 escape is read through SilenceOutranksFeedback, NOT through
	// Contested() alone, and the difference is the whole feature working or not.
	// Contested() compares no timestamps — it is `FeedbackDown > 0` — so reading it
	// bare made a 👎 cast on Monday outrank a 🔕 clicked on Tuesday forever: the
	// click was written to the ledger, the human was acked "RunLore will NOT
	// investigate this incident", and every firing re-investigated anyway. NEWEST
	// HUMAN WINS instead: a silence recorded after the newest standing 👎
	// suppresses, a 👎 cast after a silence re-arms, mirroring the latest-wins rule
	// silences already use among themselves. Contested() keeps its meaning for the
	// coalescer and the prompt-replay path (#288) — the ordering is added beside
	// it, in outcome, never folded into it.
	if now.Before(prior.SilencedUntil) && !req.IsCritical() && prior.SilenceOutranksFeedback() {
		return recurrenceSilenced
	}
	if g.Cooldown <= 0 {
		return recurrenceOff
	}
	switch {
	case prior.Count == 0:
		return recurrenceFirstLook
	case now.Sub(prior.Last) >= g.window(req, prior):
		return recurrenceCooldownLapsed
	case !prior.Concluded():
		return recurrenceNoAnswer // we still owe a real answer: retry
	case prior.Contested():
		return recurrenceContested
	}
	return recurrenceSuppressed
}

// window is how long this trigger stays quiet: the cooldown, doubled for every look in a
// row that found a cause already on record. A critical alert never backs off, because a new
// cause behind it must be seen quickly.
func (g *RecurrenceGate) window(req Request, prior outcome.TriggerRecurrence) time.Duration {
	w := g.Cooldown
	if w <= 0 || req.IsCritical() || g.Max <= w {
		return w
	}
	for i := 0; i < prior.Streak && w < g.Max; i++ {
		w *= 2
	}
	return min(w, g.Max)
}

// announce reports whether the quiet period that began with lastLook still has to be
// announced for this trigger, and marks it announced. Entries older than the longest
// quiet time can never match again and are dropped, so the map stays bounded.
func (g *RecurrenceGate) announce(triggerKey string, lastLook, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if at, ok := g.announced[triggerKey]; ok && at.Equal(lastLook) {
		return false
	}
	longest := max(g.Cooldown, g.Max)
	for k, at := range g.announced {
		if now.Sub(at) >= longest {
			delete(g.announced, k)
		}
	}
	if g.announced == nil {
		g.announced = map[string]time.Time{}
	}
	g.announced[triggerKey] = lastLook
	return true
}

// maxLineTitle bounds the alert title quoted in the "Still happening" line, in runes.
const maxLineTitle = 200

// announceStillHappening posts one line per quiet period for a suppressed trigger whose
// last looks kept finding a known cause, so a longer silence is not read as a recovery.
// A failed post is logged and not retried.
func (li *LoopInvestigator) announceStillHappening(ctx context.Context, req Request, prior outcome.TriggerRecurrence) {
	now := time.Now()
	if li.Lines == nil || prior.Streak == 0 || !li.Recurrence.announce(req.TriggerKey, prior.Last, now) {
		return
	}
	// The title is alert text: redacted, kept to one line, and escaped so that it cannot
	// mention a channel or forge a link.
	title := []rune(strings.Join(strings.Fields(redact.Secrets(req.Title)), " "))
	cause := "Same cause as before."
	if prior.CuratedURL != "" {
		cause = fmt.Sprintf("Same cause as before: %s.", slackcard.EscapeMrkdwn(prior.CuratedURL))
	}
	line := fmt.Sprintf("Still happening: %s. %s Next look in %s.",
		slackcard.EscapeMrkdwn(string(title[:min(len(title), maxLineTitle)])), cause,
		shortWait(prior.Last.Add(li.Recurrence.window(req, prior)).Sub(now)))
	if err := li.Lines.DeliverLine(ctx, line); err != nil {
		li.Log.Warn("recurrence cooldown: still-happening line failed", "trigger_key", req.TriggerKey, "err", redact.Secrets(err.Error()))
	}
}

// shortWait renders a wait to the minute: "30m", "2h", "1h50m".
func shortWait(d time.Duration) string {
	s := strings.TrimSuffix(max(d.Round(time.Minute), time.Minute).String(), "0s")
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
