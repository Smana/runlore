// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

// closedForge is a draftForge that also lists closed, unmerged PRs.
type closedForge struct {
	draftForge
	closed    []providers.CuratedIssue
	closedErr error
	listings  int
}

func (f *closedForge) ListClosedUnmergedPRsByLabel(context.Context, string) ([]providers.CuratedIssue, error) {
	f.listings++
	return f.closed, f.closedErr
}

// picker is a comparer that answers with the first of accept it is shown, so it would
// take whichever record of one cause a single comparison offered. Each call takes the
// next error of errs.
type picker struct {
	accept     []string
	confidence float64
	errs       []error
	asked      [][]string // candidate IDs, one slice per comparison
}

func (p *picker) Compare(_ context.Context, _ samecause.Finding, cands []samecause.Candidate) (samecause.Match, error) {
	var ids []string
	for _, x := range cands {
		ids = append(ids, x.ID)
	}
	p.asked = append(p.asked, ids)
	if n := len(p.asked); n <= len(p.errs) && p.errs[n-1] != nil {
		return samecause.Match{}, p.errs[n-1]
	}
	for _, id := range p.accept {
		if slices.Contains(ids, id) {
			return samecause.Match{ID: id, Confidence: p.confidence}, nil
		}
	}
	return samecause.Match{}, nil
}

const day = 24 * time.Hour

var rotationID = providers.Identity{Resource: "infra/karpenter", Cause: "a node was rotated"}

// closedPR is a PR on karpenter closed ago before now; a zero ago leaves the time unknown.
func closedPR(n int, ago time.Duration, labels ...string) providers.CuratedIssue {
	pr := openPR(n, rotationID)
	pr.Labels = append([]string{"runlore"}, labels...)
	if ago != 0 {
		pr.ClosedAt = time.Now().Add(-ago)
	}
	return pr
}

func rejectingCurator(f *closedForge, entries entryCatalog, m samecause.Match) (*Curator, *fakeComparer) {
	cmp := &fakeComparer{match: m}
	c := newCurator(&f.fakeForge, entries)
	c.Forge, c.Comparer = f, cmp
	c.DedupSkipAbove, c.DedupAnnotateAbove, c.RejectionWindow = 0.9, 0.5, 90*day
	return c, cmp
}

func TestRejectionWindow(t *testing.T) {
	sure := samecause.Match{ID: "pr-7", Confidence: 0.95}
	noMarker := closedPR(7, day)
	noMarker.Body = providers.FingerprintMarker(DupFingerprint(rotation()))
	for _, tc := range []struct {
		name      string
		pr        providers.CuratedIssue
		candidate bool // the closed PR was shown to the comparer
	}{
		{"closed 10 days ago, no label", closedPR(7, 10*day), true},
		{"closed 100 days ago, no label", closedPR(7, 100*day), false},
		{"closed 100 days ago, not-kb-worthy", closedPR(7, 100*day, "not-kb-worthy"), true},
		{"closed 100 days ago, wontfix", closedPR(7, 100*day, "wontfix"), true},
		{"closed yesterday, needs-work", closedPR(7, day, "needs-work"), false},
		{"closed yesterday, by RunLore", closedPR(7, day, "runlore-auto-closed"), false},
		{"by RunLore, then a human says not-kb-worthy", closedPR(7, day, "runlore-auto-closed", "not-kb-worthy"), true},
		{"closed yesterday, no identity marker", noMarker, false},
		{"no known close time", closedPR(7, 0), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &closedForge{closed: []providers.CuratedIssue{tc.pr}}
			c, cmp := rejectingCurator(f, nil, sure)
			if !tc.candidate {
				cmp.match = samecause.Match{}
			}
			sink, prop := &recordingSink{}, &fakeProposer{}
			c.Confirmations, c.Proposer = sink, prop

			if _, err := c.Curate(context.Background(), rotation()); err != nil {
				t.Fatalf("Curate: %v", err)
			}
			if got := len(cmp.cands) == 1; got != tc.candidate {
				t.Fatalf("candidates = %+v, want the closed PR among them: %v", cmp.cands, tc.candidate)
			}
			// A candidate is matched with confidence here, so it files nothing.
			if filed := f.openedPR != nil; filed == tc.candidate {
				t.Fatalf("filed = %v, want %v", filed, !tc.candidate)
			}
			if len(sink.calls) != 0 || len(prop.calls) != 0 || len(f.commented) != 0 || len(f.edits) != 0 {
				t.Fatalf("a rejected cause touches nothing: confirms=%v proposals=%v comments=%v edits=%v",
					sink.calls, prop.calls, f.commented, f.edits)
			}
		})
	}
}

