// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"regexp"
	"slices"
	"strings"
)

// Risk says what a reader must know before following a suggestion.
type Risk int

const (
	// RiskUnknown carries no label.
	RiskUnknown Risk = iota
	// RiskReversible means the operation is in Ops and marked reversible.
	RiskReversible
	// RiskDataLoss means the text mentions something that can lose data.
	RiskDataLoss
)

// SuggestionRisk classifies a suggestion from its operation and its text. Data loss wins
// over a reversible operation. The text check reads words, not intent: where it cannot
// tell, it warns.
func SuggestionRisk(op, text string) Risk {
	if mentionsDataLoss(text) {
		return RiskDataLoss
	}
	if Ops[op].Reversible {
		return RiskReversible
	}
	return RiskUnknown
}

// Label is the suffix every renderer shows, empty for RiskUnknown.
func (r Risk) Label() string {
	switch r {
	case RiskReversible:
		return " (reversible)"
	case RiskDataLoss:
		return " ⚠️ may lose data, check first"
	default:
		return ""
	}
}

var (
	wordRe = regexp.MustCompile(`[a-z0-9']+`)

	// lossCommandRe matches the commands whose danger no single word shows.
	lossCommandRe = regexp.MustCompile(`\b(?:dd\s[^\n]*\bof=|reset\s+--hard\b|push\s+(?:\S+\s+){0,3}-f\b|` +
		`etcdctl\s+del\b|(?:helm|flux)\s+uninstall\b|s3\s+rb\b|terminate-[a-z])`)

	// lossWords are the forms that read as an instruction wherever they appear. The past
	// participles are in lossParticiples, because "the deleted pod" instructs nobody.
	lossWords = wordSet("delete deletes deleting deletion deletions drop drops dropping wipe wipes wiping " +
		"purge purges purging truncate truncates truncating prune prunes pruning format formats formatting " +
		"reformat reformats reformatting force forces forcing destroy destroys destroying " +
		"rm mkfs wipefs shred flushall flushdb")
	lossParticiples = wordSet("deleted dropped wiped purged truncated pruned formatted reformatted forced destroyed")

	// removalWords lose data only when what they act on holds some: "remove the backups", but
	// not "remove the memory limit". The object ends at the first linkWord.
	removalWords = wordSet("remove removes removing clear clears clearing empty empties emptying erase erases " +
		"erasing clean cleans cleaning overwrite overwrites overwriting reset resets resetting " +
		"recreate recreates recreating")
	removalParticiples = wordSet("removed cleared emptied erased cleaned overwritten recreated")
	dataWords          = wordSet("backup backups data database databases db disk disks volume volumes pvc pvcs pv pvs " +
		"persistentvolume persistentvolumes persistentvolumeclaim persistentvolumeclaims bucket buckets " +
		"snapshot snapshots dump dumps wal file files directory folder table tables schema index indexes " +
		"queue queues topic topics log logs storage history archive archives")
	linkWords = wordSet("from on in of for to with by at and or then so that which when if")

	negators = []string{"not", "never", "don't", "without", "avoid", "avoiding", "instead of", "rather than",
		"no need to", "cannot", "can't", "shouldn't", "mustn't"}
	// fillers may sit between a negator and its verb: "never ever force-delete".
	fillers = wordSet("ever manually blindly just simply yet directly safely force forcibly be")
)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// sentence is a lowercased text split into words.
type sentence struct {
	text  string
	words []string
	at    [][]int
}

// word returns the i-th word, or "" outside the text.
func (s sentence) word(i int) string {
	if i < 0 || i >= len(s.words) {
		return ""
	}
	return s.words[i]
}

// joined reports whether words i and i+1 belong to one clause: no punctuation between them.
func (s sentence) joined(i int) bool {
	if i < 0 || i+1 >= len(s.words) {
		return false
	}
	return !strings.ContainsAny(s.text[s.at[i][1]:s.at[i+1][0]], ".,;:!?\n")
}

func (s sentence) before(i int) string {
	if !s.joined(i - 1) {
		return ""
	}
	return s.words[i-1]
}

func (s sentence) after(i int) string {
	if !s.joined(i) {
		return ""
	}
	return s.words[i+1]
}

