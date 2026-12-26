// SPDX-License-Identifier: Apache-2.0

package providers

import "slices"

// The labels that say why a KB PR was closed without merging.
const (
	// LabelAutoClosed marks a PR RunLore closed itself. GitHub's listing does not say
	// who closed a PR, and without the label RunLore reads its own housekeeping as a
	// human "no".
	LabelAutoClosed = "runlore-auto-closed"
	// LabelNeedsWork closes a PR to be revised and resubmitted.
	LabelNeedsWork = "needs-work"
	// LabelNotKBWorthy and LabelWontfix reject a cause for good.
	LabelNotKBWorthy = "not-kb-worthy"
	LabelWontfix     = "wontfix"
)

// ClassifyClose reads a closed, unmerged KB PR's labels: whether the close rejects the
// entry and, when a human said why, the label that did. needs-work wins: it is an
// accept-with-changes. A reject label comes next, so a human can still veto a PR RunLore
// closed. LabelAutoClosed then keeps RunLore's own close from counting. A close with no
// such label rejects with no reason.
func ClassifyClose(labels []string) (reason string, rejects bool) {
	if slices.Contains(labels, LabelNeedsWork) {
		return "", false
	}
	for _, l := range []string{LabelWontfix, LabelNotKBWorthy} {
		if slices.Contains(labels, l) {
			return l, true
		}
	}
	return "", !slices.Contains(labels, LabelAutoClosed)
}
