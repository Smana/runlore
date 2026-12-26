// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

type fakeRepeats struct {
	keys []string
	err  error
}

func (f *fakeRepeats) Repeat(key string, _ time.Time) error {
	f.keys = append(f.keys, key)
	return f.err
}

func TestCurateRecordsRepeats(t *testing.T) {
	const path = "incidents/rotation.md"
	id := providers.Identity{Resource: "infra/karpenter", Cause: "a node was rotated"}
	held := rotation()
	held.PinnedFingerprint = "frozen"
	sure := samecause.Match{ID: path, Confidence: 0.95}
	for _, tc := range []struct {
		name      string
		inv       providers.Investigation
		match     samecause.Match
		err       error
		openPR    bool
		upsertErr error
		sinkErr   error
		bm25      bool
		want      []string
	}{
		{name: "known cause of a merged entry", inv: rotation(), match: sure, want: []string{"trig-1"}},
		{name: "known cause of an open PR", inv: rotation(), openPR: true,
			match: samecause.Match{ID: "pr-12", Confidence: 0.95}, want: []string{"trig-1"}},
		{name: "the comment fails, the cause is still known", inv: rotation(), openPR: true, upsertErr: errors.New("403"),
			match: samecause.Match{ID: "pr-12", Confidence: 0.95}, want: []string{"trig-1"}},
		{name: "a failing sink changes nothing", inv: rotation(), match: sure, sinkErr: errors.New("disk"), want: []string{"trig-1"}},
		{name: "unsure", inv: rotation(), match: samecause.Match{ID: path, Confidence: 0.7}},
		{name: "different", inv: rotation(), match: samecause.Match{Confidence: 0.9}},
		{name: "comparer error", inv: rotation(), err: errors.New("down")},
		{name: "a held entry drafted later is not a new look", inv: held, match: sure},
		{name: "bm25 coalesce", inv: rotation(), bm25: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forge := &draftForge{draft: draftEntry, upsertErr: tc.upsertErr}
			if tc.openPR {
				forge.openPRs = []providers.CuratedIssue{openPR(12, id)}
			}
			sink := &fakeRepeats{err: tc.sinkErr}
			c := &Curator{Forge: forge, Catalog: entryCatalog{merged(path)}, MinConfidence: 0.5, DupScore: 5,
				Repeats: sink, Log: slog.New(slog.DiscardHandler)}
			if !tc.bm25 {
				c.Comparer, c.DedupSkipAbove, c.DedupAnnotateAbove = &fakeComparer{match: tc.match, err: tc.err}, 0.9, 0.5
			} else {
				inv := tc.inv
				forge.openPRs = []providers.CuratedIssue{{Number: 3, Title: "KB: " + inv.Title,
					Body: providers.FingerprintMarker(DupFingerprint(inv))}}
			}
			_, err := c.Curate(context.Background(), tc.inv)
			if err != nil && tc.upsertErr == nil {
				t.Fatalf("Curate: %v", err)
			}
			if !slices.Equal(sink.keys, tc.want) {
				t.Fatalf("repeats = %v, want %v", sink.keys, tc.want)
			}
		})
	}
}
