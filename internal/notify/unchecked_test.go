// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func gapped() providers.Investigation {
	inv := providers.Investigation{Title: "web down", DataGaps: []string{"no traces for web"}}
	for i := range 7 {
		inv.Unchecked = append(inv.Unchecked, fmt.Sprintf("source %d <!channel> (boom)", i))
	}
	return inv
}

// gapsInOrder asserts that want appears in out in this order.
func gapsInOrder(t *testing.T, out string, want ...string) {
	t.Helper()
	rest := out
	for _, w := range want {
		_, after, found := strings.Cut(rest, w)
		if !found {
			t.Fatalf("%q missing or out of order in:\n%s", w, out)
		}
		rest = after
	}
}

func TestUncheckedRenderedPlainText(t *testing.T) {
	out := Format(gapped())
	gapsInOrder(t, out, "*Data gaps:*", "not checked: source 0", "not checked: source 4", "and 2 more", "no traces for web")
	if n := strings.Count(out, "not checked: "); n != 5 {
		t.Fatalf("%d \"not checked:\" lines, want 5:\n%s", n, out)
	}
}

func TestUncheckedRenderedSlack(t *testing.T) {
	raw, err := json.Marshal(detailBlocks(gapped()))
	if err != nil {
		t.Fatal(err)
	}
	// encoding/json writes & as \u0026.
	out := strings.ReplaceAll(string(raw), `\u0026`, "&")
	gapsInOrder(t, out, "Data gaps", "not checked: source 0 &lt;!channel&gt;", "not checked: source 4", "and 2 more", "no traces for web")
	if n := strings.Count(out, "not checked: "); n != 5 {
		t.Fatalf("%d \"not checked:\" lines, want 5:\n%s", n, out)
	}
	if strings.Contains(out, `<!channel>`) || strings.Contains(out, `\u003c!channel`) {
		t.Fatalf("unescaped gap text:\n%s", out)
	}
}

func TestUncheckedAccountsForInconclusive(t *testing.T) {
	inv := providers.Investigation{Verdict: providers.VerdictInconclusive, Unchecked: []string{"pod_logs (forbidden)"}}
	lead, bullets := inconclusiveAccount(inv)
	if lead != inconclusiveAccountHeader || !slices.Equal(bullets, []string{"not checked: pod_logs (forbidden)"}) {
		t.Fatalf("lead=%q bullets=%q", lead, bullets)
	}
	if strings.Contains(Format(inv), unaccountedInconclusiveNotice) {
		t.Fatal("a card that names what was not checked must not claim there is no data gap")
	}
	inv.RuledOut = []string{"bad image"}
	if _, bullets = inconclusiveAccount(inv); !slices.Equal(bullets, []string{"bad image"}) {
		t.Fatalf("refutations stay the account over unchecked sources, got %q", bullets)
	}
}

func TestUncheckedInPayload(t *testing.T) {
	p := NewPayload(gapped())
	if len(p.Unchecked) != 7 {
		t.Fatalf("Unchecked = %q", p.Unchecked)
	}
}
