// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
)

const markup = "kept text <img src=\"https://img.example/a.png\"> ![b](https://img.example/b.png) ![c[d]](https://img.example/c.png) <!-- x --> end"

// assertInert checks that out loads and hides nothing, apart from the markers in own.
func assertInert(t *testing.T, out string, own ...string) {
	t.Helper()
	for _, m := range own {
		if strings.Count(out, m) != 1 {
			t.Errorf("RunLore's marker %q is there %d times:\n%s", m, strings.Count(out, m), out)
		}
		out = strings.Replace(out, m, "", 1)
	}
	for _, bad := range []string{"<img", "<!--", "!["} {
		if strings.Contains(out, bad) {
			t.Errorf("%q is left:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "kept text") {
		t.Errorf("the text is gone:\n%s", out)
	}
}

func markupEntry() providers.KBEntry {
	return providers.KBEntry{
		Type: "Incident", Title: "a title " + markup, Description: markup + "\n\n" + "/close\n" + markup, EvidenceLine: markup,
		Body:        "## Cause\n\n" + markup + "\n\n" + "Run `kubectl get pod <pod>`.\n\n<!-- runlore-resolution:89abcdef -->\n",
		Fingerprint: "abc123", Verdict: "no_action", Confidence: 0.8,
		Resource: "apps/web", Cause: markup, Occurrences: 3, PrevCuratedURL: "https://kb.example/1",
		SuspectedDuplicate: &providers.RelatedEntry{Title: markup, Path: "incidents/a.md", Resource: "apps/web\n/close\n" + markup},
		Related:            []providers.RelatedEntry{{Title: markup, Path: "incidents/b.md", Resource: "apps/web\n/close\n" + markup, Score: 1}},
	}
}

func TestForgeTextIsInert(t *testing.T) {
	c := New("", "acme", "kb", "main", nil)
	e := markupEntry()
	body := c.prBody(e)
	id := providers.IdentityMarker(providers.Identity{Resource: e.Resource, Cause: e.Cause})
	assertInert(t, body, providers.CardMarker(e.Verdict, e.Confidence), providers.FingerprintMarker(e.Fingerprint), id)
	if strings.Contains(body, "\n/close") {
		t.Errorf("untrusted text starts a line:\n%s", body)
	}
	// What RunLore reads back is still there.
	if v, conf, ok := providers.ParseCardMarker(body); !ok || v != "no_action" || conf != 0.8 {
		t.Errorf("card marker: %q %v %v", v, conf, ok)
	}
	if ev := providers.ParseCardEvidence(body); !strings.HasPrefix(ev, "kept text ") {
		t.Errorf("evidence = %q", ev)
	}
	if fp := providers.ParseFingerprintMarker(body); fp != "abc123" {
		t.Errorf("fingerprint = %q", fp)
	}
	for _, want := range []string{providers.PossibleDuplicateHeading, "## Related knowledge", "(https://github.com/acme/kb/blob/main/incidents/b.md)", "previous entry: https://kb.example/1"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q:\n%s", want, body)
		}
	}

	assertInert(t, issueBody(providers.Investigation{
		RootCauses: []providers.Hypothesis{{Summary: markup}}, Unresolved: []string{markup},
	}))
}

func TestEntryFileIsInert(t *testing.T) {
	const note, fix = "0123456789abcdef", "<!-- runlore-resolution:89abcdef -->"
	e := markupEntry()
	e.Body = okf.WithNoteMarker(e.Body, note)
	file := renderEntry(e)
	_, body, _ := strings.Cut(file, "\n---\n") // the frontmatter is data, which no forge renders
	assertInert(t, body, fix, okf.NoteMarker(note))
	if !strings.Contains(body, "`kubectl get pod <pod>`") {
		t.Errorf("the command is not readable:\n%s", body)
	}
	if !okf.HasNoteMarker([]byte(file), note) {
		t.Error("the note's marker is lost, so the same note would be added again")
	}
}

func TestAppendedNoteIsInert(t *testing.T) {
	s := &stubPR{}
	c := s.start(t)
	if err := c.AppendToEntryOnPR(context.Background(), 84, markup, "k1"); err != nil {
		t.Fatal(err)
	}
	assertInert(t, s.writes()[0].content, okf.NoteMarker("k1"))
}
