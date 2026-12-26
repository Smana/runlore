// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

// fakeComparer gives one canned answer and keeps what it was asked.
type fakeComparer struct {
	match   samecause.Match
	err     error
	calls   int
	finding samecause.Finding
	cands   []samecause.Candidate
}

func (f *fakeComparer) Compare(_ context.Context, fi samecause.Finding, c []samecause.Candidate) (samecause.Match, error) {
	f.calls++
	f.finding, f.cands = fi, c
	return f.match, f.err
}

// draftForge is a fakeForge whose open PRs carry an editable draft.
type draftForge struct {
	fakeForge
	listErr   error
	upsertErr error
	draft     string
	edits     []int // PR numbers whose draft was really changed
}

func (f *draftForge) ListPRsByLabel(ctx context.Context, l string) ([]providers.CuratedIssue, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.fakeForge.ListPRsByLabel(ctx, l)
}

func (f *draftForge) UpsertRepeatComment(ctx context.Context, n int, r providers.Repeat) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	return f.fakeForge.UpsertRepeatComment(ctx, n, r)
}

func (f *draftForge) EditEntryOnPR(_ context.Context, n int, _ string, edit func([]byte) ([]byte, bool, error)) (bool, error) {
	out, changed, err := edit([]byte(f.draft))
	if err != nil || !changed {
		return false, err
	}
	f.draft = string(out)
	f.edits = append(f.edits, n)
	return true, nil
}

// entryCatalog serves merged entries. It also answers the exact-fingerprint lookup,
// so a test proves the by-cause path does not use it.
type entryCatalog []catalog.Entry

func (e entryCatalog) Entries() []catalog.Entry                              { return e }
func (entryCatalog) SearchScored(string, int) ([]catalog.ScoredEntry, error) { return nil, nil }
func (e entryCatalog) FindFingerprint(fp string) (catalog.Entry, bool) {
	for _, x := range e {
		if x.Fingerprint == fp {
			return x, true
		}
	}
	return catalog.Entry{}, false
}

type fakeProposer struct{ calls []string }

func (p *fakeProposer) ProposeAffected(_ context.Context, path, ref string) error {
	p.calls = append(p.calls, path+"|"+ref)
	return nil
}

const draftEntry = "---\ntype: Incident\nresource: infra/karpenter\n---\n\nbody\n"

// rotation is a finding that blames karpenter and alerted on tooling/harbor.
func rotation() providers.Investigation {
	inv := goodFinding()
	inv.TriggerKey = "trig-1"
	inv.Resource = providers.Workload{Namespace: "infra", Name: "karpenter"}
	inv.AlertResource = providers.Workload{Namespace: "tooling", Name: "harbor"}
	return inv
}

func merged(path string) catalog.Entry {
	return catalog.Entry{Path: path, Title: "Node rotation", Description: "a node was rotated", Resource: "infra/karpenter"}
}

func openPR(n int, id providers.Identity, extra ...string) providers.CuratedIssue {
	return providers.CuratedIssue{Number: n, Title: fmt.Sprintf("KB: draft %d", n),
		Body: strings.Join(append(extra, providers.IdentityMarker(id)), "\n")}
}

func markedBody(inv providers.Investigation) string {
	return providers.PossibleDuplicateHeading + "\n\nflagged\n\n" + providers.FingerprintMarker(DupFingerprint(inv))
}

