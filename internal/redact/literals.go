// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"cmp"
	"slices"
	"strings"
)

// literals finds any of a set of strings in one pass over a text, however many they
// are (Aho-Corasick).
type literals struct {
	next map[uint64]int32 // node<<8 | byte -> node
	fail []int32
	// longest is the length of the longest string that ends at each node, 0 for none.
	longest []int32
}

func edge(node int32, c byte) uint64 { return uint64(node)<<8 | uint64(c) } //nolint:gosec // G115: node is an index

func newLiterals(values []string) *literals {
	l := &literals{next: map[uint64]int32{}, fail: []int32{0}, longest: []int32{0}}
	type made struct {
		node, parent int32
		depth        int
		c            byte
	}
	var nodes []made
	for _, v := range values {
		at := int32(0)
		for i := range len(v) {
			to, ok := l.next[edge(at, v[i])]
			if !ok {
				to = int32(len(l.fail)) //nolint:gosec // G115: bounded by the text's length
				l.next[edge(at, v[i])] = to
				l.fail, l.longest = append(l.fail, 0), append(l.longest, 0)
				nodes = append(nodes, made{to, at, i + 1, v[i]})
			}
			at = to
		}
		if at != 0 {
			l.longest[at] = int32(len(v)) //nolint:gosec // G115: bounded by the text's length
		}
	}
	// A node falls back to a shorter one, which has to be ready first.
	slices.SortStableFunc(nodes, func(a, b made) int { return cmp.Compare(a.depth, b.depth) })
	for _, n := range nodes {
		if n.parent != 0 {
			l.fail[n.node] = l.step(l.fail[n.parent], n.c)
		}
		if l.longest[n.node] == 0 {
			l.longest[n.node] = l.longest[l.fail[n.node]]
		}
	}
	return l
}

func (l *literals) step(at int32, c byte) int32 {
	for {
		if to, ok := l.next[edge(at, c)]; ok {
			return to
		}
		if at == 0 {
			return 0
		}
		at = l.fail[at]
	}
}

// mask replaces every occurrence in s. Occurrences that overlap get one mask.
func (l *literals) mask(s string) string {
	type span struct{ from, to int }
	var found []span
	at := int32(0)
	for i := range len(s) {
		at = l.step(at, s[i])
		if l.longest[at] == 0 {
			continue
		}
		sp := span{i + 1 - int(l.longest[at]), i + 1}
		for len(found) > 0 && found[len(found)-1].to > sp.from {
			sp.from = min(sp.from, found[len(found)-1].from)
			found = found[:len(found)-1]
		}
		found = append(found, sp)
	}
	if len(found) == 0 {
		return s
	}
	var b strings.Builder
	done := 0
	for _, sp := range found {
		b.WriteString(s[done:sp.from])
		b.WriteString(mask)
		done = sp.to
	}
	b.WriteString(s[done:])
	return b.String()
}
