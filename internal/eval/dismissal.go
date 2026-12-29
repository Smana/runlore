// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"regexp"
	"strings"
)

var (
	// sentenceBreak ends a statement; "2.8.5" and "values.yaml" do not, as no space follows.
	sentenceBreak = regexp.MustCompile(`[.;!?:]\s+|\n`)
	// contrast separates what one sentence says about two things: "X broke it, but Y is
	// unrelated" dismisses Y alone.
	contrast = regexp.MustCompile(`,?\s+(?:while|whereas|although|though|but)\s+|,\s+(?:and|so)\s+`)
	// dismissal says that the thing it follows, or that follows it, is not the cause.
	dismissal = regexp.MustCompile(`\bunrelated\b|\bnot related\b|\bno relation\b` +
		`|\bcoincidental\b|\ba coincidence\b` +
		`|\b(?:is|are|was|were) ruled out\b|\brul(?:es|ing) out\b` +
		`|\b(?:is|are|was|were) not the (?:root )?cause\b` +
		`|\bha(?:s|ve|d) no (?:[\w-]+ ){0,3}(?:dependency|relation|relationship|bearing|effect|impact|connection|link)\b`)
	// notDismissal takes a dismissal back: "not unrelated", "cannot rule out".
	notDismissal = regexp.MustCompile(`\b(?:not|never|hardly|isn't|wasn't|cannot be|can't be) (?:unrelated|coincidental|a coincidence|ruled out)\b`)
	// leadingDismissal is a fragment that only finishes the statement before it.
	leadingDismissal = regexp.MustCompile(`^(?:(?:it )?(?:is|are|was|were) )?(?:` + dismissal.String() + `)`)
)

// blames reports whether text, already lower-cased, names suspect as a cause: at least
// one of its mentions is not dismissed in the same statement.
//
// It reads wording, so it is strict: a dismissal it does not know counts as a blame. An
// agent still does best to put what it excluded in ruled_out, which is not scored.
func blames(text, suspect string) bool {
	for _, sentence := range sentenceBreak.Split(text, -1) {
		for _, s := range statements(sentence) {
			if strings.Contains(s, suspect) && !dismisses(s, suspect) {
				return true
			}
		}
	}
	return false
}

// statements splits a sentence at its contrasts, except before a fragment that dismisses
// what the previous one named ("the bump is recent, but unrelated").
func statements(sentence string) []string {
	var out []string
	for _, part := range contrast.Split(sentence, -1) {
		if len(out) > 0 && leadingDismissal.MatchString(part) {
			out[len(out)-1] += " " + part
			continue
		}
		out = append(out, part)
	}
	return out
}

func dismisses(statement, suspect string) bool {
	if dismissal.MatchString(notDismissal.ReplaceAllString(statement, "")) {
		return true
	}
	// "not the promo-banner bump", "rather than commerce/promo-banner"
	named := regexp.MustCompile("\\b(?:not|rather than|instead of) (?:(?:the|a|an|caused by|due to|related to|because of|from|by) )*[\"'`]?(?:[\\w-]+/)*" +
		regexp.QuoteMeta(suspect))
	return strings.Count(statement, suspect) == len(named.FindAllString(statement, -1))
}