func TestCurateByCause(t *testing.T) {
	const path = "incidents/rotation.md"
	id := providers.Identity{Resource: "infra/karpenter", Cause: "a node was rotated"}
	listed := merged(path)
	listed.AffectedResources = []string{"tooling/harbor"}
	same := func(id string) samecause.Match { return samecause.Match{ID: id, Confidence: 0.95} }
	inv := rotation()

	type want struct {
		calls     int      // comparisons
		candIDs   []string // nil: not checked
		filed     bool
		suspect   string // path or "#N" of SuspectedDuplicate
		confirms  int
		proposals []string
		repeatOn  []int
		sameCause bool
		edited    []int
	}
	for _, tc := range []struct {
		name      string
		entries   []catalog.Entry
		prs       []providers.CuratedIssue
		listErr   error
		upsertErr error
		draft     string
		match     samecause.Match
		err       error
		want      want
	}{
		{name: "no record shares an object",
			entries: []catalog.Entry{{Path: "incidents/other.md", Resource: "apps/other"}},
			prs:     []providers.CuratedIssue{openPR(3, providers.Identity{Resource: "apps/other", Cause: "x"})},
			want:    want{filed: true}},
		{name: "same cause, merged entry, new affected resource",
			entries: []catalog.Entry{merged(path)}, match: same(path),
			want: want{calls: 1, confirms: 1, proposals: []string{path + "|tooling/harbor"}}},
		{name: "same cause, merged entry, resource already listed",
			entries: []catalog.Entry{listed}, match: same(path),
			want: want{calls: 1, confirms: 1}},
		{name: "same cause, open PR",
			prs: []providers.CuratedIssue{openPR(12, id)}, draft: draftEntry, match: same("pr-12"),
			want: want{calls: 1, candIDs: []string{"pr-12"}, repeatOn: []int{12}, sameCause: true, edited: []int{12}}},
		{name: "same cause, open PR, resource already on the draft",
			prs: []providers.CuratedIssue{openPR(12, id)}, match: same("pr-12"),
			draft: "---\ntype: Incident\nresource: infra/karpenter\naffected_resources:\n  - tooling/harbor\n---\n\nbody\n",
			want:  want{calls: 1, repeatOn: []int{12}, sameCause: true}},
		{name: "confidence between the bars",
			entries: []catalog.Entry{merged(path)}, match: samecause.Match{ID: path, Confidence: 0.7},
			want: want{calls: 1, filed: true, suspect: path}},
		{name: "confidence below the bars",
			entries: []catalog.Entry{merged(path)}, match: samecause.Match{ID: path, Confidence: 0.2},
			want: want{calls: 1, filed: true}},
		{name: "none of them",
			entries: []catalog.Entry{merged(path)}, match: samecause.Match{Confidence: 0.99},
			want: want{calls: 1, filed: true}},
		{name: "comparer error",
			entries: []catalog.Entry{merged(path)}, prs: []providers.CuratedIssue{openPR(12, id)}, err: errors.New("down"),
			want: want{calls: 1, filed: true, suspect: path}},
		{name: "comparer error, only an open PR",
			prs: []providers.CuratedIssue{openPR(12, id)}, err: errors.New("down"),
			want: want{calls: 1, filed: true, suspect: "#12"}},
		{name: "comparer error again, same fingerprint, marked PR open",
			prs: []providers.CuratedIssue{{Number: 14, Title: "KB: x", Body: markedBody(inv)}}, err: errors.New("down"),
			want: want{calls: 1, repeatOn: []int{14}}},
		{name: "the comment on the marked PR fails",
			prs: []providers.CuratedIssue{{Number: 14, Title: "KB: x", Body: markedBody(inv)}}, err: errors.New("down"),
			upsertErr: errors.New("403"),
			want:      want{calls: 1, filed: true, suspect: "#14"}},
		{name: "different cause on the same fingerprint as a merged entry",
			entries: []catalog.Entry{{Path: path, Fingerprint: DupFingerprint(inv), Resource: "apps/elsewhere"}},
			match:   samecause.Match{Confidence: 0.9},
			want:    want{calls: 1, candIDs: []string{path}, filed: true}},
		{name: "retired, draft and commons entries",
			entries: []catalog.Entry{
				{Path: "a.md", Resource: "infra/karpenter", Status: "retired"},
				{Path: "b.md", Resource: "infra/karpenter", Status: "draft"},
				{Path: "c.md", Resource: "infra/karpenter", Commons: true},
			},
			want: want{filed: true}},
		{name: "a record matched through the alerting side or an affected resource",
			entries: []catalog.Entry{
				{Path: "a.md", Resource: "apps/x", AlertResource: "tooling/harbor"},
				{Path: "b.md", Resource: "apps/y", AffectedResources: []string{"tooling/harbor-59598dbd57-ltkzw"}},
			},
			match: samecause.Match{},
			want:  want{calls: 1, candIDs: []string{"a.md", "b.md"}, filed: true}},
		{name: "open PR without an identity marker, same fingerprint",
			prs:   []providers.CuratedIssue{{Number: 9, Title: "KB: old draft", Body: providers.FingerprintMarker(DupFingerprint(inv))}},
			match: samecause.Match{},
			want:  want{calls: 1, candIDs: []string{"pr-9"}, filed: true}},
		{name: "listing open PRs fails",
			entries: []catalog.Entry{merged(path)}, listErr: errors.New("502"), match: same(path),
			want: want{calls: 1, confirms: 1, proposals: []string{path + "|tooling/harbor"}}},
		{name: "listing open PRs fails, nothing merged",
			listErr: errors.New("502"),
			want:    want{filed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &draftForge{fakeForge: fakeForge{openPRs: tc.prs}, listErr: tc.listErr, upsertErr: tc.upsertErr, draft: tc.draft}
			cmp := &fakeComparer{match: tc.match, err: tc.err}
			sink, prop := &recordingSink{}, &fakeProposer{}
			c := newCurator(&f.fakeForge, entryCatalog(tc.entries))
			c.Forge, c.Comparer, c.Confirmations, c.Proposer = f, cmp, sink, prop
			c.DedupSkipAbove, c.DedupAnnotateAbove = 0.9, 0.5

			if _, err := c.Curate(context.Background(), rotation()); err != nil {
				t.Fatalf("Curate: %v", err)
			}
			if cmp.calls != tc.want.calls {
				t.Fatalf("comparisons = %d, want %d (%+v)", cmp.calls, tc.want.calls, cmp.cands)
			}
			if tc.want.candIDs != nil {
				var ids []string
				for _, x := range cmp.cands {
					ids = append(ids, x.ID)
				}
				if !slices.Equal(ids, tc.want.candIDs) {
					t.Fatalf("candidates = %v, want %v", ids, tc.want.candIDs)
				}
			}
			if filed := f.openedPR != nil; filed != tc.want.filed {
				t.Fatalf("filed = %v, want %v", filed, tc.want.filed)
			}
			if tc.want.filed {
				got := ""
				if s := f.openedPR.SuspectedDuplicate; s != nil {
					got = s.Path
					if s.Number != 0 {
						got = fmt.Sprintf("#%d", s.Number)
					}
				}
				if got != tc.want.suspect {
					t.Fatalf("suspect = %q, want %q", got, tc.want.suspect)
				}
				if f.openedPR.Cause != "IAM quota exceeded" {
					t.Fatalf("cause = %q", f.openedPR.Cause)
				}
			}
			if len(sink.calls) != tc.want.confirms {
				t.Fatalf("confirms = %v, want %d", sink.calls, tc.want.confirms)
			}
			if !slices.Equal(prop.calls, tc.want.proposals) {
				t.Fatalf("proposals = %v, want %v", prop.calls, tc.want.proposals)
			}
			if !slices.Equal(f.commented, tc.want.repeatOn) || !slices.Equal(f.edits, tc.want.edited) {
				t.Fatalf("repeats on %v (want %v), edits %v (want %v)", f.commented, tc.want.repeatOn, f.edits, tc.want.edited)
			}
			if len(f.repeats) > 0 && f.repeats[0].SameCause != tc.want.sameCause {
				t.Fatalf("SameCause = %v, want %v", f.repeats[0].SameCause, tc.want.sameCause)
			}
			if len(tc.want.edited) > 0 && !strings.Contains(f.draft, "- tooling/harbor") {
				t.Fatalf("draft lacks the affected resource:\n%s", f.draft)
			}
		})
	}
}

