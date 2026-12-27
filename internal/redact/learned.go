// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"cmp"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
)

// maskChanged marks, on the new side of a diff, a value that is not the old one.
const maskChanged = "[REDACTED, changed]"

// Learned holds the secret values masked out of a tool's result, so that they can
// be removed from the rest of it. It holds them unexported and prints only their
// number: a struct carrying it can be logged or serialised. The zero value and nil
// are empty.
type Learned struct {
	values []string
	public map[string]bool
}

// Add records values to remove.
func (l *Learned) Add(values ...string) { l.values = append(l.values, values...) }

// Public records names that are shown anyway: file paths, workloads. A Secret often
// holds one of them as a value (username: grafana). Removing it elsewhere would hide
// nothing and blank the name of the workload under investigation.
func (l *Learned) Public(names ...string) {
	if l.public == nil {
		l.public = map[string]bool{}
	}
	for _, n := range names {
		addNames(l.public, n)
	}
}

// addNames adds the segments of a path or a name to set, whole and word by word.
func addNames(set map[string]bool, name string) {
	for _, segment := range strings.Split(strings.ToLower(name), "/") {
		set[segment] = true
		set[strings.TrimSuffix(segment, path.Ext(segment))] = true
		for _, word := range strings.FieldsFunc(segment, func(r rune) bool { return r == '-' || r == '_' || r == '.' }) {
			set[word] = true
		}
	}
}

// Merge records everything o holds.
func (l *Learned) Merge(o *Learned) {
	if o == nil {
		return
	}
	l.Add(o.values...)
	for n := range o.public {
		l.Public(n)
	}
}

// Format implements fmt.Formatter, so that no verb prints the values.
func (l *Learned) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(l.String())) }

// String says how many values are held.
func (l *Learned) String() string {
	if l == nil {
		return "0 masked values"
	}
	return fmt.Sprintf("%d masked values", len(l.values))
}

// LogValue implements slog.LogValuer.
func (l *Learned) LogValue() slog.Value { return slog.StringValue(l.String()) }

// MarshalJSON writes nothing of the values.
func (l *Learned) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// anywhereLen is the length from which a value is removed even inside a longer word.
const anywhereLen = 12

// ordinaryWords are values that Secrets really hold and that also fill ordinary
// text. They stay masked in the Secret; removing them elsewhere would blank the
// evidence and hide nothing.
var ordinaryWords = map[string]bool{
	"cluster": true, "default": true, "disabled": true, "enabled": true, "kubernetes": true,
	"password": true, "postgres": true, "production": true, "secret": true, "service": true,
	"staging": true,
}

// Scrub removes the held values from s, except public names. A value shorter than minLearnedSecretLen
// is never removed, and one shorter than anywhereLen only as a whole word.
func (l *Learned) Scrub(s string) string {
	if l == nil || len(l.values) == 0 {
		return s
	}
	for _, v := range longestFirst(l.values) {
		if len(v) < minLearnedSecretLen || ordinaryWords[strings.ToLower(v)] || l.public[strings.ToLower(v)] || strings.Contains(maskChanged, v) {
			continue
		}
		if len(v) >= anywhereLen {
			s = strings.ReplaceAll(s, v, mask)
			continue
		}
		s = replaceWord(s, v)
	}
	return s
}

// longestFirst returns the distinct values, so that one containing another is
// masked whole.
func longestFirst(values []string) []string {
	out := slices.Clone(values)
	slices.SortFunc(out, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(out)
}

// replaceWord masks the occurrences of v that no letter or digit touches.
func replaceWord(s, v string) string {
	var b strings.Builder
	done := 0
	for from := 0; ; {
		i := strings.Index(s[from:], v)
		if i < 0 {
			break
		}
		at, end := from+i, from+i+len(v)
		if (at > 0 && isAlnum(s[at-1])) || (end < len(s) && isAlnum(s[end])) {
			from = at + 1
			continue
		}
		b.WriteString(s[done:at])
		b.WriteString(mask)
		done, from = end, end
	}
	b.WriteString(s[done:])
	return b.String()
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
