// SPDX-License-Identifier: Apache-2.0

// Package catalog loads and searches an OKF knowledge catalog (a directory of
// markdown files with YAML frontmatter) — the read half of RunLore's Learn pillar.
package catalog

import (
	"slices"
	"time"
)

// ParseEntryDate parses an OKF entry date: RFC3339 or bare date (2006-01-02).
// Empty input returns the zero time and ok=false, distinct from malformed. It is
// the single date grammar shared by kbvalidate (advisory warnings) and recall
// (age down-weighting), so both accept exactly the same values.
func ParseEntryDate(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// Entry is one OKF knowledge entry.
type Entry struct {
	Type        string // frontmatter: type (Playbook, Incident, …)
	Title       string // frontmatter: title
	Description string // frontmatter: description
	Resource    string // frontmatter: resource — the affected resource (where the fault was found)
	// AlertResource is frontmatter: alert_resource — the resource the ORIGINATING ALERT
	// fired on, when it differs from Resource. Empty on hand-written entries and on every
	// entry curated before this field existed; the structural gate treats it as an
	// ADDITIONAL way to agree, never a replacement, so those entries behave exactly as before.
	AlertResource string
	// AffectedResources is frontmatter: affected_resources — further resources the
	// same cause affects. Indexed for search; recall's structural gate does not read it.
	AffectedResources []string
	// Environments is frontmatter: environments — optional scope filter restricting
	// the entry to clusters whose registry environment matches one of these values
	// (exact, case-sensitive). Empty means all environments.
	Environments []string
	// Clusters is frontmatter: clusters — optional scope filter restricting the
	// entry to clusters whose registry name matches one of these values (exact,
	// case-sensitive). Empty means all clusters.
	Clusters    []string
	Tags        []string // frontmatter: tags
	Timestamp   string   // frontmatter: timestamp (OKF-recommended, RFC3339; "" when absent)
	Fingerprint string   // frontmatter: fingerprint (curator.DupFingerprint identity; "" on hand-written entries)
	// Status is frontmatter: status — the entry's lifecycle state ("", "active",
	// "retired", "draft", or any foreign value). Recall treats anything other than
	// retired/draft as active (OKF §9: consumers tolerate unknown vocabulary), so
	// absent-or-unknown behaves exactly as before the field existed.
	Status string
	// LastValidated is frontmatter: last_validated — when a human last confirmed the
	// entry still works (date or RFC3339; "" when absent). Kept as the raw string,
	// like Timestamp: the loader stays tolerant, consumers parse.
	LastValidated string
	Body          string // markdown body (after frontmatter)
	Path          string // file path relative to the bundle root
	// Commons marks an entry loaded from the shared upstream catalog
	// (catalog.commons) rather than the operator's own KB.
	//
	// It is provenance, and it is load-bearing in three places: search orders a
	// user's own entry ABOVE a commons entry at equal score, the curator refuses
	// to write into the commons root, and every surface that shows the entry says
	// where it came from — an on-call must never mistake shipped generic advice
	// for their platform's recorded truth.
	//
	// False for every entry loaded the original way, so a deployment without a
	// commons root behaves exactly as before.
	Commons bool
}

// InScope reports whether the entry applies to the given environment and
// cluster. An empty Environments or Clusters list imposes no restriction on
// that dimension; a non-empty list requires an exact, case-sensitive match
// against a non-empty value.
func (e Entry) InScope(environment, cluster string) bool {
	if len(e.Environments) > 0 && (environment == "" || !slices.Contains(e.Environments, environment)) {
		return false
	}
	if len(e.Clusters) > 0 && (cluster == "" || !slices.Contains(e.Clusters, cluster)) {
		return false
	}
	return true
}