func TestRejectionUnsureMarksTheClosedPR(t *testing.T) {
	f := &closedForge{closed: []providers.CuratedIssue{closedPR(7, day)}}
	c, _ := rejectingCurator(f, nil, samecause.Match{ID: "pr-7", Confidence: 0.7})
	if _, err := c.Curate(context.Background(), rotation()); err != nil {
		t.Fatal(err)
	}
	if f.openedPR == nil || f.openedPR.SuspectedDuplicate == nil || f.openedPR.SuspectedDuplicate.Number != 7 {
		t.Fatalf("want a PR marked as a possible duplicate of #7, got %+v", f.openedPR)
	}
}

// A finding is never lost: without the closed listing it is compared with the rest.
func TestRejectionListingFailureKeepsTheFinding(t *testing.T) {
	const path = "incidents/rotation.md"
	f := &closedForge{closed: []providers.CuratedIssue{closedPR(7, day)}, closedErr: errors.New("403")}
	c, cmp := rejectingCurator(f, entryCatalog{merged(path)}, samecause.Match{})
	if _, err := c.Curate(context.Background(), rotation()); err != nil {
		t.Fatal(err)
	}
	if len(cmp.cands) != 1 || cmp.cands[0].ID != path || f.openedPR == nil {
		t.Fatalf("candidates = %+v, filed = %v", cmp.cands, f.openedPR != nil)
	}
}

// rejectedCount reads curations_total{kind=pr,result=rejected}.
func rejectedCount(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	want := attribute.NewSet(attribute.String("kind", "pr"), attribute.String("result", "rejected"))
	var got int64
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name == "runlore_curations_total" {
				for _, dp := range md.Data.(metricdata.Sum[int64]).DataPoints {
					if dp.Attributes.Equals(&want) {
						got += dp.Value
					}
				}
			}
		}
	}
	return got
}

// A confident match on a rejected PR is counted as its own curation result.
func TestRejectionIsCounted(t *testing.T) {
	m, reader := meteredInstruments(t)
	f := &closedForge{closed: []providers.CuratedIssue{closedPR(7, day)}}
	c, _ := rejectingCurator(f, nil, samecause.Match{ID: "pr-7", Confidence: 0.95})
	c.Metrics = m
	if _, err := c.Curate(context.Background(), rotation()); err != nil {
		t.Fatal(err)
	}
	got := rejectedCount(t, reader)
	if got != 1 {
		t.Fatalf("curations_total{result=rejected} = %d, want 1", got)
	}
}

const mergedPath = "incidents/rotation.md"

// A human closes a "possible duplicate" PR because a merged entry has that cause: both
// records are then the same cause, and the merged one must answer.
func TestRejectionNeverBeatsAMergedEntry(t *testing.T) {
	f := &closedForge{closed: []providers.CuratedIssue{closedPR(7, day)}}
	c, _ := rejectingCurator(f, entryCatalog{merged(mergedPath)}, samecause.Match{})
	p := &picker{accept: []string{"pr-7", mergedPath}, confidence: 0.95}
	sink, prop := &recordingSink{}, &fakeProposer{}
	m, reader := meteredInstruments(t)
	c.Comparer, c.Confirmations, c.Proposer, c.Metrics = p, sink, prop, m

	if _, err := c.Curate(context.Background(), rotation()); err != nil {
		t.Fatal(err)
	}
	if len(sink.calls) != 1 || len(prop.calls) != 1 || f.openedPR != nil {
		t.Fatalf("the merged entry wins: confirms=%v proposals=%v filed=%v (asked %v)", sink.calls, prop.calls, f.openedPR != nil, p.asked)
	}
	if got := rejectedCount(t, reader); got != 0 {
		t.Fatalf("counted %d rejections for a known cause", got)
	}
	// A known cause costs no search call.
	if f.listings != 0 {
		t.Fatalf("closed PRs listed %d times for a known cause", f.listings)
	}
}

