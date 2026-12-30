// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/samecause"
)

// maxCandidates bounds the records one comparison is shown.
const maxCandidates = 8

// entryLister is the optional catalog surface the by-cause path reads merged entries
// from (implemented by *catalog.Catalog).
type entryLister interface {
	Entries() []catalog.Entry
}

// ClosedPRLister lists the KB PRs closed without merging. Both forge clients implement
// it; it is asserted from Curator.Forge.
type ClosedPRLister interface {
	ListClosedUnmergedPRsByLabel(ctx context.Context, label string) ([]providers.CuratedIssue, error)
}

// rejections returns the closed PRs that still keep their cause from being filed, those
// closed with a reason first (they never expire), then the newest. A listing failure
// yields none: a finding is then compared with the rest, never dropped.
func (c *Curator) rejections(ctx context.Context, now time.Time) []providers.CuratedIssue {
	lister, ok := c.Forge.(ClosedPRLister)
	if !ok {
		return nil
	}
	prs, err := lister.ListClosedUnmergedPRsByLabel(ctx, "runlore")
	if err != nil {
		c.Log.Warn("dedup: list closed PRs failed; comparing without the rejected causes", "err", err)
		return nil
	}
	prs = slices.DeleteFunc(slices.Clone(prs), func(pr providers.CuratedIssue) bool {
		reason, rejects := providers.ClassifyClose(pr.Labels)
		// A plain close expires. An unknown close time counts as recent.
		expired := reason == "" && !pr.ClosedAt.IsZero() && now.Sub(pr.ClosedAt) > c.RejectionWindow
		return !rejects || expired
	})
	permanent := func(pr providers.CuratedIssue) int {
		if reason, _ := providers.ClassifyClose(pr.Labels); reason != "" {
			return 1
		}
		return 0
	}
	slices.SortFunc(prs, func(a, b providers.CuratedIssue) int {
		return cmp.Or(cmp.Compare(permanent(b), permanent(a)), cmp.Compare(b.Number, a.Number))
	})
	return prs
}

// record is one known cause the finding may repeat.
type record struct {
	candidate samecause.Candidate
	related   providers.RelatedEntry // Number set for a PR, Path for a merged entry
	refs      []string               // identity refs of every resource the record names
	rejected  bool                   // a PR closed without merging
	seen      time.Time              // when an unfiled cause was recorded
}

// identityRefs drops the empty refs and reduces the rest to what they are compared by. The
// forge publishes no email address, so a name that holds one is compared as it was written.
func identityRefs(refs ...string) []string {
	var out []string
	for _, r := range refs {
		if r != "" {
			out = append(out, redact.Emails(providers.ResourceIdentityRef(r)))
		}
	}
	return out
}

// sharedResource reports whether refs name a resource of the finding, in either role.
func sharedResource(inv providers.Investigation) func(refs []string) bool {
	mine := identityRefs(normalizeResource(inv.Resource), normalizeResource(inv.AlertResource))
	return func(refs []string) bool {
		return slices.ContainsFunc(refs, func(r string) bool { return slices.Contains(mine, r) })
	}
}

// prRecord is pr as a record, when it shares a resource with the finding or carries its
// fingerprint fp. marked reports whether pr carries an identity marker.
func prRecord(pr providers.CuratedIssue, fp string, shares func([]string) bool) (r record, marked, ok bool) {
	id, marked := providers.ParseIdentityMarker(pr.Body)
	refs := identityRefs(id.Resource, id.AlertResource)
	if !shares(refs) && (fp == "" || providers.ParseFingerprintMarker(pr.Body) != fp) {
		return record{}, marked, false
	}
	cause := id.Cause
	if !marked || cause == "" {
		cause = pr.Title // drafted before the marker existed
	}
	return record{
		// Never "none", and no entry path: those end in ".md".
		candidate: samecause.Candidate{ID: "pr-" + strconv.Itoa(pr.Number), Resource: id.Resource,
			AlertResource: id.AlertResource, Title: pr.Title, Cause: cause},
		related: providers.RelatedEntry{Number: pr.Number, Title: pr.Title, Resource: id.Resource},
		refs:    refs,
	}, marked, true
}

