// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestDraftGivesAnUnreviewedCauseNoPercentage(t *testing.T) {
	body := draftKBEntry(providers.Investigation{Title: "x", Confidence: 0.9, RootCauses: []providers.Hypothesis{
		{Summary: "judged", Confidence: 0.9, Evidence: []string{"e"}},
		{Summary: "skipped", Confidence: 0.4, Unreviewed: true},
	}}).Body
	if !strings.Contains(body, "**skipped** (not reviewed)") || strings.Contains(body, "40%") {
		t.Errorf("draft:\n%s", body)
	}
}
