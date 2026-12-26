// SPDX-License-Identifier: Apache-2.0

package curate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

// closeRecorder is a Forge that records the order of the writes a close makes, and can
// fail any one of them.
type closeRecorder struct {
	fakeForge
	commentErr, labelErr error
	ops                  []string
}

func (f *closeRecorder) Comment(context.Context, int, string) error {
	f.ops = append(f.ops, "comment")
	return f.commentErr
}

func (f *closeRecorder) ReplaceLabel(_ context.Context, _ int, remove, add string) error {
	f.ops = append(f.ops, "label -"+remove+" +"+add)
	return f.labelErr
}

func (f *closeRecorder) Close(context.Context, int) error {
	f.ops = append(f.ops, "close")
	return nil
}

func TestAutoClosedPRIsNotARejection(t *testing.T) {
	for _, c := range []struct {
		name       string
		labels     []string
		wantReason string
		rejects    bool
	}{
		{"closed by RunLore", []string{"runlore", "triggered", "runlore-auto-closed"}, "", false},
		{"a human then says not-kb-worthy", []string{"runlore", "runlore-auto-closed", "not-kb-worthy"}, "not-kb-worthy", true},
		{"a human then says wontfix", []string{"runlore", "runlore-auto-closed", "wontfix"}, "wontfix", true},
		{"a human then says needs-work", []string{"runlore", "runlore-auto-closed", "needs-work"}, "", false},
		{"closed by a human", []string{"runlore", "triggered"}, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := ClosedPRSuppression{Forge: fakeClosedPRs{prs: []providers.CuratedIssue{
				{Number: 190, Labels: c.labels, Body: providers.FingerprintMarker("fp1")},
			}}}
			got, err := src.Suppressed(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			se, ok := got["fp1"]
			if ok != c.rejects || se.Reason != c.wantReason {
				t.Fatalf("suppressed=%v reason=%q, want suppressed=%v reason=%q", ok, se.Reason, c.rejects, c.wantReason)
			}
		})
	}
}

func TestCloseAsRunLoreStopsAtTheFirstFailure(t *testing.T) {
	const label = "label - +runlore-auto-closed"
	for _, c := range []struct {
		name       string
		commentErr error
		labelErr   error
		wantOps    []string
	}{
		{"all good", nil, nil, []string{"comment", label, "close"}},
		{"no comment, no label, no close", errors.New("x"), nil, []string{"comment"}},
		{"no label, no close", nil, errors.New("x"), []string{"comment", label}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &closeRecorder{commentErr: c.commentErr, labelErr: c.labelErr}
			err := closeAsRunLore(context.Background(), f, 7, "why")
			if !slices.Equal(f.ops, c.wantOps) {
				t.Fatalf("ops=%q, want %q", f.ops, c.wantOps)
			}
			if wantErr := c.commentErr != nil || c.labelErr != nil; (err != nil) != wantErr {
				t.Fatalf("err=%v, want error=%v", err, wantErr)
			}
		})
	}
}

// Each pass that closes a PR must mark it, or its close reads back as a human "no".
func TestEveryCuratePassMarksWhatItCloses(t *testing.T) {
	now := lifecycleNow()
	for _, c := range []struct {
		name string
		prs  []providers.CuratedIssue
		pass func(f Forge) Pass
	}{
		{"stale sweep", []providers.CuratedIssue{
			{Number: 2, Labels: []string{"runlore"}, UpdatedAt: now.Add(-40 * 24 * time.Hour)},
		}, func(f Forge) Pass {
			return Lifecycle{Forge: f, StaleAfter: 24 * time.Hour, Now: func() time.Time { return now }, Log: discardLog()}
		}},
		{"dedup", []providers.CuratedIssue{
			{Number: 1, Body: body("fp1")}, {Number: 2, Body: body("fp1")},
		}, func(f Forge) Pass { return Dedup{Forge: f, Log: discardLog()} }},
		{"suppress", []providers.CuratedIssue{
			{Number: 2, Body: body("fp1"), Labels: []string{"runlore"}},
		}, func(f Forge) Pass {
			return Suppress{Forge: f, Log: discardLog(), Source: ClosedPRSuppression{Forge: fakeClosedPRs{
				prs: []providers.CuratedIssue{{Number: 1, Body: body("fp1")}},
			}}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &closeRecorder{fakeForge: fakeForge{prs: c.prs}}
			if err := c.pass(f).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := []string{"comment", "label - +runlore-auto-closed", "close"}
			if !slices.Equal(f.ops, want) {
				t.Fatalf("ops=%q, want %q", f.ops, want)
			}
		})
	}
}

// An open PR that carries the mark was reopened by someone: its next close may be a
// human's, so the mark has to go, whether or not the stale sweep is on.
func TestLifecycleUnmarksAReopenedPR(t *testing.T) {
	now := lifecycleNow()
	const unlabel = "label -runlore-auto-closed +"
	for _, c := range []struct {
		name       string
		staleAfter time.Duration
		labelErr   error
	}{
		{"stale sweep on", 24 * time.Hour, nil},
		{"stale sweep off", 0, nil},
		{"removal fails", 24 * time.Hour, errors.New("x")},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &closeRecorder{labelErr: c.labelErr, fakeForge: fakeForge{prs: []providers.CuratedIssue{
				{Number: 2, Labels: []string{"runlore", "runlore-auto-closed"}, UpdatedAt: now.Add(-40 * 24 * time.Hour)},
			}}}
			l := Lifecycle{Forge: f, StaleAfter: c.staleAfter, Now: func() time.Time { return now }, Log: discardLog()}
			if err := l.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.ops, []string{unlabel}) {
				t.Fatalf("ops=%q, want only %q: a reopened PR is not closed in the same run", f.ops, unlabel)
			}
		})
	}
}

func TestDryRunNeitherClosesNorMarks(t *testing.T) {
	now := lifecycleNow()
	old := now.Add(-40 * 24 * time.Hour)
	inner := &closeRecorder{fakeForge: fakeForge{prs: []providers.CuratedIssue{
		{Number: 1, Labels: []string{"runlore"}, UpdatedAt: old},
		{Number: 2, Labels: []string{"runlore", "runlore-auto-closed"}, UpdatedAt: old},
	}}}
	g := Guard{Inner: &recordingGuarded{fakeGuarded: &fakeGuarded{}, rec: inner}, DryRun: true, Log: discardLog()}
	l := Lifecycle{Forge: g, StaleAfter: 24 * time.Hour, Now: func() time.Time { return now }, Log: discardLog()}
	if err := l.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(inner.ops) != 0 {
		t.Fatalf("dry-run must write nothing, got %q", inner.ops)
	}
}

// recordingGuarded is the full guarded surface, with a closeRecorder behind the calls a
// close makes.
type recordingGuarded struct {
	*fakeGuarded
	rec *closeRecorder
}

func (g *recordingGuarded) ListPRsByLabel(ctx context.Context, l string) ([]providers.CuratedIssue, error) {
	return g.rec.ListPRsByLabel(ctx, l)
}

func (g *recordingGuarded) Comment(ctx context.Context, n int, b string) error {
	return g.rec.Comment(ctx, n, b)
}

func (g *recordingGuarded) ReplaceLabel(ctx context.Context, n int, remove, add string) error {
	return g.rec.ReplaceLabel(ctx, n, remove, add)
}

func (g *recordingGuarded) Close(ctx context.Context, n int) error { return g.rec.Close(ctx, n) }
