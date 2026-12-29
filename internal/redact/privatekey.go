// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"cmp"
	"slices"
	"strings"
)

// A private key is often seen in part: a tool shows the newest lines of a log, a diff
// shows a few lines of context, a size limit falls in the middle. What is left has lost
// its BEGIN or its END line, or both, and still gives the key away.

const (
	// A line of a key's body has 64 characters (PEM), 70 (OpenSSH) or 76 (MIME).
	minKeyLine, maxKeyLine = 60, 77
	// maxKeyLines is how far from its marker a key's body is looked for.
	maxKeyLines = 200
	// maxKeyGap is how many lines that are no key may stand between a marker and the
	// body, or inside it: headers, a blank line, another program's log.
	maxKeyGap = 3
	// minKeyWord is the length from which a base64 word next to a key is part of it.
	minKeyWord = 16

	keyMask = "[REDACTED PRIVATE KEY]"
)

// keyPiece is a marker line, or a word of base64 as long as a line of a key.
type keyPiece struct {
	from, to int
	line     int  // lines end at a newline, escaped or not
	marker   bool // -----BEGIN x----- or -----END x-----
	begin    bool
	private  bool // the marker is a private key's
	strong   bool // the word reads as random bytes
}

// keySpan is a part of the text to mask.
type keySpan struct {
	from, to int
	with     string
}

// PrivateKeyLines masks the private keys, whole or in part, in consecutive lines of a
// text. A tool that keeps only some of its lines calls it first, while the lines that
// tell a key from any other base64 are still there. The lines keep their number.
func PrivateKeyLines(lines []string) []string {
	text := strings.Join(lines, "\n")
	masked := maskKeyParts(text)
	if masked == text {
		return lines
	}
	rest := strings.Split(masked, "\n")
	out := make([]string, len(lines))
	for i, l := range lines {
		n := strings.Count(l, "\n") + 1
		out[i], rest = strings.Join(rest[:n], "\n"), rest[n:]
	}
	return out
}

// maskKeyParts masks what is left of a private key, line by line.
func maskKeyParts(s string) string {
	pieces := keyPieces(s)
	var spans []keySpan
	add := func(from, to int) { spans = append(spans, keySpan{from, to, mask}) }
	for i := 0; i < len(pieces); {
		if p := pieces[i]; p.marker {
			if p.private {
				spans = append(spans, keySpan{p.from, p.to, keyMask})
				maskKeyBody(s, pieces, i, add)
			}
			i++
			continue
		}
		end := i + 1
		for end < len(pieces) && !pieces[end].marker && pieces[end].line-pieces[end-1].line <= 1 {
			end++
		}
		maskKeyRun(s, pieces, i, end, add)
		i = end
	}
	return maskSpans(s, spans)
}

// maskKeyBody masks the lines that follow the BEGIN marker pieces[i], or come before the
// END one, whatever their length.
func maskKeyBody(s string, pieces []keyPiece, i int, add func(from, to int)) {
	p, gap := pieces[i], 0
	// see masks the key's word on a line, and tells whether to go on.
	see := func(from, to int) bool {
		if a, b, ok := keyWord(s, from, to); ok {
			add(a, b)
			gap = 0
			return true
		}
		gap++
		return gap <= maxKeyGap
	}
	if p.begin {
		limit := len(s)
		for _, q := range pieces[i+1:] {
			if q.marker {
				limit = q.from
				break
			}
		}
		at := maskWordsAfter(s, p.to, limit, add)
		for n := 0; n < maxKeyLines; n++ {
			from := lineAfter(s, at, limit)
			if from < 0 {
				return
			}
			at = lineEnd(s, from, limit)
			if !see(from, at) {
				return
			}
		}
		return
	}
	limit := 0
	for j := i - 1; j >= 0; j-- {
		if pieces[j].marker {
			limit = pieces[j].to
			break
		}
	}
	at := maskWordsBefore(s, p.from, limit, add)
	for n := 0; n < maxKeyLines; n++ {
		to := lineBefore(s, at, limit)
		if to < 0 {
			return
		}
		at = lineStart(s, to, limit)
		if !see(at, to) {
			return
		}
	}
}

