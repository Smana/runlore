// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/Smana/runlore/internal/untrusted"
)

// Facts is what the review and the loop established about one cause.
type Facts struct {
	FailureSeen, LinkSeen bool
	Cited, Traced         int
	BlamesChange          bool // the cause names a change
	ChangeRead            bool // and its diff was read
	DependsOnGap          bool
}

// Score turns facts into a confidence. It is the only place that does.
func (f Facts) Score() float64 {
	// Whole percents, so that 0.9 - 0.2 is exactly 0.7.
	var score int
	switch {
	case f.FailureSeen && f.LinkSeen:
		score = 90
	case f.LinkSeen:
		score = 60
	case f.FailureSeen:
		score = 50
	default:
		score = 30
	}
	if f.BlamesChange && !f.ChangeRead {
		score = min(score, 50)
	}
	if missing := f.Cited - f.Traced; missing > 0 {
		score -= 10
		if 2*missing >= f.Cited {
			score = min(score, 50)
		}
	}
	if f.DependsOnGap {
		score -= 20
	}
	return float64(max(score, 10)) / 100
}

// String is the facts in one line, as a finding shows them.
func (f Facts) String() string {
	seen := func(what string, ok bool) string {
		if ok {
			return what + " seen"
		}
		return what + " not seen"
	}
	parts := []string{seen("failure", f.FailureSeen), seen("link", f.LinkSeen)}
	if f.Cited > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d citations found", f.Traced, f.Cited))
	}
	if f.BlamesChange && !f.ChangeRead {
		parts = append(parts, "change not read")
	}
	if f.DependsOnGap {
		parts = append(parts, "depends on a gap")
	}
	return strings.Join(parts, ", ")
}

// yes reads one of the review's answers. Anything but a literal true is "no".
func yes(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "true" }

// gapNumbers reads the gaps a cause depends on: the whole numbers that name one of n
// gaps, in order. Anything else is ignored.
func gapNumbers(raw json.RawMessage, n int) []int {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []int
	for _, item := range items {
		var v *float64
		if json.Unmarshal(item, &v) == nil && v != nil && *v >= 0 && *v < float64(n) && *v == math.Trunc(*v) {
			out = append(out, int(*v))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// changeResult is what one call of a tool that shows changes answered.
type changeResult struct{ tool, text string }

const cloudChangesTool = "cloud_what_changed"

// isChangeTool reports whether a tool's result can hold a change itself: the diff of a
// commit, or a call to the cloud's API, which has no diff beyond its own line.
func isChangeTool(name string) bool {
	return name == "what_changed" || name == "source_diff" || name == cloudChangesTool
}

// noChangeRE matches a change_ref that says there is no change to blame.
var noChangeRE = regexp.MustCompile(`(?i)^\W*(?:no|none|not|n/a|null|nil|unknown)\b`)

// blamesChange reports whether ref names a change.
func blamesChange(ref string) bool {
	return strings.TrimSpace(ref) != "" && !noChangeRE.MatchString(ref)
}

var (
	// diffHeaderRE is the line a change starts on: what_changed's "<engine> <Kind>/<name>
	// … from..to" and source_diff's "source diff from..to". Patch lines are prefixed, so
	// they do not match.
	diffHeaderRE = regexp.MustCompile(`^(?:source diff |\w+ ([A-Za-z]+/\S+) )`)
	revRangeRE   = regexp.MustCompile(`([^\s.]\S*?)?\.\.\.?([^\s.]\S*)`)
	commitLineRE = regexp.MustCompile(`^  ([0-9a-f]{7,40}) \d{4}-`)
)

// shownChange is one change as a diff tool showed it.
type shownChange struct {
	object string   // "Kind/name" of the GitOps object; empty for source_diff
	revs   []string // the revision it goes to, and the commits listed under it
	files  []string // the files whose patch was shown
	values []string // the versions and other telling values on the lines the patches change
}

// shownChanges splits a diff tool's result into its changes.
func shownChanges(result string) []shownChange {
	var out []shownChange
	for _, line := range strings.Split(untrusted.Unwrap(result), "\n") {
		if header := diffHeaderRE.FindStringSubmatch(line); header != nil {
			if m := revRangeRE.FindStringSubmatch(line); m != nil {
				rev := strings.TrimRight(m[2], ":,;)")
				rev = rev[strings.LastIndexByte(rev, ':')+1:]
				out = append(out, shownChange{object: header[1], revs: []string{rev}})
				continue
			}
		}
		if len(out) == 0 {
			continue
		}
		cur := &out[len(out)-1]
		if m := commitLineRE.FindStringSubmatch(line); m != nil {
			cur.revs = append(cur.revs, m[1])
		}
		line = strings.TrimSpace(line)
		if path, ok := strings.CutPrefix(line, "--- "); ok {
			cur.files = append(cur.files, strings.TrimPrefix(path, "a/"))
		} else if len(cur.files) > 0 && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")) {
			for _, v := range words(line[1:]) {
				if hasDigitRE.MatchString(v) && telling(v) {
					cur.values = append(cur.values, v)
				}
			}
		}
	}
	return out
}

// minNameLen keeps a short revision or file name ("v1", "a") from matching by accident.
const minNameLen = 5

var (
	hasDigitRE = regexp.MustCompile(`\d`)
	// commonValueRE matches values that many unrelated changes share: dates and regions.
	commonValueRE = regexp.MustCompile(`^(?:\d{4}-\d{2}-\d{2}|[a-z]{2,}(?:-[a-z]+)+-?\d[a-z]?)$`)
	innerUpperRE  = regexp.MustCompile(`[a-z][A-Z]`)
)

// words splits free text or a line of a patch into its words, a path or an image into its parts.
func words(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(" \t\n\"'`()[]{},;=/@:", r) })
}

