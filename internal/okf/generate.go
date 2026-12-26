// SPDX-License-Identifier: Apache-2.0

package okf

// This file generates the reserved index.md and log.md from the loaded entries. Each file holds one
// block between two marker lines; only that block is ever replaced, so hand-written text around it
// is the owner's. Entry PRs do not touch either file: when every PR appended to both, merging one
// made all the others conflict.
//
// Every string rendered here is model-written, chat-written or PR-written. None of it may add a
// line (so it cannot forge a marker), open a comment or HTML tag, or take over the entry's link.

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/catalog"
)

const (
	generatedStart = "<!-- runlore:generated:start -->"
	generatedEnd   = "<!-- runlore:generated:end -->"
)

// BuildIndex replaces the generated block of index.md with one line per entry, grouped
// by type and sorted by title. ok is false, and existing comes back untouched, when the
// file has no block: its layout belongs to the owner. The same holds for a file whose
// markers do not make exactly one block. Commons and retired entries are left out.
func BuildIndex(existing []byte, entries []catalog.Entry) (out []byte, ok bool) {
	sections := map[string][]catalog.Entry{}
	for _, e := range listed(entries) {
		heading := "Other"
		if t := inlineText(e.Type); t != "" {
			heading = t + "s"
		}
		sections[heading] = append(sections[heading], e)
	}
	var b strings.Builder
	for _, heading := range slices.Sorted(maps.Keys(sections)) {
		_, _ = fmt.Fprintf(&b, "\n## %s\n\n", heading)
		for _, e := range sections[heading] {
			_, _ = fmt.Fprintf(&b, "- %s", entryLink(e))
			if d := inlineText(e.Description); d != "" {
				_, _ = fmt.Fprintf(&b, " — %s", d)
			}
			b.WriteByte('\n')
		}
	}
	return replaceBlock(existing, b.String())
}

// BuildLog does the same for log.md: one line per dated entry, newest day first. An entry
// is dated by its frontmatter timestamp; one without a readable date is left out.
func BuildLog(existing []byte, entries []catalog.Entry) (out []byte, ok bool) {
	days := map[string][]catalog.Entry{}
	for _, e := range listed(entries) {
		if day := entryDay(e.Timestamp); day != "" {
			days[day] = append(days[day], e)
		}
	}
	var b strings.Builder
	sorted := slices.Sorted(maps.Keys(days))
	slices.Reverse(sorted)
	for _, day := range sorted {
		_, _ = fmt.Fprintf(&b, "\n## %s\n\n", day)
		for _, e := range days[day] {
			_, _ = fmt.Fprintf(&b, "* **Creation**: Added %s.\n", entryLink(e))
		}
	}
	return replaceBlock(existing, b.String())
}

// HasGeneratedMarkers reports whether existing holds a marker line, well-formed block or not.
// With a false ok from BuildIndex or BuildLog it tells a broken block from no block at all.
func HasGeneratedMarkers(existing []byte) bool {
	starts, ends := markerLines(existing)
	return len(starts)+len(ends) > 0
}

// AppendGeneratedBlock adds an empty generated block to the end of a file that has no marker
// line. A file that has one comes back untouched: a second block would make neither usable.
func AppendGeneratedBlock(existing []byte) []byte {
	if HasGeneratedMarkers(existing) {
		return existing
	}
	return AppendBlock(existing, generatedStart+"\n"+generatedEnd)
}

// span is one line of a file: it starts at from, and the next line starts at to.
type span struct{ from, to int }

// markerLines finds the lines that are a marker and nothing else, so one quoted in prose is not.
func markerLines(b []byte) (starts, ends []span) {
	from := 0
	for line := range bytes.Lines(b) {
		s := span{from, from + len(line)}
		from = s.to
		switch string(bytes.TrimSpace(line)) {
		case generatedStart:
			starts = append(starts, s)
		case generatedEnd:
			ends = append(ends, s)
		}
	}
	return starts, ends
}

// replaceBlock puts body, and a blank line after it, between the two marker lines of existing.
func replaceBlock(existing []byte, body string) ([]byte, bool) {
	starts, ends := markerLines(existing)
	if len(starts) != 1 || len(ends) != 1 || starts[0].from > ends[0].from {
		return existing, false
	}
	if body == "" {
		body = "\n"
	} else {
		body += "\n"
	}
	return slices.Concat(existing[:starts[0].to], []byte(body), existing[ends[0].from:]), true
}

// listed is the entries the generated files name, sorted by title then path.
func listed(entries []catalog.Entry) []catalog.Entry {
	out := slices.DeleteFunc(slices.Clone(entries), func(e catalog.Entry) bool {
		return e.Commons || strings.EqualFold(strings.TrimSpace(e.Status), "retired")
	})
	slices.SortFunc(out, func(a, b catalog.Entry) int {
		return cmp.Or(strings.Compare(a.Title, b.Title), strings.Compare(a.Path, b.Path))
	})
	return out
}

// entryDay is the UTC day of an RFC3339 or bare-date timestamp, "" for anything else.
func entryDay(timestamp string) string {
	if t, err := time.Parse(time.RFC3339, timestamp); err == nil {
		return t.UTC().Format(time.DateOnly)
	}
	if t, err := time.Parse(time.DateOnly, timestamp); err == nil {
		return t.Format(time.DateOnly)
	}
	return ""
}

// entryLink is the markdown link to an entry, relative to the bundle root. The destination is
// percent-encoded: a file name with a space, a parenthesis or a newline stays inside it.
func entryLink(e catalog.Entry) string {
	title := inlineText(e.Title)
	if title == "" {
		title = inlineText(e.Path)
	}
	return fmt.Sprintf("[%s](%s)", title, (&url.URL{Path: e.Path}).String())
}

// inlineEscaper escapes what lets text act as markup on its line. A bracket closes a link label
// early (`boom](https://evil.example) x` became a link to the attacker) or opens a link or image; a
// backtick opens a code span that can swallow the link's own "]("; "<" opens a tag or a comment.
// Backslash is in the set so that the escapes added here are not themselves escaped away.
var inlineEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, "`", "\\`", `<`, `&lt;`)

// inlineText prepares untrusted text for one line of a generated file. It escapes rather than
// strips, so a reader still sees what the entry is called.
func inlineText(s string) string { return inlineEscaper.Replace(strings.Join(strings.Fields(s), " ")) }