// maskKeyRun masks pieces[i:end], lines of base64 that follow one another, when they are
// a key's: next to its marker, or two in a row that read as random. One alone could be
// any token.
func maskKeyRun(s string, pieces []keyPiece, i, end int, add func(from, to int)) {
	first, last := pieces[i], pieces[end-1]
	key := false
	if i > 0 && first.line-pieces[i-1].line <= maxKeyGap {
		before := pieces[i-1]
		if before.marker && before.begin && !before.private {
			return // a certificate or a public key
		}
		key = key || (before.marker && before.private)
	}
	if end < len(pieces) && pieces[end].line-last.line <= maxKeyGap {
		after := pieces[end]
		if after.marker && !after.begin && !after.private {
			return
		}
		key = key || (after.marker && after.private)
	}
	strong := 0
	for _, p := range pieces[i:end] {
		if p.strong {
			strong++
		}
	}
	// The body's last line is shorter. It may come first, in a log read backwards.
	var tails []keySpan
	tail := func(from, to int) { tails = append(tails, keySpan{from: from, to: to}) }
	maskWordsAfter(s, last.to, len(s), tail)
	maskWordsBefore(s, first.from, 0, tail)
	if from := lineAfter(s, last.to, len(s)); from >= 0 {
		if a, b, ok := keyWord(s, from, lineEnd(s, from, len(s))); ok {
			tail(a, b)
		}
	}
	if to := lineBefore(s, first.from, 0); to >= 0 {
		if a, b, ok := keyWord(s, lineStart(s, to, 0), to); ok {
			tail(a, b)
		}
	}
	for _, t := range tails {
		if t.to-t.from >= minKeyWord {
			strong++
		}
	}
	if !key && strong < 2 {
		return
	}
	for _, p := range pieces[i:end] {
		add(p.from, p.to)
	}
	for _, t := range tails {
		add(t.from, t.to)
	}
}

// keyPieces finds the markers and the long base64 words of s, in order.
func keyPieces(s string) []keyPiece {
	var out []keyPiece
	line := 0
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\n':
			line++
			i++
		case c == '\\':
			for i < len(s) && s[i] == '\\' {
				i++
			}
			if i < len(s) && (s[i] == 'n' || s[i] == 'r' || s[i] == 't') {
				if s[i] == 'n' {
					line++
				}
				i++
			}
		case c == '-' && strings.HasPrefix(s[i:], "-----"):
			if p, ok := keyMarker(s, i); ok {
				p.line = line
				out = append(out, p)
				i = p.to
				continue
			}
			i++
		case isBase64(c) && !isDiffMarker(s, i):
			end := base64End(s, i)
			if n := end - i; n >= minKeyLine && n <= maxKeyLine && wordStarts(s, i) && wordEnds(s, end) {
				if random, hex := looksRandom(s[i:end]); !hex {
					out = append(out, keyPiece{from: i, to: end, line: line, strong: random})
				}
			}
			i = end
		default:
			i++
		}
	}
	return out
}

// keyMarker reads the marker that starts at i.
func keyMarker(s string, i int) (keyPiece, bool) {
	p := keyPiece{from: i, marker: true}
	rest := s[i:min(len(s), i+80)]
	label, begin := strings.CutPrefix(rest, "-----BEGIN ")
	if !begin {
		var end bool
		if label, end = strings.CutPrefix(rest, "-----END "); !end {
			return p, false
		}
	}
	n := strings.IndexFunc(label, func(r rune) bool { return r != ' ' && (r < 'A' || r > 'Z') && (r < '0' || r > '9') })
	if n < 0 || strings.TrimSpace(label[:n]) == "" || !strings.HasPrefix(label[n:], "-----") {
		return p, false
	}
	p.begin, p.private = begin, strings.Contains(label[:n], "PRIVATE KEY")
	p.to = i + len(rest) - len(label) + n + len("-----")
	return p, true
}

// looksRandom tells random bytes in base64 from a path or a name, and reports hex, which
// is a digest.
func looksRandom(word string) (random, hex bool) {
	var upper, lower, digits, slashes int
	hex = true
	for i := range len(word) {
		switch c := word[i]; {
		case c >= 'A' && c <= 'Z':
			upper++
			hex = hex && c <= 'F'
		case c >= 'a' && c <= 'z':
			lower++
			hex = hex && c <= 'f'
		case c >= '0' && c <= '9':
			digits++
		default:
			hex = false
			if c == '/' {
				slashes++
			}
		}
	}
	return upper >= 5 && lower >= 5 && digits >= 3 && slashes <= 6, hex
}

// isKeyWord reports whether a word next to a key can be the rest of it.
func isKeyWord(word string) bool {
	var upper, lower, digits int
	for i := range len(word) {
		switch c := word[i]; {
		case c >= 'A' && c <= 'Z':
			upper = 1
		case c >= 'a' && c <= 'z':
			lower = 1
		case c >= '0' && c <= '9':
			digits = 1
		}
	}
	if len(word) >= minKeyWord {
		return upper+lower+digits >= 2
	}
	return len(word) > 0 && len(word)%4 == 0 && (strings.HasSuffix(word, "=") || upper+lower+digits == 3)
}

// keyWord finds the part of a key that a line holds: its first word, or its last one
// after a log's prefix.
func keyWord(s string, from, to int) (int, int, bool) {
	a := from
	if a < to && isDiffMarker(s, a) {
		a++
	}
	for a < to && isBlank(s[a]) {
		a++
	}
	if b := base64End(s[:to], a); wordEnds(s, b) && isKeyWord(s[a:b]) {
		return a, b, true
	}
	b := to
	for b > a && (isBlank(s[b-1]) || strings.IndexByte("\"'`\\,;)]}", s[b-1]) >= 0) {
		b--
	}
	if a = base64Start(s, b, from); a < b && isDiffMarker(s, a) {
		a++
	}
	return a, b, wordStarts(s, a) && isKeyWord(s[a:b])
}

