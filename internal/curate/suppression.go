// SPDX-License-Identifier: Apache-2.0

package curate

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/Smana/runlore/internal/providers"
)

// SuppressedEntry is a KB entry a human closed WITHOUT merging — a deliberate
// "not knowledge-base-worthy". A PR RunLore closed itself (autoClosedLabel) is not
// one. It is keyed on the entry's DupFingerprint so the recurrence pass can keep
// counting the incident silently and, past the threshold,
// escalate via a knowledge-gap issue that LINKS the closed PR — never reopening it.
type SuppressedEntry struct {
	Fingerprint string // curator DupFingerprint (resource+cause); the join key against ledger episodes
	PRNumber    int    // the closed-unmerged KB PR to reference in the escalation
	Reason      string // the close-reason label, when one distinguishes it (e.g. "wontfix"); "" otherwise
}

// SuppressionSource yields the set of suppressed fingerprints (closed-unmerged KB
// entries a human rejected), keyed by DupFingerprint. Recurrence consults it to
// escalate-via-issue instead of re-litigating a human "no".
type SuppressionSource interface {
	Suppressed(ctx context.Context) (map[string]SuppressedEntry, error)
}

// ClosedPRLister lists closed-but-unmerged KB PRs carrying a label. Merged PRs are
// accepted entries (never suppressed) and are filtered out by the implementation.
type ClosedPRLister interface {
	ListClosedUnmergedPRsByLabel(ctx context.Context, label string) ([]providers.CuratedIssue, error)
}

// firstLabelIn returns the first label from set that is present in labels, and whether
// any matched.
func firstLabelIn(labels, set []string) (string, bool) {
	for _, l := range set {
		if slices.Contains(labels, l) {
			return l, true
		}
	}
	return "", false
}

// ClosedPRSuppression derives the suppression set on every run from the forge's
// closed-unmerged KB PRs — no mutable store or watermark, mirroring Recurrence's
// idempotent, ledger-driven design. The forge retains closed PRs, and each carries
// the same hidden DupFingerprint marker the drafter stamped, so the set is
// reconstructable each pass. A markerless (legacy/hand-filed) close is skipped:
// there is no stable key to suppress or count it on.
type ClosedPRSuppression struct {
	Forge ClosedPRLister
}

// Suppressed implements SuppressionSource.
func (s ClosedPRSuppression) Suppressed(ctx context.Context) (map[string]SuppressedEntry, error) {
	prs, err := s.Forge.ListClosedUnmergedPRsByLabel(ctx, "runlore")
	if err != nil {
		return nil, fmt.Errorf("suppression: list closed-unmerged KB PRs: %w", err)
	}
	out := map[string]SuppressedEntry{}
	for _, pr := range prs {
		fp := providers.ParseFingerprintMarker(pr.Body)
		if fp == "" {
			continue // markerless: nothing stable to key the suppression on
		}
		reason, suppress := providers.ClassifyClose(pr.Labels)
		if !suppress {
			continue // not a deliberate rejection (revise-and-resubmit, or RunLore's own close)
		}
		// One fingerprint may have several closed PRs over time; keep the most recent
		// (highest-numbered) close as the reference.
		if cur, ok := out[fp]; ok && cur.PRNumber >= pr.Number {
			continue
		}
		out[fp] = SuppressedEntry{Fingerprint: fp, PRNumber: pr.Number, Reason: reason}
	}
	return out, nil
}

// Suppress closes open KB PRs that RE-DRAFT an entry a human already rejected
// (closed without merging). The file-time drafter's dedup checks only OPEN PRs and
// MERGED entries, so a recurring permanently-benign incident re-opens a fresh PR on
// every recurrence — the core of PR fatigue. Suppress honors the human "no": it
// closes the re-draft with a back-reference to the original close and its reason,
// and leaves the "reconsider" path to Recurrence's threshold escalation (which
// links, never reopens). Protected (human-touched) PRs are never closed, and it
// closes through closeAsRunLore, as Lifecycle and Dedup do.
type Suppress struct {
	Forge  Forge
	Source SuppressionSource
	Log    *slog.Logger
}

// Run closes every unprotected open KB PR whose DupFingerprint a human previously
// rejected. Per-item forge failures are logged and skipped.
func (s Suppress) Run(ctx context.Context) error {
	prs, err := s.Forge.ListPRsByLabel(ctx, "runlore")
	if err != nil {
		return fmt.Errorf("suppress: list open KB PRs: %w", err)
	}
	// Fetch the (forge round-trip) suppression set lazily — only once an open,
	// unprotected, markered PR could match it. Mirrors Recurrence's lazy fetch.
	var suppressed map[string]SuppressedEntry
	for _, pr := range prs {
		fp := providers.ParseFingerprintMarker(pr.Body)
		if fp == "" || isProtected(pr.Labels) {
			continue
		}
		if suppressed == nil {
			if suppressed, err = s.Source.Suppressed(ctx); err != nil {
				return fmt.Errorf("suppress: load suppression set: %w", err)
			}
		}
		se, ok := suppressed[fp]
		if !ok {
			continue
		}
		if err := closeAsRunLore(ctx, s.Forge, pr.Number, suppressComment(se)); err != nil {
			s.Log.Warn("suppress: close failed", "pr", pr.Number, "err", err)
			continue
		}
		s.Log.Info("suppress: closed re-draft of a human-rejected entry",
			"pr", pr.Number, "prior_close", se.PRNumber, "reason", se.Reason)
	}
	return nil
}

// suppressComment explains the close and points at both the human decision and the
// reconsider path (Recurrence escalates past the threshold — never a reopen).
func suppressComment(se SuppressedEntry) string {
	reason := ""
	if se.Reason != "" {
		reason = fmt.Sprintf(" (%s)", se.Reason)
	}
	return fmt.Sprintf("Closed by RunLore curate: a human already rejected this entry in #%d%s. "+
		"If the incident keeps recurring, RunLore escalates via a knowledge-gap issue that links #%d — it never re-files PRs.",
		se.PRNumber, reason, se.PRNumber)
}
