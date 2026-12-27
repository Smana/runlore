// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"regexp"
	"strings"
)

// The JSON form of a Secret, as `kubectl get -o json` prints it and as it sits
// escaped inside an annotation or a log line.
var (
	jsonSecretKindRE = regexp.MustCompile(`\\*"kind\\*"\s*:\s*\\*"Secret(?:List)?\\*"`)
	jsonSecretListRE = regexp.MustCompile(`\\*"kind\\*"\s*:\s*\\*"SecretList\\*"`)
	jsonDataRE       = regexp.MustCompile(`(\\*)"(?:data|stringData|binaryData)\\*"\s*:\s*\{`)
)

// jsonSecretData masks the values of the data objects whose parent object is a
// Secret, and returns what it masked. A parent that cannot be found, in truncated
// text, counts as a Secret.
func jsonSecretData(s string) (string, []string) {
	if !jsonSecretKindRE.MatchString(s) {
		return s, nil
	}
	list := jsonSecretListRE.MatchString(s)
	var (
		b       strings.Builder
		learned []string
		done    int
	)
	for _, loc := range jsonDataRE.FindAllStringSubmatchIndex(s, -1) {
		if loc[0] < done || (!list && !jsonParentIsSecret(s, loc[0])) {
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

// jsonParentIsSecret reports whether the object holding position at is a Secret.
// Braces are counted without reading strings: the text is often not valid JSON.
func jsonParentIsSecret(s string, at int) bool {
	start, depth := -1, 0
	for i := at - 1; i >= 0 && start < 0; i-- {
		switch s[i] {
		case '}':
			depth++
		case '{':
			if depth == 0 {
				start = i
			}
			depth--
		}
	}
	if start < 0 {
		return true
	}
	end := len(s)
	depth = 0
	for i := start; i < len(s); i++ {
		if s[i] == '{' {
			depth++
		} else if s[i] == '}' {
			if depth--; depth == 0 {
				end = i + 1
				break
			}
		}
	}
	return jsonSecretKindRE.MatchString(s[start:end])
}

// maskJSONObject masks every value of the object that opens just before from,
// whose strings are quoted with `backslashes` backslashes and a quote. It returns
// the masked body, where it ends in s, and the values it masked.
func maskJSONObject(s string, from, backslashes int) (string, int, []string) {
	quote := strings.Repeat(`\`, backslashes) + `"`
	var (
		b       strings.Builder
		learned []string
		depth   = 1
		value   = false // the next token is a value
		i       = from
	)
	for i < len(s) && depth > 0 {
		switch c := s[i]; {
		case strings.HasPrefix(s[i:], quote):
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
			end := i + strings.IndexAny(s[i:]+"\n", ",}]\n")
			if end > len(s) {
				end = len(s)
			}
			if text := strings.TrimSpace(s[i:end]); text != "null" && !isMask(text) {
				b.WriteString(quote + mask + quote)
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
