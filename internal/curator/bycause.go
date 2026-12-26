// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/samecause"
)

// AffectedProposer takes a new affected resource for a merged entry.
type AffectedProposer interface {
	// ProposeAffected asks for ref to be added to a merged entry.
	ProposeAffected(ctx context.Context, entryPath, ref string) error
}

// DraftEditor edits the entry an open KB PR carries. Both forge clients implement it;
// it is asserted from Curator.Forge.
type DraftEditor interface {
	// EditEntryOnPR runs edit over the entry and commits the result onto the PR's own
	// branch when edit reports a change. It reports whether it pushed.
	EditEntryOnPR(ctx context.Context, number int, message string, edit func([]byte) ([]byte, bool, error)) (bool, error)
}

// RepeatSink records that a look at a trigger found a cause already on record, which
// lengthens its next quiet time. *outcome.Ledger satisfies it.
type RepeatSink interface {
	Repeat(triggerKey string, at time.Time) error
}

// UnfiledStore remembers the causes of self-healed incidents that opened no PR.
// *outcome.Ledger satisfies it.
type UnfiledStore interface {
	RecordUnfiled(outcome.Unfiled) error
	UnfiledSince(since time.Time) []outcome.Unfiled
}

// maxUnfiledCause bounds a recorded cause, in bytes.
const maxUnfiledCause = 500

// band is what a comparison allows the curator to do.
type band int

const (
	bandDifferent band = iota // file a new PR
	bandUnsure                // file it, marked as a possible duplicate
	bandSame                  // known cause: file nothing
)

// bandOf places an answer. An error is never "different": the finding is then filed
// with the suspect named, so an outage costs a review and not knowledge.
func (c *Curator) bandOf(m samecause.Match, err error) band {
	switch {
	case err != nil:
		return bandUnsure
	case m.ID == "":
		return bandDifferent
	case m.Confidence >= c.DedupSkipAbove:
		return bandSame
	case m.Confidence >= c.DedupAnnotateAbove:
		return bandUnsure
	}
	return bandDifferent
}

// curateByCause files a finding unless a record on the same resource already explains
// it. Only a confident "same cause" files nothing: every failure on the way ends in a
// PR or in a comment naming the new cause.
//
// It compares in steps, so that a PR closed as a duplicate never answers for the record it
// duplicates: first with the merged entries and open PRs, then, when those do not
// explain the finding, with the rejected PRs. A self-healed finding that would then be
// filed is compared with the unfiled causes first; see heldBack.
func (c *Curator) curateByCause(ctx context.Context, inv providers.Investigation) (providers.Ref, error) {
	prs, err := c.Forge.ListPRsByLabel(ctx, "runlore")
	if err != nil {
		c.Log.Warn("dedup: list open PRs failed; comparing with merged entries only", "err", err)
		prs = nil
	}
	fp := DupFingerprint(inv)
	var suspect *providers.RelatedEntry
	answered := true
	failed := false // a comparison gave no usable answer
	if live := c.records(inv, fp, prs); len(live) > 0 {
		r, b, m, err := c.compare(ctx, inv, live)
		switch {
		case err != nil:
			// An outage costs one timeout, not two: the rejected PRs are not asked about.
			// The first record is the best suspect there is.
			suspect, answered, failed = &live[0].related, false, true
		case b == bandSame:
			return providers.Ref{}, c.knownCause(ctx, inv, r, m.Confidence)
		case b == bandUnsure:
			suspect = &r.related
		}
	}
	if answered {
		if rejected := c.rejectedRecords(inv, fp, c.rejections(ctx, time.Now())); len(rejected) > 0 {
			r, b, m, err := c.compare(ctx, inv, rejected)
			switch {
			case err != nil:
				failed = true
				if suspect == nil {
					suspect = &rejected[0].related
				}
			case b == bandSame:
				return providers.Ref{}, c.knownCause(ctx, inv, r, m.Confidence)
			case b == bandUnsure && suspect == nil:
				suspect = &r.related
			}
		}
	}
	// One marked PR per incident: while a model is down, every later firing would
	// otherwise open another. The comment names the cause seen this time.
	if n, ok := markedPR(prs, fp); suspect != nil && ok {
		err := c.Forge.UpsertRepeatComment(ctx, n, repeatOf(inv, time.Now()))
		if err == nil {
			c.Log.Info("finding coalesced onto the open possible duplicate", "pr", n)
			c.recordCuration(ctx, "pr", "coalesced")
			return providers.Ref{}, nil
		}
		c.Log.Warn("dedup: repeat comment failed; filing instead", "pr", n, "err", err)
	}
	var returned *providers.Returned
	if inv.SelfHealed {
		seen, held := c.heldBack(ctx, inv, failed)
		if held {
			return providers.Ref{}, nil
		}
		returned = seen
	}
	hits, err := Novelty{Catalog: c.Catalog}.Hits(ctx, inv, relatedK)
	if err != nil {
		c.Log.Warn("dedup: catalog search failed", "err", err)
	}
	return c.file(ctx, inv, hits, suspect, returned)
}

