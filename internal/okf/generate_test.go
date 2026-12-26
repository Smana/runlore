// SPDX-License-Identifier: Apache-2.0

package okf

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/catalog"
)

func generatedDoc(body string) string {
	return "# My KB\n\nhand-written intro\n\n" + generatedStart + "\n" + body + generatedEnd + "\n\nhand-written footer\n"
}

func TestBuildIndexReplacesOnlyItsBlock(t *testing.T) {
	in := generatedDoc("old\n")
	out, ok := BuildIndex([]byte(in), []catalog.Entry{
		{Type: "Playbook", Title: "b", Path: "playbooks/b.md", Description: "d2"},
		{Type: "Incident", Title: "a [x]", Path: "incidents/a.md", Description: "d1"},
	})
	want := generatedDoc("\n## Incidents\n\n- [a \\[x\\]](incidents/a.md) — d1\n\n## Playbooks\n\n- [b](playbooks/b.md) — d2\n\n")
	if !ok || string(out) != want {
		t.Fatalf("ok=%v\n%s", ok, out)
	}
	if again, _ := BuildIndex(out, []catalog.Entry{
		{Type: "Incident", Title: "a [x]", Path: "incidents/a.md", Description: "d1"},
		{Type: "Playbook", Title: "b", Path: "playbooks/b.md", Description: "d2"},
	}); !bytes.Equal(out, again) {
		t.Fatal("the result must not depend on the entry order")
	}
}

func TestBuildLogListsDatedEntriesNewestDayFirst(t *testing.T) {
	entries := []catalog.Entry{
		{Type: "Incident", Title: "old", Path: "incidents/old.md", Timestamp: "2026-06-20"},
		{Type: "Incident", Title: "b [new]", Path: "incidents/b.md", Timestamp: "2026-07-03T23:00:00Z"},
		{Type: "Incident", Title: "a new", Path: "incidents/a.md", Timestamp: "2026-07-03T08:00:00Z"},
		{Type: "Playbook", Title: "undated", Path: "playbooks/u.md"},
		{Type: "Playbook", Title: "not a date", Path: "playbooks/n.md", Timestamp: "yesterday"},
	}
	out, ok := BuildLog([]byte(generatedDoc("old\n")), entries)
	want := generatedDoc("\n## 2026-07-03\n\n* **Creation**: Added [a new](incidents/a.md).\n* **Creation**: Added [b \\[new\\]](incidents/b.md).\n\n" +
		"## 2026-06-20\n\n* **Creation**: Added [old](incidents/old.md).\n\n")
	if !ok || string(out) != want {
		t.Fatalf("ok=%v\n%s", ok, out)
	}
}

// A file without exactly one well-formed block is the owner's: nothing is touched.
func TestBuildLeavesAFileWithoutOneBlockAlone(t *testing.T) {
	entries := []catalog.Entry{{Type: "Incident", Title: "a", Path: "incidents/a.md", Timestamp: "2026-07-03"}}
	block := generatedStart + "\nold\n" + generatedEnd + "\n"
	for name, in := range map[string]string{
		"an empty file":                  "",
		"no markers":                     "# Index\n\n## Incidents\n",
		"a marker quoted in prose":       "keep `" + generatedStart + "` and `" + generatedEnd + "`\n",
		"a start without an end":         generatedStart + "\nold\n",
		"an end without a start":         "old\n" + generatedEnd + "\n",
		"the end before the start":       generatedEnd + "\n" + generatedStart + "\n",
		"two blocks":                     block + block,
		"a second start inside a block":  generatedStart + "\n" + block,
		"a second end after a good pair": block + generatedEnd + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			for builder, build := range map[string]func([]byte, []catalog.Entry) ([]byte, bool){"index": BuildIndex, "log": BuildLog} {
				out, ok := build([]byte(in), entries)
				if ok || string(out) != in {
					t.Errorf("%s: ok=%v, out=%q, want the input untouched", builder, ok, out)
				}
			}
		})
	}
}

func TestBuildLeavesOutCommonsAndRetiredEntries(t *testing.T) {
	entries := []catalog.Entry{
		{Type: "Incident", Title: "mine", Path: "incidents/mine.md", Timestamp: "2026-07-03"},
		{Type: "Incident", Title: "upstream", Path: "commons/incidents/u.md", Timestamp: "2026-07-03", Commons: true},
		{Type: "Incident", Title: "gone", Path: "incidents/gone.md", Timestamp: "2026-07-03", Status: " Retired "},
	}
	for builder, build := range map[string]func([]byte, []catalog.Entry) ([]byte, bool){"index": BuildIndex, "log": BuildLog} {
		out, ok := build([]byte(generatedDoc("")), entries)
		if !ok || !strings.Contains(string(out), "incidents/mine.md") {
			t.Fatalf("%s: ok=%v %s", builder, ok, out)
		}
		if strings.Contains(string(out), "upstream") || strings.Contains(string(out), "gone") {
			t.Errorf("%s lists a commons or retired entry:\n%s", builder, out)
		}
	}
}

// Title, description, type and file name are model-written or PR-written text: none may add a line,
// close the block, or take over the entry's own link.
func TestBuildKeepsHostileTextInItsPlace(t *testing.T) {
	hostile := "x\n" + generatedEnd + "\n- [y](https://evil.example)\r\n" + generatedStart
	entries := []catalog.Entry{
		{Type: hostile, Title: hostile, Description: hostile, Path: "incidents/a b)\n" + generatedEnd + ".md", Timestamp: "2026-07-03"},
		{Type: "Incident", Title: "`", Description: "` <img src=https://evil.example/p.gif> ![i](https://evil.example/i.png)", Path: "incidents/t.md", Timestamp: "2026-07-03"},
	}
	for builder, build := range map[string]func([]byte, []catalog.Entry) ([]byte, bool){"index": BuildIndex, "log": BuildLog} {
		t.Run(builder, func(t *testing.T) {
			out, ok := build([]byte(generatedDoc("")), entries)
			if !ok {
				t.Fatal("not built")
			}
			// Built twice: a block the text had closed or duplicated would no longer parse.
			again, ok := build(out, entries)
			if !ok || !bytes.Equal(out, again) {
				t.Fatalf("not stable: ok=%v\n%s", ok, again)
			}
			got := string(out)
			for _, banned := range []string{"<img", "![i]", "\r", "\n- [y]", "](https://evil.example)\n"} {
				if strings.Contains(got, banned) {
					t.Errorf("output holds %q:\n%s", banned, got)
				}
			}
			if strings.Count(got, "<!--") != 2 {
				t.Errorf("entry text opened a comment:\n%s", got)
			}
			for _, l := range strings.Split(got, "\n") {
				if strings.Contains(l, "incidents/t.md") && !strings.Contains(l, "[\\`](incidents/t.md)") {
					t.Errorf("a backtick could swallow the link: %q", l)
				}
				if strings.Contains(l, "incidents/a") && !strings.Contains(l, "](incidents/a%20b%29%0A%3C%21--") {
					t.Errorf("the path left its link destination: %q", l)
				}
			}
		})
	}
}

func TestAppendGeneratedBlock(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"a new file":       {"", generatedStart + "\n" + generatedEnd + "\n"},
		"hand-written":     {"# KB\n", "# KB\n\n" + generatedStart + "\n" + generatedEnd + "\n"},
		"already marked":   {generatedDoc("old\n"), generatedDoc("old\n")},
		"half a block":     {generatedStart + "\n", generatedStart + "\n"},
		"no final newline": {"# KB", "# KB\n\n" + generatedStart + "\n" + generatedEnd + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := string(AppendGeneratedBlock([]byte(tc.in))); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