// A finding that names only a namespace has no resource to list.
func TestCurateByCauseProposesNoBareNamespace(t *testing.T) {
	entry := merged("incidents/a.md")
	entry.Resource = "tooling"
	prop := &fakeProposer{}
	c := newCurator(&fakeForge{}, entryCatalog{entry})
	c.Comparer, c.Proposer = &fakeComparer{match: samecause.Match{ID: entry.Path, Confidence: 1}}, prop
	c.DedupSkipAbove, c.DedupAnnotateAbove = 0.9, 0.5
	inv := goodFinding()
	inv.Resource = providers.Workload{Name: "tooling"}
	inv.AlertResource = providers.Workload{}
	if _, err := c.Curate(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	if len(prop.calls) != 0 {
		t.Fatalf("proposals = %v", prop.calls)
	}
}

// The finding, the candidates and their order: merged entries first, then the newest
// PRs, eight at most, each named by an ID that cannot collide or read as "none".
func TestCurateByCauseCandidates(t *testing.T) {
	var entries entryCatalog
	for i := range 3 {
		entries = append(entries, merged(fmt.Sprintf("incidents/e%d.md", i)))
	}
	var prs []providers.CuratedIssue
	for i := 1; i <= 9; i++ {
		prs = append(prs, openPR(i, providers.Identity{AlertResource: "tooling/harbor", Cause: fmt.Sprintf("cause %d", i)}))
	}
	cmp := &fakeComparer{}
	c := newCurator(&fakeForge{openPRs: prs}, entries)
	c.Comparer = cmp

	if _, err := c.Curate(context.Background(), rotation()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range cmp.cands {
		ids = append(ids, x.ID)
	}
	want := []string{"incidents/e0.md", "incidents/e1.md", "incidents/e2.md", "pr-9", "pr-8", "pr-7", "pr-6", "pr-5"}
	if !slices.Equal(ids, want) {
		t.Fatalf("candidates = %v, want %v", ids, want)
	}
	if got := cmp.cands[0]; got.Cause != "a node was rotated" || got.Title != "Node rotation" || got.Resource != "infra/karpenter" {
		t.Errorf("merged candidate = %+v", got)
	}
	if got := cmp.cands[3]; got.Cause != "cause 9" || got.AlertResource != "tooling/harbor" || got.Title != "KB: draft 9" {
		t.Errorf("PR candidate = %+v", got)
	}
	if want := (samecause.Finding{Resource: "infra/karpenter", AlertResource: "tooling/harbor", Cause: "IAM quota exceeded"}); cmp.finding != want {
		t.Errorf("finding = %+v", cmp.finding)
	}
}

// A marker-less PR is compared with its title standing in for the cause.
func TestCurateByCauseUsesTheTitleAsCause(t *testing.T) {
	inv := rotation()
	cmp := &fakeComparer{}
	c := newCurator(&fakeForge{openPRs: []providers.CuratedIssue{
		{Number: 9, Title: "KB: old draft", Body: providers.FingerprintMarker(DupFingerprint(inv))},
	}}, nil)
	c.Comparer = cmp
	if _, err := c.Curate(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	if len(cmp.cands) != 1 || cmp.cands[0].Cause != "KB: old draft" {
		t.Fatalf("candidates = %+v", cmp.cands)
	}
}

// Without a comparer the draft carries no cause, so the forge writes no identity
// marker: the bm25 path is what it was.
func TestCurateBM25DraftsNoIdentity(t *testing.T) {
	f := &fakeForge{}
	if _, err := newCurator(f, fakeScored{}).Curate(context.Background(), goodFinding()); err != nil {
		t.Fatal(err)
	}
	if f.openedPR == nil || f.openedPR.Cause != "" {
		t.Fatalf("entry = %+v", f.openedPR)
	}
}