// records returns at most maxCandidates live records that share a resource with the
// finding, in either role, or carry its fingerprint fp: merged entries first, then the
// newest open PRs.
func (c *Curator) records(inv providers.Investigation, fp string, prs []providers.CuratedIssue) []record {
	shares := sharedResource(inv)
	out := c.mergedRecords(inv, fp, shares)

	prs = slices.Clone(prs)
	slices.SortFunc(prs, func(a, b providers.CuratedIssue) int { return cmp.Compare(b.Number, a.Number) })
	for _, pr := range prs {
		if r, _, ok := prRecord(pr, fp, shares); ok {
			out = append(out, r)
		}
	}
	return out[:min(len(out), maxCandidates)]
}

// rejectedRecords returns at most maxCandidates of the rejected PRs that match the
// finding the same way, keeping the order of rejections.
func (c *Curator) rejectedRecords(inv providers.Investigation, fp string, prs []providers.CuratedIssue) []record {
	shares := sharedResource(inv)
	var out []record
	for _, pr := range prs {
		// A closed PR with no marker says nothing sure about a cause: it blocks nothing.
		if r, marked, ok := prRecord(pr, fp, shares); ok && marked {
			r.rejected = true
			out = append(out, r)
		}
	}
	return out[:min(len(out), maxCandidates)]
}

// unfiledRecords returns at most maxCandidates of the unfiled causes of the last
// outcome.UnfiledWindow that share a resource with the finding, newest first.
func (c *Curator) unfiledRecords(inv providers.Investigation, now time.Time) []record {
	shares := sharedResource(inv)
	unfiled := slices.Clone(c.Unfiled.UnfiledSince(now.Add(-outcome.UnfiledWindow)))
	slices.SortStableFunc(unfiled, func(a, b outcome.Unfiled) int { return b.At.Compare(a.At) })
	var out []record
	for i, u := range unfiled {
		if len(out) == maxCandidates {
			break
		}
		if !shares(identityRefs(u.Resource, u.AlertResource)) {
			continue
		}
		out = append(out, record{
			candidate: samecause.Candidate{ID: "unfiled-" + strconv.Itoa(i), Resource: u.Resource,
				AlertResource: u.AlertResource, Cause: u.Cause},
			seen: u.At,
		})
	}
	return out
}

// mergedRecords are the catalog's own live entries that match. The one carrying the
// finding's fingerprint leads, then the newest, so the cap drops the least likely.
func (c *Curator) mergedRecords(inv providers.Investigation, fp string, shares func([]string) bool) []record {
	lister, ok := c.Catalog.(entryLister)
	if !ok {
		return nil
	}
	sameFP := func(e catalog.Entry) int {
		if fp != "" && e.Fingerprint == fp {
			return 1
		}
		return 0
	}
	entries := slices.Clone(lister.Entries())
	slices.SortStableFunc(entries, func(a, b catalog.Entry) int {
		return cmp.Or(cmp.Compare(sameFP(b), sameFP(a)), cmp.Compare(b.Timestamp, a.Timestamp), cmp.Compare(a.Path, b.Path))
	})
	var out []record
	for _, e := range entries {
		if e.Commons || e.Status == "retired" || e.Status == "draft" || !e.InScope(inv.Environment, inv.Cluster) {
			continue
		}
		refs := identityRefs(append([]string{e.Resource, e.AlertResource}, e.AffectedResources...)...)
		if !shares(refs) && sameFP(e) == 0 {
			continue
		}
		out = append(out, record{
			candidate: samecause.Candidate{ID: e.Path, Resource: e.Resource, AlertResource: e.AlertResource,
				Title: e.Title, Cause: cmp.Or(e.Description, e.Title)},
			related: providers.RelatedEntry{Path: e.Path, Title: e.Title, Resource: e.Resource},
			refs:    refs,
		})
	}
	return out
}