// telling reports whether a word is particular enough for a match on it to mean something:
// a version, an identifier, a dashed name or an API call, but no plain word.
func telling(w string) bool {
	return len(w) >= minNameLen && !commonValueRE.MatchString(w) &&
		(hasDigitRE.MatchString(w) || innerUpperRE.MatchString(w) || strings.ContainsAny(w, "-."))
}

// cloudTypeRE matches a resource type, which every event on such a resource shares.
var cloudTypeRE = regexp.MustCompile(`\w+(?:::\w+)+`)

// namesCloudCall reports whether ref names a call, or the resource of a call, that a
// cloud_what_changed result lists.
func namesCloudCall(ref, result string) bool {
	listed := map[string]bool{}
	for _, w := range words(cloudTypeRE.ReplaceAllString(untrusted.Unwrap(result), " ")) {
		listed[strings.Trim(w, ".-")] = true
	}
	return slices.ContainsFunc(words(cloudTypeRE.ReplaceAllString(ref, " ")), func(w string) bool {
		w = strings.Trim(w, ".-")
		return telling(w) && listed[w]
	})
}

// namesObject reports whether ref holds object, "Kind/name", as a whole name. The model
// also writes it "Kind name" and "Kind namespace/name".
func namesObject(lowerRef, object string) bool {
	if object == "" {
		return false
	}
	kind, name, _ := strings.Cut(strings.ToLower(object), "/")
	re, err := regexp.Compile(`(?:^|[^\w.-])` + regexp.QuoteMeta(kind) + "[\\s/:`\"']+(?:[\\w.-]+/)?" +
		regexp.QuoteMeta(name) + `(?:$|[^\w-])`)
	return err == nil && re.MatchString(lowerRef)
}

// changeRead reports whether a tool showed the change that ref names. The model writes
// ref freely, so a diff is recognised by its object, its revision, one of its commits, one
// of its files or a value it changes, and a cloud change by its call or its resource.
func changeRead(ref string, results []changeResult) bool {
	lower := strings.ToLower(ref)
	names := func(s string) bool { return len(s) >= minNameLen && matchesRevToken(lower, s) }
	refWords := words(ref)
	for _, result := range results {
		if result.tool == cloudChangesTool {
			if namesCloudCall(ref, result.text) {
				return true
			}
			continue
		}
		for _, ch := range shownChanges(result.text) {
			if len(ch.files) > 0 && (namesObject(lower, ch.object) ||
				slices.ContainsFunc(ch.revs, names) || slices.ContainsFunc(ch.files, names) ||
				slices.ContainsFunc(ch.values, func(v string) bool { return slices.Contains(refWords, v) })) {
				return true
			}
		}
	}
	return false
}
