// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"testing"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

// The forge masks addresses in the marker, so the finding's own name must be compared the
// same way, or a repeat of the same fault opens a second draft.
func TestMaskedResourceIsStillTheSameResource(t *testing.T) {
	inv := providers.Investigation{Resource: providers.Workload{Namespace: "iam", Name: "jane@example.com"}}
	pr := providers.CuratedIssue{Number: 7, Title: "t",
		Body: providers.IdentityMarker(redact.EmailsIn(providers.Identity{Resource: "iam/jane@example.com", Cause: "c"}))}
	if _, _, ok := prRecord(pr, "", sharedResource(inv)); !ok {
		t.Fatal("the draft of the same resource was not recognised")
	}
	other := providers.Investigation{Resource: providers.Workload{Namespace: "apps", Name: "web"}}
	if _, _, ok := prRecord(pr, "", sharedResource(other)); ok {
		t.Fatal("an unrelated resource matched")
	}
}