// maskWordsAfter masks the words of a key written on one line after position at, and
// returns where it stopped.
func maskWordsAfter(s string, at, limit int, add func(from, to int)) int {
	for {
		from := at
		for from < limit && s[from] == ' ' {
			from++
		}
		to := base64End(s[:limit], from)
		if from == at || !wordEnds(s, to) || !isKeyWord(s[from:to]) {
			return at
		}
		add(from, to)
		at = to
	}
}

func maskWordsBefore(s string, at, limit int, add func(from, to int)) int {
	for {
		to := at
		for to > limit && s[to-1] == ' ' {
			to--
		}
		from := base64Start(s, to, limit)
		if to == at || !wordStarts(s, from) || !isKeyWord(s[from:to]) {
			return at
		}
		add(from, to)
		at = from
	}
}

func isBase64(c byte) bool { return isAlnum(c) || c == '+' || c == '/' }

func isBlank(c byte) bool { return c == ' ' || c == '\t' || c == '\r' }

// isDiffMarker reports the "+" of an added line, which is also a base64 character.
func isDiffMarker(s string, i int) bool {
	return (s[i] == '+' || s[i] == '-') && (i == 0 || s[i-1] == '\n')
}

// base64End is the end of the base64 word that starts at i, padding included.
func base64End(s string, i int) int {
	for i < len(s) && isBase64(s[i]) {
		i++
	}
	for n := 0; n < 2 && i < len(s) && s[i] == '='; n++ {
		i++
	}
	return i
}

// base64Start is the start of the base64 word that ends at i, not before limit.
func base64Start(s string, i, limit int) int {
	for n := 0; n < 2 && i > limit && s[i-1] == '='; n++ {
		i--
	}
	for i > limit && isBase64(s[i-1]) {
		i--
	}
	// The "n" of an escaped newline is not the word's.
	if i > 0 && s[i-1] == '\\' && i < len(s) && (s[i] == 'n' || s[i] == 'r' || s[i] == 't') {
		i++
	}
	return i
}

// wordStarts reports whether a word can start at i: not inside a URL, a name or a digest.
func wordStarts(s string, i int) bool {
	if i == 0 || isDiffMarker(s, i-1) || strings.IndexByte(" \t\r\n\"'`([{,;>|\\", s[i-1]) >= 0 {
		return true
	}
	return i > 1 && s[i-2] == '\\' && (s[i-1] == 'n' || s[i-1] == 'r' || s[i-1] == 't')
}

func wordEnds(s string, i int) bool {
	return i == len(s) || strings.IndexByte(" \t\r\n\"'`)]},;<\\", s[i]) >= 0
}

// lineEnd is where the line that holds i ends, before its newline or its escape.
func lineEnd(s string, i, limit int) int {
	for ; i < limit; i++ {
		if s[i] == '\n' {
			return i
		}
		if s[i] == '\\' {
			from := i
			for i < limit && s[i] == '\\' {
				i++
			}
			if i < limit && s[i] == 'n' {
				return from
			}
			i--
		}
	}
	return limit
}

// lineAfter is the start of the line after the one that holds i, -1 without one.
func lineAfter(s string, i, limit int) int {
	i = lineEnd(s, i, limit)
	for i < limit && s[i] == '\\' {
		i++
	}
	if i >= limit {
		return -1
	}
	return i + 1
}

// lineStart is where the line that ends at i starts, after a newline or its escape.
func lineStart(s string, i, limit int) int {
	for ; i > limit; i-- {
		if s[i-1] == '\n' || (s[i-1] == 'n' && i-1 > limit && s[i-2] == '\\') {
			return i
		}
	}
	return limit
}

// lineBefore is the end of the line before the one that holds i, -1 without one.
func lineBefore(s string, i, limit int) int {
	if i = lineStart(s, i, limit); i <= limit {
		return -1
	}
	i--
	for s[i] == 'n' && i > limit && s[i-1] == '\\' || (i > limit && s[i] == '\\' && s[i-1] == '\\') {
		i--
	}
	return i
}

// maskSpans replaces the spans of s, which may overlap.
func maskSpans(s string, spans []keySpan) string {
	if len(spans) == 0 {
		return s
	}
	slices.SortFunc(spans, func(a, b keySpan) int { return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(b.to, a.to)) })
	var b strings.Builder
	done := 0
	for _, sp := range spans {
		if sp.from < done {
			continue // already masked with the span before it
		}
		b.WriteString(s[done:sp.from])
		b.WriteString(sp.with)
		done = sp.to
	}
	b.WriteString(s[done:])
	return b.String()
}
