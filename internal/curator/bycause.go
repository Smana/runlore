// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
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
func (c *Curator) curateByCause(ctx context.Context, inv providers.Investigation) (providers.Ref, error) {
	prs, err := c.Forge.ListPRsByLabel(ctx, "runlore")
	if err != nil {
		c.Log.Warn("dedup: list open PRs failed; comparing with merged entries only", "err", err)
		prs = nil
	}
	fp := DupFingerprint(inv)
	var suspect *providers.RelatedEntry
	if records := c.records(inv, fp, prs); len(records) > 0 {
		cands := make([]samecause.Candidate, len(records))
		for i, r := range records {
			cands[i] = r.candidate
		}
		m, err := c.Comparer.Compare(ctx, findingOf(inv), cands)
		if err != nil {
			c.Log.Warn("dedup: comparison failed; filing as a possible duplicate", "err", err)
		}
		at := slices.IndexFunc(records, func(r record) bool { return r.candidate.ID == m.ID })
		switch b := c.bandOf(m, err); {
		case err != nil || (b != bandDifferent && at < 0):
			// No usable answer: the first record is the best suspect there is.
			suspect = &records[0].related
		case b == bandSame:
			return providers.Ref{}, c.knownCause(ctx, inv, records[at], m.Confidence)
		case b == bandUnsure:
			c.Log.Info("dedup: possibly a known cause; filing with the suspect named",
				"record", m.ID, "confidence", m.Confidence)
			suspect = &records[at].related
		default:
			c.Log.Info("dedup: not a known cause; filing", "records", len(records), "confidence", m.Confidence)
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
	hits, err := Novelty{Catalog: c.Catalog}.Hits(ctx, inv, relatedK)
	if err != nil {
		c.Log.Warn("dedup: catalog search failed", "err", err)
	}
	return c.file(ctx, inv, hits, suspect)
}

// knownCause records a finding whose cause r already explains: a merged entry is
// confirmed, an open draft gets the repeat, and either gains the affected resource.
func (c *Curator) knownCause(ctx context.Context, inv providers.Investigation, r record, confidence float64) error {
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
