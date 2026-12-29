// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// The JSON form of a Secret, as `kubectl get -o json` prints it and as it sits
// escaped inside an annotation or a log line.
var (
	jsonSecretKindRE = regexp.MustCompile(`\\*"kind\\*"\s*:\s*\\*"Secret(?:List)?\\*"`)
	jsonSecretListRE = regexp.MustCompile(`\\*"kind\\*"\s*:\s*\\*"SecretList\\*"`)
	jsonKindRE       = regexp.MustCompile(`"kind\\*"\s*:`)
	jsonAPIVersionRE = regexp.MustCompile(`"apiVersion\\*"\s*:`)
	jsonDataRE       = regexp.MustCompile(`(\\*)"(?:data|stringData|binaryData)\\*"\s*:\s*\{`)
)

// jsonSecretData masks the values of the data objects whose parent object is a
// Secret, and returns what it masked. A parent that cannot be found, in truncated
// text, counts as a Secret.
func jsonSecretData(s string) (string, []string) { return jsonData(s, false) }

// jsonData is jsonSecretData. With cut, the text has lost its end: an API object that is
// still open there and has not said its kind counts as a Secret too.
func jsonData(s string, cut bool) (string, []string) {
	if !jsonSecretKindRE.MatchString(s) && (!cut || !jsonAPIVersionRE.MatchString(s)) {
		return s, nil
	}
	list := jsonSecretListRE.MatchString(s)
	var (
		b       strings.Builder
		learned []string
		done    int
		parents = newJSONParents(s, cut)
	)
	for _, loc := range jsonDataRE.FindAllStringSubmatchIndex(s, -1) {
		if loc[0] < done || (!list && !parents.isSecret(loc[0])) {
			continue
		}
		masked, end, values := maskJSONObject(s, loc[1], loc[3]-loc[2])
		b.WriteString(s[done:loc[1]])
		b.WriteString(masked)
		learned = append(learned, values...)
		done = end
	}
	b.WriteString(s[done:])
	return b.String(), learned
}

// jsonParents tells whether the object holding a position is a Secret, for positions
// that only grow, in one pass over the text. Braces are counted without reading
// strings: the text is often not valid JSON.
type jsonParents struct {
	s     string
	kinds [][]int // where the text names a Secret kind
	ends  []int   // for each '{', where its object ends; 0 when the text stops first
	open  []int   // the '{' still open at pos
	pos   int
	// In a text that was cut, where the last API object and the last kind are named.
	cut                   bool
	lastVersion, lastKind int
}

func newJSONParents(s string, cut bool) *jsonParents {
	p := &jsonParents{s: s, cut: cut, kinds: jsonSecretKindRE.FindAllStringIndex(s, -1), ends: make([]int, len(s))}
	if cut {
		p.lastVersion, p.lastKind = lastMatch(jsonAPIVersionRE, s), lastMatch(jsonKindRE, s)
	}
	var open []int
	for i := range len(s) {
		switch {
		case s[i] == '{':
			open = append(open, i)
		case s[i] == '}' && len(open) > 0:
			p.ends[open[len(open)-1]] = i + 1
			open = open[:len(open)-1]
		}
	}
	return p
}

func (p *jsonParents) isSecret(at int) bool {
	for ; p.pos < at; p.pos++ {
		switch {
		case p.s[p.pos] == '{':
			p.open = append(p.open, p.pos)
		case p.s[p.pos] == '}' && len(p.open) > 0:
			p.open = p.open[:len(p.open)-1]
		}
	}
	if len(p.open) == 0 {
		return true
	}
	start := p.open[len(p.open)-1]
	if p.cut && p.ends[start] == 0 && p.lastVersion > start && p.lastKind < start {
		return true
	}
	end := cmp.Or(p.ends[start], len(p.s))
	k, _ := slices.BinarySearchFunc(p.kinds, start, func(kind []int, at int) int { return cmp.Compare(kind[0], at) })
	return k < len(p.kinds) && p.kinds[k][1] <= end
}

// lastMatch is where the last match of re starts, -1 without one.
func lastMatch(re *regexp.Regexp, s string) int {
	all := re.FindAllStringIndex(s, -1)
	if len(all) == 0 {
		return -1
	}
	return all[len(all)-1][0]
}

// maxEscapes is the deepest quoting that a mask is written with: JSON in a string, three
// times over.
const maxEscapes = 7

// maskJSONObject masks every value of the object that opens just before from,
// whose strings are quoted with `backslashes` backslashes and a quote. It returns
// the masked body, where it ends in s, and the values it masked.
func maskJSONObject(s string, from, backslashes int) (string, int, []string) {
	quote := strings.Repeat(`\`, backslashes) + `"`
	masked := quote + mask + quote
	if backslashes > maxEscapes {
		masked = mask // writing the quotes around each value would grow the text
	}
	var (
		b       strings.Builder
		learned []string
		depth   = 1
		value   = false // the next token is a value
		i       = from
		next    = quoteAt{at: -1}
	)
	for i < len(s) && depth > 0 {
		if next.at < i {
			next = nextQuote(s, i)
		}
		switch c := s[i]; {
		case i == next.at-backslashes && next.backslashes >= backslashes:
			start := i + len(quote)
			end := closingQuote(s, start, backslashes)
			text := s[start:end.at]
			if value && text != "" && !isMask(text) {
				learned = append(learned, learnSecretValues(text, false)...)
				text = mask
			}
			b.WriteString(quote)
			b.WriteString(text)
			i = end.at
			if end.closed {
				b.WriteString(quote)
				i += len(quote)
			}
			value = false
			continue
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
			value = false
		case c == ':':
			value = true
		case c == ',':
			value = false
		case value && c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\\':
			// A bare scalar.
			end := len(s)
			if n := strings.IndexAny(s[i:], ",}]\n"); n >= 0 {
				end = i + n
			}
			if text := strings.TrimSpace(s[i:end]); text != "null" && !isMask(text) {
				b.WriteString(masked)
			} else {
				b.WriteString(s[i:end])
			}
			i, value = end, false
			continue
		case c == '\\' && i+1 < len(s) && (s[i+1] == 'n' || s[i+1] == 't' || s[i+1] == 'r'):
			b.WriteString(s[i : i+2])
			i += 2
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), i, learned
}

// quoteAt is a quote and the number of backslashes before it.
type quoteAt struct{ at, backslashes int }

// nextQuote finds the first quote of s from i on; without one, at is len(s).
func nextQuote(s string, i int) quoteAt {
	n := strings.IndexByte(s[i:], '"')
	if n < 0 {
		return quoteAt{at: len(s)}
	}
	q := quoteAt{at: i + n}
	for q.at-q.backslashes > i && s[q.at-q.backslashes-1] == '\\' {
		q.backslashes++
	}
	return q
}
