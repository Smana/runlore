// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

type fakeForge struct {
	issues     []providers.CuratedIssue
	comments   map[int]string
	relabelled map[int][2]string // number -> {remove, add}
}

func (f *fakeForge) ListIssuesByLabel(context.Context, string) ([]providers.CuratedIssue, error) {
	return f.issues, nil
}
func (f *fakeForge) CommentOnIssue(_ context.Context, n int, body string) error {
	if f.comments == nil {
		f.comments = map[int]string{}
	}
	f.comments[n] = body
	return nil
}
func (f *fakeForge) ReplaceLabel(_ context.Context, n int, remove, add string) error {
	if f.relabelled == nil {
		f.relabelled = map[int][2]string{}
	}
	f.relabelled[n] = [2]string{remove, add}
	return nil
}

func TestReinvestigatorPollOnce(t *testing.T) {
	forge := &fakeForge{issues: []providers.CuratedIssue{
		{Number: 7, Title: "HarborInstallFailed", Labels: []string{"runlore", "reinvestigate"}},
		{Number: 8, Title: "drive-by issue", Labels: []string{"reinvestigate"}}, // no runlore label → skipped
	}}
	var ranTitle string
	r := &Reinvestigator{
		Forge: forge,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Run: func(_ context.Context, req Request) (providers.Investigation, error) {
			ranTitle = req.Title
			return providers.Investigation{
				Confidence: 0.7,
				RootCauses: []providers.Hypothesis{{Summary: "stuck HelmRelease", Confidence: 0.7, Evidence: []string{"exceeded retries"}}},
			}, nil
		},
	}
	r.pollOnce(context.Background())

	if ranTitle != "HarborInstallFailed" {
		t.Fatalf("re-run used title %q, want the issue title", ranTitle)
	}
	c, ok := forge.comments[7]
	if !ok || !strings.Contains(c, "re-investigation") || !strings.Contains(c, "stuck HelmRelease") {
		t.Fatalf("expected a findings comment on issue 7, got %q", c)
	}
	if forge.relabelled[7] != [2]string{ReinvestigateLabel, "investigating"} {
		t.Fatalf("expected label %s→investigating, got %v", ReinvestigateLabel, forge.relabelled[7])
	}
	// The drive-by issue (no "runlore" label) must be ignored entirely.
	if _, ok := forge.comments[8]; ok {
		t.Fatal("issue #8 lacks the runlore provenance label and must not be re-investigated")
	}
}

func TestReinvestCommentIsInert(t *testing.T) {
	const text = "<img src=x> ![a](b)"
	body := reinvestComment(providers.Investigation{
		RootCauses: []providers.Hypothesis{{Summary: text, Evidence: []string{text}, SuggestedAction: text}},
		Unresolved: []string{text},
	})
	if strings.Contains(body, "<img") || strings.Contains(body, "![") || strings.Count(body, "&lt;img") != 4 {
		t.Errorf("got\n%s", body)
	}
}

func TestReinvestigatorHandlesErrClusterNotConfigured(t *testing.T) {
	forge := &fakeForge{issues: []providers.CuratedIssue{
		{Number: 42, Title: "OOMKilled", Labels: []string{"runlore", ReinvestigateLabel}},
	}}
	r := &Reinvestigator{
		Forge: forge,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Run: func(_ context.Context, _ Request) (providers.Investigation, error) {
			return providers.Investigation{}, fmt.Errorf("%w: %q", ErrClusterNotConfigured, "")
		},
	}
	r.pollOnce(context.Background())

	c, ok := forge.comments[42]
	if !ok {
		t.Fatal("expected a skip comment on issue 42")
	}
	if !strings.Contains(c, "lore investigate --cluster") {
		t.Errorf("skip comment should suggest lore investigate --cluster, got %q", c)
	}
	if got := forge.relabelled[42]; got != [2]string{ReinvestigateLabel, ""} {
		t.Fatalf("relabelled[42] = %v, want [%q, \"\"]", got, ReinvestigateLabel)
	}
}