// heldBack decides about a self-healed finding that would otherwise be filed. It reports
// held when the cause was only recorded, and no PR must open. A cause seen before is filed,
// with that sighting. After a failed comparison no further call is made: the chat already
// has the finding. A finding is filed as usual when it cannot be remembered: no ledger, a
// write that fails, or no resource to match it on later. So is a held entry that carries a
// verified fix, which did not heal by itself.
func (c *Curator) heldBack(ctx context.Context, inv providers.Investigation, failed bool) (seen *providers.Returned, held bool) {
	resource, alert := normalizeResource(inv.Resource), normalizeResource(inv.AlertResource)
	if c.Unfiled == nil || len(inv.Resolutions) > 0 || len(identityRefs(resource, alert)) == 0 {
		return nil, false
	}
	now := time.Now()
	if !failed {
		if records := c.unfiledRecords(inv, now); len(records) > 0 {
			if r, b, _, err := c.compare(ctx, inv, records); err == nil && b != bandDifferent {
				c.Log.Info("self-healed fault seen before; filing", "last_seen", r.seen, "sure", b == bandSame)
				return &providers.Returned{LastSeen: r.seen, Sure: b == bandSame}, false
			}
		}
	}
	var cause string
	if len(inv.RootCauses) > 0 {
		cause = inv.RootCauses[0].Summary
	}
	err := c.Unfiled.RecordUnfiled(outcome.Unfiled{
		Resource: bounded(resource), AlertResource: bounded(alert), Cause: bounded(redact.Secrets(cause)),
		TriggerKey: inv.TriggerKey, At: now,
	})
	if err != nil {
		c.Log.Warn("recording a self-healed cause failed; filing instead", "err", err)
		return nil, false
	}
	c.Log.Info("self-healed; no PR until it returns", "title", inv.Title, "resource", resource, "trigger_key", inv.TriggerKey)
	c.recordCuration(ctx, "pr", "unfiled")
	return nil, true
}

// bounded cuts s to maxUnfiledCause bytes on a rune boundary.
func bounded(s string) string {
	if len(s) <= maxUnfiledCause {
		return s
	}
	return strings.ToValidUTF8(s[:maxUnfiledCause], "")
}

// compare asks which of records, if any, has the finding's cause, and places the
// answer. err means no usable answer: r is then the zero record.
func (c *Curator) compare(ctx context.Context, inv providers.Investigation, records []record) (r record, b band, m samecause.Match, err error) {
	cands := make([]samecause.Candidate, len(records))
	for i, rec := range records {
		cands[i] = rec.candidate
	}
	m, err = c.Comparer.Compare(ctx, findingOf(inv), cands)
	b = c.bandOf(m, err)
	at := slices.IndexFunc(records, func(rec record) bool { return rec.candidate.ID == m.ID })
	if err == nil && b != bandDifferent && at < 0 {
		err = fmt.Errorf("record %q was not offered", m.ID)
	}
	switch {
	case err != nil:
		c.Log.Warn("dedup: comparison failed", "err", err)
	case b == bandDifferent:
		c.Log.Info("dedup: not a known cause", "records", len(records), "confidence", m.Confidence)
	default:
		if b == bandUnsure {
			c.Log.Info("dedup: possibly a known cause", "record", m.ID, "confidence", m.Confidence)
		}
		r = records[at]
	}
	return r, b, m, err
}

