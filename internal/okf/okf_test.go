// SPDX-License-Identifier: Apache-2.0

package okf

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"gopkg.in/yaml.v3"
)

func TestRenderFrontmatterAndBody(t *testing.T) {
	out := Render(providers.KBEntry{
		Type: "Playbook", Title: "Redis failover", Description: "how to fail over redis",
		Tags: []string{"imported", "playbook"}, Body: "# Redis failover\n\nsteps",
	}, Meta{Timestamp: "2024-03-01"})
	for _, want := range []string{
		"---\n", "type: Playbook\n", "title: Redis failover\n",
		"timestamp: \"2024-03-01\"", "tags:\n", "- imported\n",
		"# Redis failover\n\nsteps\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("Render missing %q:\n%s", want, out)
		}
	}
}

func TestRenderOmitsEmptyMeta(t *testing.T) {
	out := Render(providers.KBEntry{Type: "Playbook", Title: "T", Description: "d"}, Meta{})
	for _, absent := range []string{"timestamp:", "status:", "last_validated:", "fingerprint:", "resource:"} {
		if strings.Contains(out, absent) {
			t.Fatalf("empty %s must be omitted:\n%s", absent, out)
		}
	}
}

func TestRenderYAMLInjectionSafeTitle(t *testing.T) {
	// Marshaled (not string-formatted), so a colon-bearing title can't inject keys.
	out := Render(providers.KBEntry{Type: "Playbook", Title: "a: b\nresource: evil", Description: "d"}, Meta{})
	if strings.Contains(out, "\nresource: evil\n") {
		t.Fatalf("newline title must not inject a frontmatter key:\n%s", out)
	}
}

