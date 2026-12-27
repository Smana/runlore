// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

type notedGitOps struct {
	providers.GitOpsProvider
	changes []providers.Change
	diffErr error
}

func (n notedGitOps) Changes(context.Context, providers.TimeWindow, providers.Selector) ([]providers.Change, error) {
	return n.changes, nil
}

func (n notedGitOps) Diff(context.Context, providers.Change) (providers.Diff, error) {
	return providers.Diff{}, n.diffErr
}

// What a change alone does not say (a newer revision that is not deployed, a source nobody
// examined) reaches the model, even when the diff itself cannot be read.
func TestWhatChangedShowsNotes(t *testing.T) {
	for name, diffErr := range map[string]error{"diff read": nil, "diff failed": errors.New("clone refused")} {
		t.Run(name, func(t *testing.T) {
			out, err := WhatChangedTool{GitOps: notedGitOps{diffErr: diffErr, changes: []providers.Change{{
				Workload: providers.Workload{Kind: "Application", Name: "shop", Namespace: "argocd"},
				FromRev:  "c1", ToRev: "c2",
				Notes: []string{"revision c3 is pending, not deployed", "Helm chart web is not examined"},
			}}}}.Call(t.Context(), `{"namespace":"argocd"}`)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"c1..c2", "note: revision c3 is pending, not deployed", "note: Helm chart web is not examined"} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in:\n%s", want, out)
				}
			}
		})
	}
}
