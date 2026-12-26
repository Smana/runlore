// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Smana/runlore/internal/okf"
	"github.com/Smana/runlore/internal/providers"
)

func TestEditEntryOnPR(t *testing.T) {
	addRef := func(raw []byte) ([]byte, bool, error) { return okf.AddAffectedResource(raw, "tooling/harbor") }
	entry := "---\ntype: Incident\nresource: apps/web\n---\n\nbody\n"
	for _, tc := range []struct {
		name        string
		mr          *stubMR
		wantPushed  bool
		wantCommits int
		wantErr     error
		failed      bool
	}{
		{name: "adds the resource", mr: &stubMR{labels: []string{"runlore"}, content: entry}, wantPushed: true, wantCommits: 1},
		{name: "already listed pushes nothing", mr: &stubMR{labels: []string{"runlore"},
			content: "---\ntype: Incident\nresource: tooling/harbor\n---\n\nbody\n"}},
		{name: "not a RunLore MR", mr: &stubMR{content: entry}, wantErr: providers.ErrNotRunLorePR, failed: true},
		{name: "a human's branch", mr: &stubMR{labels: []string{"runlore"}, branch: "fix/typo", content: entry},
			wantErr: providers.ErrNotRunLorePR, failed: true},
		{name: "merged", mr: &stubMR{labels: []string{"runlore"}, state: "merged", content: entry},
			wantErr: providers.ErrPRNotOpen, failed: true},
		{name: "a lost response to a landed commit", mr: &stubMR{labels: []string{"runlore"}, content: entry,
			commitLands: true}, wantPushed: true, wantCommits: 1},
		{name: "a refused commit", mr: &stubMR{labels: []string{"runlore"}, content: entry,
			commitStatus: http.StatusBadRequest}, wantCommits: 1, failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.mr.start(t)
			pushed, err := c.EditEntryOnPR(context.Background(), 84, "runlore: add affected resource tooling/harbor", addRef)
			if (err != nil) != tc.failed || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("err = %v", err)
			}
			if pushed != tc.wantPushed || len(tc.mr.writes()) != tc.wantCommits {
				t.Fatalf("pushed=%v commits=%d, want %v/%d", pushed, len(tc.mr.writes()), tc.wantPushed, tc.wantCommits)
			}
			if tc.wantCommits == 1 && tc.mr.writes()[0]["commit_message"] != "runlore: add affected resource tooling/harbor" {
				t.Fatalf("commit message = %v", tc.mr.writes()[0]["commit_message"])
			}
		})
	}
}