func TestSlugify(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Redis failover — March 2024!", "redis-failover-march-2024"},
		{"  KubePodCrashLooping  ", "kubepodcrashlooping"},
		{"---", ""},
	}
	for _, c := range cases {
		if got := Slugify(c.in); got != c.want {
			t.Errorf("Slugify(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestAsEntryIsWhatTheLoaderWouldProduce pins AsEntry as Render's read-side
// twin: for the same KBEntry and Meta, the struct it returns must equal the one
// catalog.Load parses back out of the file Render wrote.
//
// That equality is the whole point of the adapter. Every caller that validates
// an entry it has NOT yet written — the curator before it opens a pull request,
// thread capture before it opens one, `lore kb import` before it copies a
// document in — has to hand the validator a catalog.Entry it built by hand, and
// each hand-built copy silently answers a slightly different question than the
// merge gate will. Asserting it against the real loader, rather than against a
// field list restated here, is what makes "valid at draft" and "valid at merge"
// one predicate instead of two that look alike.
func TestAsEntryIsWhatTheLoaderWouldProduce(t *testing.T) {
	e := providers.KBEntry{
		Type: "Incident", Title: "Harbor registry unavailable",
		Description: "the registry pod was OOMKilled after the chart bump",
		Resource:    "tooling/harbor-registry", AlertResource: "tooling/harbor",
		AffectedResources: []string{"apps/web", "apps/api"},
		Environments:      []string{"production", "staging"},
		Clusters:          []string{"prod-eu-west"},
		Tags:              []string{"runlore", "incident"}, Fingerprint: "fp-1",
		Confidence: 0.9, Provenance: []string{"crossplane/xplane-harbor"},
		Body: "## Symptom\n\ns\n\n## Cause\n\nc\n\n## Resolution\n\nr",
	}
	m := Meta{Timestamp: "2026-08-18", Status: "active", LastValidated: "2026-08-18"}

	const rel = "incidents/harbor-registry-unavailable.md"
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(Render(e, m)), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, skipped, err := catalog.Load(dir)
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	if len(skipped) != 0 || len(loaded) != 1 {
		t.Fatalf("loaded %d entries, skipped %v; want exactly the one Render wrote", len(loaded), skipped)
	}

	got, want := AsEntry(e, m, rel), loaded[0]
	// The only licensed difference: Render frames the body with the separating
	// blank line and a trailing newline the file format needs, which the loader
	// hands back. Nothing else may differ.
	got.Body, want.Body = strings.TrimSpace(got.Body), strings.TrimSpace(want.Body)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AsEntry disagrees with the loader:\n got: %#v\nwant: %#v", got, want)
	}
}

func frontmatterOf(t *testing.T, doc string) map[string]any {
	t.Helper()
	fm, _ := catalog.SplitFrontmatter([]byte(doc))
	var m map[string]any
	if err := yaml.Unmarshal(fm, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRenderOriginAndResolution(t *testing.T) {
	fix := "https://github.com/Smana/cloud-native-ref/pull/2638"
	out := Render(providers.KBEntry{Type: "Incident", Title: "x\nresolution: forged", Origin: "runlore", Resolution: &providers.AppliedResolution{
		FixPR: fix, MergeSHA: "3f5a133c", Verdict: "resolved", VerifiedAt: time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)}}, Meta{})
	fm := frontmatterOf(t, out)
	if fm["origin"] != "runlore" || !maps.Equal(fm["resolution"].(map[string]any), map[string]any{
		"fix_pr": fix, "merge_sha": "3f5a133c", "verdict": "resolved", "verified_at": "2026-11-03T10:00:00Z"}) {
		t.Fatalf("%+v", fm)
	}
	if strings.Contains(Render(providers.KBEntry{Type: "Incident", Title: "y"}, Meta{}), "resolution:") {
		t.Fatal("no resolution key when unverified")
	}
	persisting := Render(providers.KBEntry{Type: "Incident", Title: "z", Resolution: &providers.AppliedResolution{FixPR: fix, Verdict: "persisting"}}, Meta{})
	if strings.Contains(persisting, "resolution:") {
		t.Fatal("resolution is written for a resolved verdict only")
	}
}

func TestRenderWritesScopeLists(t *testing.T) {
	scoped := Render(providers.KBEntry{
		Type:         "Playbook",
		Title:        "Redis failover",
		Description:  "how to fail over redis",
		Environments: []string{"production", "staging"},
		Clusters:     []string{"prod-eu-west"},
		Tags:         []string{"redis"},
		Body:         "steps",
	}, Meta{Timestamp: "2026-08-18"})

	fm := frontmatterOf(t, scoped)
	wantEnvs := []any{"production", "staging"}
	if got, ok := fm["environments"].([]any); !ok || !reflect.DeepEqual(got, wantEnvs) {
		t.Fatalf("environments = %#v, want %#v\n%s", fm["environments"], wantEnvs, scoped)
	}
	wantClusters := []any{"prod-eu-west"}
	if got, ok := fm["clusters"].([]any); !ok || !reflect.DeepEqual(got, wantClusters) {
		t.Fatalf("clusters = %#v, want %#v\n%s", fm["clusters"], wantClusters, scoped)
	}

	// Scope-less renders (nil or empty slice) must omit both keys and match the
	// v0.25.0 output byte-for-byte.
	const wantUnscoped = "---\n" +
		"type: Playbook\n" +
		"title: Redis failover\n" +
		"description: how to fail over redis\n" +
		"tags:\n" +
		"    - redis\n" +
		"timestamp: \"2026-08-18\"\n" +
		"---\n\n" +
		"steps\n"

	for _, tc := range []struct {
		name string
		envs []string
		cls  []string
	}{
		{"nil slices", nil, nil},
		{"empty slices", []string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Render(providers.KBEntry{
				Type:         "Playbook",
				Title:        "Redis failover",
				Description:  "how to fail over redis",
				Environments: tc.envs,
				Clusters:     tc.cls,
				Tags:         []string{"redis"},
				Body:         "steps",
			}, Meta{Timestamp: "2026-08-18"})
			if strings.Contains(out, "environments:") || strings.Contains(out, "clusters:") {
				t.Fatalf("scope-less render must omit scope keys:\n%s", out)
			}
			if out != wantUnscoped {
				t.Fatalf("scope-less render differs from v0.25.0 output:\ngot:\n%q\nwant:\n%q", out, wantUnscoped)
			}
		})
	}
}
