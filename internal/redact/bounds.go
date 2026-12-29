// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"regexp"
	"strings"
)

// withheldOutput stands for a text that names a Secret and is too long to read whole.
const withheldOutput = "[withheld: it holds a Secret and is too large to mask]\n"

// manifestKindRE matches a Secret's kind as the maskers of manifests read it: YAML or
// JSON, escaped or not.
var manifestKindRE = regexp.MustCompile(`kind\\*["']?\s*:\s*\\*["']?Secret(?:List)?\b`)

// SecretsWithin is Secrets for a text of any length. Past limit bytes it reads only the
// start and the end of the text, returns them apart, and says how many bytes in between it
// left out. The cuts fall between lines or, in a very long line, between fields, so that
// they leave no part of a secret on either side.
//
// A Secret's values can be told only with its kind, which may be far from them. A text
// that names one is therefore read whole, up to maxManifestBytes, and withheld past that.
func SecretsWithin(s string, limit int) (head, tail string, cut int) {
	if len(s) <= limit {
		return Secrets(s), "", 0
	}
	if strings.Contains(s, "Secret") && manifestKindRE.MatchString(s) {
		if len(s) > maxManifestBytes {
			return withheldOutput, "", len(s)
		}
		return Secrets(s), "", 0
	}
	end := cutBefore(s, limit/2)
	start := max(end, cutAfter(s, len(s)-limit/2))
	return Secrets(s[:end]), Secrets(s[start:]), start - end
}

// cutBefore is the last place at or before at where s can be cut.
func cutBefore(s string, at int) int {
	line := strings.LastIndexByte(s[:at], '\n') + 1
	if at-line <= at/4 {
		return line
	}
	best := line
	fields(s, line, func(i int) bool {
		if i <= at {
			best = i
		}
		return i < at
	})
	return best
}

// cutAfter is the first place from at on where s can be cut, len(s) without one.
func cutAfter(s string, at int) int {
	next := len(s)
	if n := strings.IndexByte(s[at:], '\n'); n >= 0 {
		next = at + n + 1
	}
	if next-at > (len(s)-at)/4 {
		best := next
		fields(s, strings.LastIndexByte(s[:at], '\n')+1, func(i int) bool {
			if i >= at {
				best = min(best, i)
			}
			return i < at
		})
		if best < next {
			return best
		}
	}
	// A key at the end of a line has its value on the next one.
	for next < len(s) && valueFollowsRE.MatchString(lastBytes(strings.TrimRight(s[:next], " \t\r\n"), 64)) {
		for next < len(s) && strings.IndexByte(" \t\r\n", s[next]) >= 0 {
			next++
		}
		n := strings.IndexByte(s[next:], '\n')
		if n < 0 {
			return len(s)
		}
		next += n + 1
	}
	return next
}

// valueFollowsRE matches the end of a line whose secret is on the next one, as the rules
// accept it.
var valueFollowsRE = regexp.MustCompile(`(?i)(?:[:=]|\b(?:bearer|basic|apikey)|(?:` + sensitiveKeywords + `)"?)$`)

func lastBytes(s string, n int) string { return s[max(0, len(s)-n):] }

// fields calls yield with each place between two fields of the line that starts at from,
// outside quotes, until it returns false: after a comma that another field follows.
func fields(s string, from int, yield func(int) bool) {
	var (
		quote   byte
		escapes int // backslashes before the quote that is open
		run     int // backslashes just read
	)
	for i := from; i < len(s) && s[i] != '\n'; i++ {
		c := s[i]
		if c == '\\' {
			run++
			continue
		}
		switch {
		case quote == 0 && (c == '"' || (c == '\'' && i > from && strings.IndexByte("=:([{, \t", s[i-1]) >= 0)):
			quote, escapes = c, run
		case quote != 0 && c == quote && ((escapes == 0 && run%2 == 0) || (escapes > 0 && run <= escapes)):
			quote = 0
		case quote == 0 && c == ',' && i+1 < len(s) && strings.IndexByte("\"{[ \\", s[i+1]) >= 0:
			if !yield(i + 1) {
				return
			}
		}
		run = 0
	}
}

// maxCutWord is the longest unfinished word that CutLine drops. A longer one is no token:
// it is data, and its rules match it without its end.
const maxCutWord = 256

// CutLine prepares a line whose end its reader did not keep. The word the cut fell in
// goes, as no rule knows half a token, and the values of an API object that has not said
// its kind yet are masked: it could be a Secret.
func CutLine(line string) string {
	if n := strings.LastIndexAny(line, " \t\n\"'`,;(){}[]<>|\\") + 1; n > 0 && len(line)-n <= maxCutWord {
		line = line[:n]
	}
	masked, _ := jsonData(line, true)
	return masked
}
