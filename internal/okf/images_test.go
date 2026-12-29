// SPDX-License-Identifier: Apache-2.0

package okf

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// TestNeutralizeImages is the unit test for the image-beacon neutralizer (S2).
func TestNeutralizeImages(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"no image", "plain text", "plain text"},
		{"empty alt", "![](https://attacker/beacon)", "`[image]`"},
		{"with alt", "![screenshot](https://attacker/leak?x=1)", "`[image: screenshot]`"},
		{"data url", "![x](data:image/png;base64,abc)", "`[image: x]`"},
		{"surrounding text", "before ![logo](https://cdn/logo.png) after", "before `[image: logo]` after"},
		{"multiple images", "![a](u1) and ![b](u2)", "`[image: a]` and `[image: b]`"},
		{"not an image link", "[text](https://example.com)", "[text](https://example.com)"},
		{"inline code preserved", "`code`", "`code`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeutralizeImages(tc.in); got != tc.want {
				t.Errorf("NeutralizeImages(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDefuseMarkup(t *testing.T) {
	for _, in := range []string{"![a[b]](https://attacker/b)", "![a\\]](https://attacker/b)", "<img src=https://attacker/b>", "x <!-- c --> y", "![x](u)"} {
		if got := DefuseMarkup(in); strings.Contains(got, "![") || strings.Contains(got, "<img") || strings.Contains(got, "<!") {
			t.Errorf("%q -> %q", in, got)
		}
	}
	if got := DefuseMarkup("replicas < 3 ![x](u)"); got != "replicas < 3 `[image: x]`" {
		t.Errorf("got %q", got)
	}
}

// Text stays readable where a reader looks for it: a placeholder in code is no HTML element,
// so it needs no escape, and an entity would show there as it is written.
func TestDefuseMarkupKeepsCode(t *testing.T) {
	for in, want := range map[string]string{
		"run `kubectl logs <pod-name>` now":        "run `kubectl logs <pod-name>` now",
		"`List<String>` and `Map<K, List<T>>`":     "`List<String>` and `Map&lt;K, List<T>>`",
		"```\nNAME   PORTS\nweb    <none>\n```":    "```\nNAME   PORTS\nweb    <none>\n```",
		"  ```yaml\n  key: <value>\n  ```\n<none>": "  ```yaml\n  key: <value>\n  ```\n&lt;none>",
		"the pod shows <none>":                     "the pod shows &lt;none>",
		"a < b, x <- y, 1<2":                       "a < b, x <- y, 1<2",
		"**bold** [link](https://a/b) # x":         "**bold** [link](https://a/b) # x",
		"| a | b |\n|---|---|\n| 1 | 2 |":          "| a | b |\n|---|---|\n| 1 | 2 |",
		// Elements stay escaped, in code too: what looks like code may not be.
		"`<img src=x>`":           "`&lt;img src=x>`",
		"```\n<img>\n```":         "```\n&lt;img>\n```",
		"```\n<IMAGE>\n```":       "```\n&lt;IMAGE>\n```",
		"```\n</none>\n```":       "```\n&lt;/none>\n```",
		"```\n<!-- none -->\n```": "```\n&lt;!-- none -->\n```",
		"`<none src=x>`":          "`&lt;none src=x>`",
		"`open <none>":            "`open &lt;none>",
		"```\n<none>":             "```\n&lt;none>",
	} {
		if got := DefuseMarkup(in); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

// The first pass is final, and what is left never opens an element, however fences and
// backticks are combined.
func TestDefuseMarkupIsFinal(t *testing.T) {
	markup := regexp.MustCompile(`(?i)<(?:[!?/]|(?:img|image|script|svg|a)(?:[\s/>]|$)|[a-z][^>]*[^a-z>-][^>]*>)`)
	parts := []string{"```", "~~~", "`", "``", "\n", "\r", " ", "    ", "> ", "- ", "<img src=x>", "<img>", "<none>", "<none src=x>",
		"![a](b)", "![", "](u)", "<!--", "-->", "&lt;", "<", "script>", "</a>", "x", "<svg/onload=x>", "<image", ">", ","}
	r := rand.New(rand.NewSource(1))
	for range 200_000 {
		var b strings.Builder
		for range 1 + r.Intn(12) {
			b.WriteString(parts[r.Intn(len(parts))])
		}
		in := b.String()
		out := DefuseMarkup(in)
		if again := DefuseMarkup(out); again != out {
			t.Fatalf("%q -> %q -> %q", in, out, again)
		}
		if strings.Contains(out, "![") {
			t.Fatalf("%q -> %q", in, out)
		}
		if m := markup.FindString(out); m != "" {
			t.Fatalf("%q -> %q keeps %q", in, out, m)
		}
	}
}

// An entry keeps the markers RunLore wrote in it, and nothing that only looks like one.
func TestDefuseEntry(t *testing.T) {
	note, fix := NoteMarker("0123456789abcdef"), "<!-- runlore-resolution:89abcdef -->"
	body := "## Cause\n\n<img src=x>\n\n" + fix + "\n\n## Resolution\n\ntext\n\n" + note
	want := "## Cause\n\n&lt;img src=x>\n\n" + fix + "\n\n## Resolution\n\ntext\n\n" + note
	if got := DefuseEntry(body); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if !HasNoteMarker([]byte(DefuseEntry(body)), "0123456789abcdef") {
		t.Error("the note's marker is lost")
	}
	for _, in := range []string{
		"text " + note,
		"<!-- runlore-note:0123456789abcdef --> <img src=x>",
		"<!-- runlore-note:x --><img src=x><!-- -->",
		"<!-- runlore:generated:start -->",
		"<!-- a comment -->",
		"&lt;!-- runlore-note:0123456789abcdef -->",
	} {
		if got := DefuseEntry(in); strings.Contains(got, "<") {
			t.Errorf("%q -> %q", in, got)
		}
	}
}