// knownCause records a finding whose cause r already explains: a merged entry is
// confirmed, an open draft gets the repeat, and either gains the affected resource. A
// rejected PR gets nothing: the finding stays in chat.
func (c *Curator) knownCause(ctx context.Context, inv providers.Investigation, r record, confidence float64) error {
	// A held entry drafted later is not a new look, so it must not lengthen the next quiet time.
	if c.Repeats != nil && inv.PinnedFingerprint == "" {
		if err := c.Repeats.Repeat(inv.TriggerKey, time.Now()); err != nil {
			c.Log.Warn("repeat record failed; the cooldown does not grow", "trigger_key", inv.TriggerKey, "err", err)
		}
	}
	if r.rejected {
		c.Log.Info("dedup: a human rejected this cause; not filing", "pr", r.related.Number, "confidence", confidence)
		c.recordCuration(ctx, "pr", "rejected")
		return nil
	}
	ref := affectedRef(inv)
	if !strings.Contains(ref, "/") {
		ref = "" // a bare namespace is not a resource an entry can list
	}
	listed := slices.Contains(r.refs, providers.ResourceIdentityRef(ref))
	c.Log.Info("dedup: known cause; not filing", "record", r.candidate.ID, "confidence", confidence)
	n := r.related.Number
	if n == 0 {
		c.confirm(r.related.Path, inv)
		if ref == "" || listed {
			return nil
		}
		if c.Proposer == nil {
			c.Log.Info("dedup: the entry's cause affects a resource it does not list", "entry", r.related.Path, "resource", ref)
		} else if err := c.Proposer.ProposeAffected(ctx, r.related.Path, ref); err != nil {
			c.Log.Warn("dedup: proposing the affected resource failed", "entry", r.related.Path, "resource", ref, "err", err)
		}
		return nil
	}
	if ed, ok := c.Forge.(DraftEditor); ok && ref != "" && !listed {
		_, err := ed.EditEntryOnPR(ctx, n, "runlore: add affected resource "+ref, func(raw []byte) ([]byte, bool, error) {
			return okf.AddAffectedResource(raw, ref)
		})
		if err != nil {
			c.Log.Warn("dedup: adding the affected resource to the draft failed", "pr", n, "resource", ref, "err", err)
		}
	}
	repeat := repeatOf(inv, time.Now())
	repeat.SameCause = true
	if err := c.Forge.UpsertRepeatComment(ctx, n, repeat); err != nil {
		c.recordCuration(ctx, "pr", "error")
		return fmt.Errorf("repeat comment: %w", err)
	}
	c.recordCuration(ctx, "pr", "coalesced")
	return nil
}

// confirm records recovery evidence for a merged entry: a fresh investigation reached
// its conclusion again. Recalls never get here (Curate returns on inv.Recalled).
// Best-effort: a sink error is logged and never changes the dedup outcome.
func (c *Curator) confirm(path string, inv providers.Investigation) {
	if c.Confirmations == nil {
		return
	}
	if err := c.Confirmations.Confirm(path, inv.TriggerKey, DupFingerprint(inv), time.Now()); err != nil {
		c.Log.Warn("confirmation record failed", "entry", path, "err", err)
	}
}

// findingOf is the finding as the comparer sees it, spelled as a draft would write it.
// The comparer redacts and wraps it.
func findingOf(inv providers.Investigation) samecause.Finding {
	f := samecause.Finding{Resource: normalizeResource(inv.Resource), AlertResource: normalizeResource(inv.AlertResource)}
	if len(inv.RootCauses) > 0 {
		f.Cause = inv.RootCauses[0].Summary
	}
	return f
}

// affectedRef is the resource this sighting shows the cause to affect: the one that
// alerted, else the blamed one.
func affectedRef(inv providers.Investigation) string {
	if ref := normalizeResource(inv.AlertResource); ref != "" {
		return ref
	}
	return normalizeResource(inv.Resource)
}

// markedPR is the lowest-numbered open PR already marked a possible duplicate that
// carries the fingerprint fp. An empty fp never matches.
func markedPR(prs []providers.CuratedIssue, fp string) (int, bool) {
	found := 0
	for _, pr := range prs {
		if fp == "" || providers.ParseFingerprintMarker(pr.Body) != fp || (found != 0 && pr.Number > found) {
			continue
		}
		// The heading as a line of its own: the words alone can be quoted by a model.
		for line := range strings.SplitSeq(pr.Body, "\n") {
			if strings.TrimRight(line, "\r") == providers.PossibleDuplicateHeading {
				found = pr.Number
				break
			}
		}
	}
	return found, found != 0
}