// Rejected PRs have their own eight, the permanent ones first: merged entries and open
// PRs on the resource cannot push a not-kb-worthy close out.
func TestRejectionIsNotHiddenByOtherRecords(t *testing.T) {
	var entries entryCatalog
	for i := range 4 {
		entries = append(entries, catalog.Entry{Path: fmt.Sprintf("incidents/e%d.md", i), Resource: "infra/karpenter"})
	}
	f := &closedForge{closed: []providers.CuratedIssue{closedPR(7, 200*day, "not-kb-worthy")}}
	for i := 20; i < 24; i++ {
		f.openPRs = append(f.openPRs, openPR(i, rotationID))
	}
	for i := 30; i < 39; i++ {
		f.closed = append(f.closed, closedPR(i, day))
	}
	f.closed = append(f.closed, closedPR(8, 200*day, "wontfix"))
	c, _ := rejectingCurator(f, entries, samecause.Match{})
	p := &picker{accept: []string{"pr-7"}, confidence: 0.95}
	c.Comparer = p

	if _, err := c.Curate(context.Background(), rotation()); err != nil {
		t.Fatal(err)
	}
	if f.openedPR != nil {
		t.Fatalf("a not-kb-worthy cause was filed again (asked %v)", p.asked)
	}
	want := []string{"pr-8", "pr-7", "pr-38", "pr-37", "pr-36", "pr-35", "pr-34", "pr-33"}
	if len(p.asked) != 2 || len(p.asked[0]) != 8 || !slices.Equal(p.asked[1], want) {
		t.Fatalf("asked %v, want eight live records, then %v", p.asked, want)
	}
}

// What a failed or unsure comparison leaves behind: the finding is filed, with the best
// suspect there is, and an outage is asked once.
func TestRejectionSecondStep(t *testing.T) {
	down := errors.New("down")
	for _, tc := range []struct {
		name       string
		entries    entryCatalog
		accept     []string
		confidence float64
		errs       []error
		asked      int
		listings   int
		suspect    string
	}{
		{name: "step 1 fails", entries: entryCatalog{merged(mergedPath)}, errs: []error{down},
			asked: 1, suspect: mergedPath},
		{name: "step 2 fails, step 1 found nothing", entries: entryCatalog{merged(mergedPath)}, errs: []error{nil, down},
			asked: 2, listings: 1, suspect: "#7"},
		{name: "step 2 fails, nothing for step 1", errs: []error{down},
			asked: 1, listings: 1, suspect: "#7"},
		{name: "step 2 fails, step 1 unsure", entries: entryCatalog{merged(mergedPath)},
			accept: []string{mergedPath}, confidence: 0.7, errs: []error{nil, down},
			asked: 2, listings: 1, suspect: mergedPath},
		{name: "both unsure", entries: entryCatalog{merged(mergedPath)},
			accept: []string{mergedPath, "pr-7"}, confidence: 0.7,
			asked: 2, listings: 1, suspect: mergedPath},
		{name: "step 2 different, step 1 unsure", entries: entryCatalog{merged(mergedPath)},
			accept: []string{mergedPath}, confidence: 0.7,
			asked: 2, listings: 1, suspect: mergedPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &closedForge{closed: []providers.CuratedIssue{closedPR(7, day)}}
			c, _ := rejectingCurator(f, tc.entries, samecause.Match{})
			p := &picker{accept: tc.accept, confidence: tc.confidence, errs: tc.errs}
			c.Comparer = p
			if _, err := c.Curate(context.Background(), rotation()); err != nil {
				t.Fatal(err)
			}
			if len(p.asked) != tc.asked || f.listings != tc.listings {
				t.Fatalf("asked %v with %d listings, want %d and %d", p.asked, f.listings, tc.asked, tc.listings)
			}
			if f.openedPR == nil {
				t.Fatal("the finding was not filed")
			}
			got := ""
			if s := f.openedPR.SuspectedDuplicate; s != nil {
				if got = s.Path; s.Number != 0 {
					got = fmt.Sprintf("#%d", s.Number)
				}
			}
			if got != tc.suspect {
				t.Fatalf("suspect = %q, want %q", got, tc.suspect)
			}
		})
	}
}

// A rejected cause is still a known one: looking again sooner would only pay for the same answer.
func TestRejectedCauseLengthensTheQuietTime(t *testing.T) {
	sink := &fakeRepeats{}
	f := &closedForge{closed: []providers.CuratedIssue{closedPR(12, time.Hour)}}
	c := &Curator{Forge: f, Comparer: &fakeComparer{match: samecause.Match{ID: "pr-12", Confidence: 0.95}},
		MinConfidence: 0.5, DedupSkipAbove: 0.9, DedupAnnotateAbove: 0.5, RejectionWindow: 90 * 24 * time.Hour,
		Repeats: sink, Log: slog.New(slog.DiscardHandler)}
	ref, err := c.Curate(context.Background(), rotation())
	if err != nil || ref != (providers.Ref{}) {
		t.Fatalf("Curate = %v, %v; want nothing filed", ref, err)
	}
	if !slices.Equal(sink.keys, []string{"trig-1"}) {
		t.Fatalf("repeats = %v", sink.keys)
	}
}
