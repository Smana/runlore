// SPDX-License-Identifier: Apache-2.0

package kbvalidate

import (
	"testing"

	"github.com/Smana/runlore/internal/catalog"
)

func TestValidateReversibleDeletion(t *testing.T) {
	tests := []struct {
		body string
		warn bool
	}{
		{"- delete the old backup files (reversible=true)", true},
		{"- delete the old backup files (reversible)", true},
		{"- Deleting the WAL files is reversible.", true},
		{"- delete the old backup files, which\n  is reversible: true", true},
		{"- delete the old backup files (reversible=false)", false},
		{"- deleting the files is not reversible", false},
		{"- deleting the files is irreversible", false},
		{"- suspend the HelmRelease (reversible)\n- delete the PVC", false},
		{"- increase the memory limit (reversible=true)", false},
	}
	for _, tt := range tests {
		var got []Issue
		for _, iss := range ValidateStructural(catalog.Entry{Type: "Concept", Title: "t", Description: "d",
			Tags: []string{"x"}, Body: "## Resolution\n\n" + tt.body + "\n"}) {
			if iss.Field == "reversible" {
				got = append(got, iss)
			}
		}
		if warned := len(got) > 0; warned != tt.warn {
			t.Errorf("%q: warned = %v, want %v", tt.body, warned, tt.warn)
		}
		for _, iss := range got {
			if iss.Severity != SeverityWarning {
				t.Errorf("%q: must be a warning, not a gate failure", tt.body)
			}
		}
	}
}
