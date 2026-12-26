// SPDX-License-Identifier: Apache-2.0

package okf

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestAddAffectedResource(t *testing.T) {
	const entry = "---\ntype: Incident\ntitle: t\n# kept comment\nresource: flux-system/source-controller\nalert_resource: flux-system/flux-sources\nx_unknown: kept\n---\n\n## Symptom\n\nbody\n"
	cases := []struct {
		name, ref string
		changed   bool
		want      string // substring of the result
	}{
		{"new ref is listed", "apps/tooling", true, "- apps/tooling"},
		{"a new pod name is written as its controller", "apps/web-59598dbd57-ltkzw", true, "- apps/web\n"},
		{"the blamed resource is not an affected one", "flux-system/source-controller", false, ""},
		{"the alerting resource is already known", "flux-system/flux-sources", false, ""},
		{"a pod name folds to its controller", "flux-system/source-controller-59598dbd57-ltkzw", false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, changed, err := AddAffectedResource([]byte(entry), c.ref)
			if err != nil || changed != c.changed {
				t.Fatalf("changed=%v err=%v, want changed=%v", changed, err, c.changed)
			}
			if !changed && string(out) != entry {
				t.Fatal("an unchanged entry must come back byte for byte")
			}
			if !strings.Contains(string(out), c.want) || !strings.Contains(string(out), "# kept comment") ||
				!strings.Contains(string(out), "x_unknown: kept") ||
				!strings.HasSuffix(string(out), "## Symptom\n\nbody\n") {
				t.Fatalf("unexpected result:\n%s", out)
			}
		})
	}
	once, _, _ := AddAffectedResource([]byte(entry), "apps/tooling")
	if twice, changed, _ := AddAffectedResource(once, "apps/tooling"); changed || !bytes.Equal(once, twice) {
		t.Fatal("adding the same ref twice must change nothing")
	}
}

// An entry RunLore rendered gains exactly the new lines and nothing else moves.
func TestAddAffectedResourceOnARenderedEntry(t *testing.T) {
	e := providers.KBEntry{
		Type: "Incident", Title: "t", Description: "d", Resource: "apps/a",
		Tags: []string{"x", "y"}, AffectedResources: []string{"apps/b"}, Body: "body",
	}
	out, changed, err := AddAffectedResource([]byte(Render(e, Meta{Timestamp: "2026-12-26"})), "apps/c")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	e.AffectedResources = append(e.AffectedResources, "apps/c")
	if want := Render(e, Meta{Timestamp: "2026-12-26"}); string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestAddAffectedResourceRefuses(t *testing.T) {
	const entry = "---\ntype: Incident\ntitle: t\n---\n\nbody\n"
	cases := []struct{ name, raw, ref string }{
		{"no frontmatter", "## Symptom\n\nbody\n", "apps/web"},
		{"unterminated frontmatter", "---\ntype: Incident\n", "apps/web"},
		{"frontmatter that is not a mapping", "---\n- a\n---\n\nbody\n", "apps/web"},
		{"affected_resources that is not a list", "---\naffected_resources: apps/a\n---\n\nbody\n", "apps/web"},
		{"bare namespace", entry, "apps"},
		{"space in ref", entry, "apps/web pod"},
		{"newline in ref", entry, "apps/web\nstatus: retired"},
		{"trailing newline", entry, "apps/web\n"},
		{"two slashes", entry, "apps/web/pod"},
		{"empty name", entry, "apps/"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, changed, err := AddAffectedResource([]byte(c.raw), c.ref)
			if err == nil || changed || string(out) != c.raw {
				t.Fatalf("changed=%v err=%v out=%q, want an error and the input back", changed, err, out)
			}
		})
	}
}

func TestRenderOmitsEmptyAffectedResources(t *testing.T) {
	if out := Render(providers.KBEntry{Type: "Incident", Title: "t", AffectedResources: []string{}}, Meta{}); strings.Contains(out, "affected_resources") {
		t.Fatalf("an entry without affected resources must render as before:\n%s", out)
	}
}