// flag reports whether word i is written as a long flag, like --rm.
func (s sentence) flag(i int) bool { return strings.HasSuffix(s.text[:s.at[i][0]], "--") }

// negated reports whether the verb starting at word i is one the text says not to do.
func (s sentence) negated(i int) bool {
	for fillers[s.before(i)] {
		i--
	}
	prev := s.before(i)
	two := s.before(i-1) + " " + prev
	three := s.before(i-2) + " " + two
	return slices.ContainsFunc(negators, func(n string) bool { return n == prev || n == two || n == three }) &&
		// "why not delete it?" proposes the deletion.
		two != "why not"
}

// maxObjectWords bounds how far from its verb the thing acted on is looked for.
const maxObjectWords = 6

// actsOnData reports whether the object of the verb at word i holds data.
func (s sentence) actsOnData(i int) bool {
	for n := 0; n < maxObjectWords && s.joined(i); n++ {
		i++
		if linkWords[s.words[i]] {
			return false
		}
		if dataWords[s.words[i]] {
			return true
		}
	}
	return false
}

// dataBefore reports whether something that holds data comes just before word i.
func (s sentence) dataBefore(i int) bool {
	for n := 0; n < maxObjectWords && s.joined(i-1); n++ {
		i--
		if dataWords[s.words[i]] {
			return true
		}
	}
	return false
}

func mentionsDataLoss(text string) bool {
	s := sentence{text: strings.ReplaceAll(strings.ToLower(text), "’", "'")}
	if lossCommandRe.MatchString(s.text) {
		return true
	}
	s.at = wordRe.FindAllStringIndex(s.text, -1)
	for _, m := range s.at {
		s.words = append(s.words, strings.Trim(s.text[m[0]:m[1]], "'"))
	}
	for i, w := range s.words {
		start := i
		switch {
		case removalWords[w]:
			if !s.actsOnData(i) {
				continue
			}
		case removalParticiples[w]:
			// "the volume can be removed": the object comes first.
			if start = i - 1; s.before(i) != "be" || !s.dataBefore(start) {
				continue
			}
		case lossParticiples[w]:
			// Only "be deleted", "get (safely) deleted": something still to be done.
			start = i - 1
			if strings.HasSuffix(s.before(i), "ly") || fillers[s.before(i)] && s.before(i) != "be" {
				start--
			}
			if !slices.Contains([]string{"be", "get", "getting", "got"}, s.word(start)) || !s.joined(start) {
				continue
			}
		case !lossWords[w], describes(s, i):
			continue
		}
		if !s.negated(start) {
			return true
		}
	}
	return false
}

// describes reports the uses of a loss word that propose no loss: a noun ("the drop",
// "log format"), a flag, a compound, or what a network does to packets.
func describes(s sentence, i int) bool {
	prev, next := s.before(i), s.after(i)
	switch s.words[i] {
	case "rm":
		return s.flag(i)
	case "format", "formats":
		return s.flag(i) || next == "of" || next == "is" || next == "string" || next == "version" ||
			wordSet("a an the this that its in of log logs output json yaml date time timestamp wire new old same " +
				"wrong expected unsupported invalid okf message file image manifest data text line plain")[prev]
	case "drop", "drops", "dropping":
		if wordSet("in down below under to by")[next] || wordSet("a an the this that packet packets connection traffic " +
			"sudden sharp throughput rate")[prev] {
			return true
		}
		// "drops packets" is what a policy does; "drop the requests table" is not.
		j := i
		if next == "the" {
			j++
		}
		return wordSet("packet packets traffic connection connections request requests")[s.after(j)] &&
			!wordSet("table database schema column index")[s.after(j+1)]
	case "deletion":
		if prev == "for" { // "marks it for deletion" tells what happened, "mark it" what to do
			return slices.Contains(s.words[max(0, i-5):i], "marks") || slices.Contains(s.words[max(0, i-5):i], "marked")
		}
		return next == "protection" || next == "policy" || next == "timestamp"
	case "force", "forces", "forcing":
		// Asking a controller to look again changes nothing by itself.
		j := i
		if next == "a" || next == "the" {
			j++
		}
		return wordSet("reconcile reconciles reconciliation sync resync refresh")[s.after(j)]
	}
	return false
}
