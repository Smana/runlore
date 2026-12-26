// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"cmp"
	"slices"
	"strconv"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

// maxCandidates bounds the records one comparison is shown.
const maxCandidates = 8

// entryLister is the optional catalog surface the by-cause path reads merged entries
// from (implemented by *catalog.Catalog).
type entryLister interface {
	Entries() []catalog.Entry
}

// record is one known cause the finding may repeat.
type record struct {
	candidate samecause.Candidate
	related   providers.RelatedEntry // Number set for an open PR, Path for a merged entry
	refs      []string               // identity refs of every resource the record names
}

// identityRefs drops the empty refs and reduces the rest to what they are compared by.
func identityRefs(refs ...string) []string {
	var out []string
	for _, r := range refs {
		if r != "" {
			out = append(out, providers.ResourceIdentityRef(r))
		}
	}
	return out
}

// records returns at most maxCandidates records that share a resource with the finding,
// in either role, or carry its fingerprint fp: merged entries first, then the newest
// open PRs.
func (c *Curator) records(inv providers.Investigation, fp string, prs []providers.CuratedIssue) []record {
	mine := identityRefs(normalizeResource(inv.Resource), normalizeResource(inv.AlertResource))
	shares := func(refs []string) bool {
		return slices.ContainsFunc(refs, func(r string) bool { return slices.Contains(mine, r) })
	}
	out := c.mergedRecords(fp, shares)

	prs = slices.Clone(prs)
	slices.SortFunc(prs, func(a, b providers.CuratedIssue) int { return cmp.Compare(b.Number, a.Number) })
	for _, pr := range prs {
		id, marked := providers.ParseIdentityMarker(pr.Body)
		refs := identityRefs(id.Resource, id.AlertResource)
		if !shares(refs) && (fp == "" || providers.ParseFingerprintMarker(pr.Body) != fp) {
			continue
		}
		cause := id.Cause
		if !marked || cause == "" {
			cause = pr.Title // drafted before the marker existed
		}
		out = append(out, record{
			// Never "none", and no entry path: those end in ".md".
			candidate: samecause.Candidate{ID: "pr-" + strconv.Itoa(pr.Number), Resource: id.Resource,
				AlertResource: id.AlertResource, Title: pr.Title, Cause: cause},
			related: providers.RelatedEntry{Number: pr.Number, Title: pr.Title, Resource: id.Resource},
			refs:    refs,
		})
	}
	return out[:min(len(out), maxCandidates)]
}

// mergedRecords are the catalog's own live entries that match. The one carrying the
// finding's fingerprint leads, then the newest, so the cap drops the least likely.
func (c *Curator) mergedRecords(fp string, shares func([]string) bool) []record {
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
		if e.Commons || e.Status == "retired" || e.Status == "draft" {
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
