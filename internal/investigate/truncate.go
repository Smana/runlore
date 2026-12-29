// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"fmt"
	"unicode/utf8"

	"github.com/Smana/runlore/internal/redact"
)

// truncateOutput caps s to max bytes, keeping a head and tail with a marker in
// the middle. Returns the (possibly truncated) string and the number of bytes
// elided (0 when max <= 0 or s fits within max). max <= 0 disables truncation.
// Note: the marker (~40 bytes) is not budget-constrained — for max < ~42 bytes
// the head/tail are each clipped to 1 byte, which is harmless at real values.
//
// Cut points are aligned to UTF-8 rune boundaries so the head and tail are
// always valid UTF-8 (no partial multi-byte sequences).
func truncateOutput(s string, maxBytes int) (string, int) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, 0
	}
	keep := max(maxBytes-minMarker, 2)
	head := keep / 2
	tail := keep - head

	head = runeAlignedCut(s, head)
	// Advance the tail start forward past any continuation bytes.
	tailStart := len(s) - tail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}

	trimmed := len(s) - head - (len(s) - tailStart)
	return s[:head] + truncationMark(trimmed) + s[tailStart:], trimmed
}

// minMarker is the room truncateOutput reserves for the marker; the rest of the budget is
// split between head and tail.
const minMarker = 40

func truncationMark(n int) string { return fmt.Sprintf("\n…[truncated %d bytes]…\n", n) }

// redactedShare is how many times its size limit a tool's output may reach before the
// redaction. Redaction shortens a text, so it reads more than is shown; it costs about a
// second per MiB and no deadline stops it, so it does not read everything.
const redactedShare = 4

// redactOutput masks the secrets of a tool's output and truncates it to maxBytes. The
// number of bytes elided counts what redaction did not read. maxBytes <= 0 disables both
// limits.
func redactOutput(raw string, maxBytes int) (string, int) {
	if maxBytes <= 0 {
		return redact.Secrets(raw), 0
	}
	head, tail, cut := redact.SecretsWithin(raw, redactedShare*maxBytes)
	if cut == 0 {
		return truncateOutput(head, maxBytes)
	}
	keep := max(maxBytes-minMarker, 2)
	// Each side gets half, and what the other one leaves.
	h := runeAlignedCut(head, max(keep/2, keep-len(tail)))
	t := max(0, len(tail)-(keep-h))
	for t < len(tail) && !utf8.RuneStart(tail[t]) {
		t++
	}
	cut += len(head) - h + t
	return head[:h] + truncationMark(cut) + tail[t:], cut
}

// runeAlignedCut returns cut backed off to the start of the rune straddling
// it, so s[:runeAlignedCut(s, cut)] is always valid UTF-8. A cut at or past
// len(s) is clamped to len(s). Shared by truncateOutput, trimRow, and
// writeHunk — the one definition of "cut a string without splitting a rune".
func runeAlignedCut(s string, cut int) int {
	if cut >= len(s) {
		return len(s)
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}
