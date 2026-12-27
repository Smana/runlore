// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestDraftLabelsSuggestions(t *testing.T) {
	body := draftKBEntry(providers.Investigation{RootCauses: []providers.Hypothesis{
		{Summary: "disk full", SuggestedAction: "delete the backups"},
		{Summary: "limit too low", SuggestedAction: "increase the memory limit"},
	}}).Body
	for _, want := range []string{
		"- delete the backups ⚠️ may lose data, check first\n",
		"- increase the memory limit\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("draft lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "reversible=") {
		t.Errorf("draft still states reversibility:\n%s", body)
	}
}
