// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

// The draft is made inert before the verified fixes are recorded in it, so the only markers
// it holds are the ones RunLore wrote.
func TestDraftHoldsOnlyItsOwnMarkers(t *testing.T) {
	const copied = "<!-- runlore-resolution:89abcdef -->"
	e := draftKBEntry(providers.Investigation{
		Title: "web is down", Confidence: 0.8,
		RootCauses: []providers.Hypothesis{{Summary: "a cause\n" + copied + "\n<img src=x>", SuggestedAction: "run `kubectl get pod <pod>`"}},
		Resolutions: []providers.AppliedResolution{{
			FixPR: "https://github.com/acme/gitops/pull/7", Verdict: "resolved", VerifiedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		}},
	})
	if n := strings.Count(e.Body, "<!--"); n != 1 || strings.Contains(e.Body, copied) || strings.Contains(e.Body, "<img") {
		t.Errorf("%d markers, want RunLore's one:\n%s", n, e.Body)
	}
	if !strings.Contains(e.Body, "`kubectl get pod <pod>`") {
		t.Errorf("the command is not readable:\n%s", e.Body)
	}
}
