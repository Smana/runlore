// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

type fakeUnfiled struct {
	records []outcome.Unfiled
	added   []outcome.Unfiled
	err     error
}

func (f *fakeUnfiled) RecordUnfiled(u outcome.Unfiled) error {
	if f.err != nil {
		return f.err
	}
	f.added = append(f.added, u)
	return nil
}

func (f *fakeUnfiled) UnfiledSince(since time.Time) []outcome.Unfiled {
	var out []outcome.Unfiled
	for _, u := range f.records {
		if !u.At.Before(since) {
			out = append(out, u)
		}
	}
	return out
}

// steps answers each kind of comparison on its own: "live" (merged and open records),
// "rejected" (PR 21) and "unfiled".
type steps struct {
	answers map[string]samecause.Match
	errs    map[string]error
	asked   []string
	offered []samecause.Candidate // of the unfiled comparison
}

func (s *steps) Compare(_ context.Context, _ samecause.Finding, c []samecause.Candidate) (samecause.Match, error) {
	step := "live"
	switch {
	case strings.HasPrefix(c[0].ID, "unfiled-"):
		step, s.offered = "unfiled", c
	case c[0].ID == "pr-21":
		step = "rejected"
	}
	s.asked = append(s.asked, step)
	m := s.answers[step]
	if m.ID == "first" {
		m.ID = c[0].ID
	}
	return m, s.errs[step]
}

func healed() providers.Investigation {
	inv := rotation()
	inv.SelfHealed = true
	return inv
}

func unfiledCause(ago time.Duration, cause string) outcome.Unfiled {
	return outcome.Unfiled{Resource: "infra/karpenter", Cause: cause, At: time.Now().Add(-ago)}
}

func TestCurateSelfHealed(t *testing.T) {
	const path = "incidents/rotation.md"
	const day = 24 * time.Hour
	sure := samecause.Match{ID: "first", Confidence: 0.95}
	unsure := samecause.Match{ID: "first", Confidence: 0.7}
	none := samecause.Match{Confidence: 0.9}
	boom := errors.New("down")
	rejected := providers.CuratedIssue{Number: 21, Title: "KB: old", ClosedAt: time.Now(),
		Body: providers.IdentityMarker(providers.Identity{Resource: "infra/karpenter", Cause: "other"})}
	fixed := healed()
	fixed.Resolutions = []providers.AppliedResolution{{}}
	nowhere := healed()
	nowhere.Resource, nowhere.AlertResource = providers.Workload{}, providers.Workload{}
	was10 := []outcome.Unfiled{unfiledCause(10*day, "a node was rotated")}

	for _, tc := range []struct {
		name      string
		inv       providers.Investigation // zero: a self-healed one
		entries   []catalog.Entry
		rejected  []providers.CuratedIssue
		unfiled   []outcome.Unfiled
		answers   map[string]samecause.Match
		errs      map[string]error
		recordErr error
		noLedger  bool

		filed    bool
		returned string // "", "sure" or "unsure"
		recorded int
		asked    string
		confirms int
	}{
		{name: "nothing known", recorded: 1},
		{name: "same cause unfiled 10 days ago", unfiled: was10, answers: map[string]samecause.Match{"unfiled": sure},
			filed: true, returned: "sure", asked: "unfiled"},
		{name: "same cause unfiled 40 days ago", unfiled: []outcome.Unfiled{unfiledCause(40*day, "a node was rotated")},
			answers: map[string]samecause.Match{"unfiled": sure}, recorded: 1},
		{name: "unsure about an unfiled cause", unfiled: was10, answers: map[string]samecause.Match{"unfiled": unsure},
			filed: true, returned: "unsure", asked: "unfiled"},
		{name: "different from the unfiled cause", unfiled: was10, answers: map[string]samecause.Match{"unfiled": none},
			recorded: 1, asked: "unfiled"},
		{name: "the unfiled comparison fails", unfiled: was10, errs: map[string]error{"unfiled": boom},
			recorded: 1, asked: "unfiled"},
		{name: "the live comparison fails: no further call", entries: []catalog.Entry{merged(path)}, unfiled: was10,
			rejected: []providers.CuratedIssue{rejected}, errs: map[string]error{"live": boom},
			recorded: 1, asked: "live"},
		{name: "the rejected comparison fails: no further call", rejected: []providers.CuratedIssue{rejected},
			unfiled: was10, errs: map[string]error{"rejected": boom}, recorded: 1, asked: "rejected"},
		{name: "a merged entry has the cause", entries: []catalog.Entry{merged(path)}, unfiled: was10,
			answers: map[string]samecause.Match{"live": sure}, asked: "live", confirms: 1},
		{name: "not self-healed: filed as today", inv: rotation(), unfiled: was10,
			answers: map[string]samecause.Match{"unfiled": sure}, filed: true},
		{name: "no ledger", noLedger: true, filed: true},
		{name: "recording fails", recordErr: boom, filed: true},
		{name: "a held draft carrying a verified fix", inv: fixed, filed: true},
		{name: "no resource to match on", inv: nowhere, filed: true},
		{name: "an unfiled cause of another resource is not offered",
			unfiled: []outcome.Unfiled{{Resource: "apps/other", Cause: "x", At: time.Now()}},
			answers: map[string]samecause.Match{"unfiled": sure}, recorded: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := tc.inv
			if inv.TriggerKey == "" {
				inv = healed()
			}
			forge := &closedForge{draftForge: draftForge{draft: draftEntry}, closed: tc.rejected}
			store := &fakeUnfiled{records: tc.unfiled, err: tc.recordErr}
			cmp := &steps{answers: tc.answers, errs: tc.errs}
			sink, repeats := &recordingSink{}, &fakeRepeats{}
			c := &Curator{Forge: forge, Catalog: entryCatalog(tc.entries), MinConfidence: 0.5, Comparer: cmp,
				DedupSkipAbove: 0.9, DedupAnnotateAbove: 0.5, RejectionWindow: 90 * day,
				Confirmations: sink, Repeats: repeats, Log: slog.New(slog.DiscardHandler)}
			if !tc.noLedger {
				c.Unfiled = store
			}
			if _, err := c.Curate(context.Background(), inv); err != nil {
				t.Fatalf("Curate: %v", err)
			}
			if got := forge.openedPR != nil; got != tc.filed {
				t.Fatalf("filed = %v, want %v", got, tc.filed)
			}
			returned := ""
			if forge.openedPR != nil && forge.openedPR.Returned != nil {
				returned = "unsure"
				if forge.openedPR.Returned.Sure {
					returned = "sure"
				}
				if ago := time.Since(forge.openedPR.Returned.LastSeen); ago < 10*day || ago > 10*day+time.Minute {
					t.Errorf("last seen %s ago, want 10 days", ago)
				}
			}
			if returned != tc.returned {
				t.Errorf("returned = %q, want %q", returned, tc.returned)
			}
			if len(store.added) != tc.recorded {
				t.Errorf("recorded %d, want %d: %+v", len(store.added), tc.recorded, store.added)
			}
			if got := strings.Join(cmp.asked, ","); got != tc.asked {
				t.Errorf("comparisons = %q, want %q", got, tc.asked)
			}
			if len(sink.calls) != tc.confirms {
				t.Errorf("confirms = %d, want %d", len(sink.calls), tc.confirms)
			}
			// A match with an unfiled cause is not a repeat for the back-off.
			if tc.returned != "" && len(repeats.keys) != 0 {
				t.Errorf("repeats = %v, want none", repeats.keys)
			}
		})
	}
}

func TestCurateSelfHealedRecordsARedactedBoundedCause(t *testing.T) {
	const token = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	inv := healed()
	inv.RootCauses[0].Summary = "clone failed with " + token + " " + strings.Repeat("é", 2000)
	store := &fakeUnfiled{}
	c := &Curator{Forge: &draftForge{}, MinConfidence: 0.5, Comparer: &steps{}, Unfiled: store, Log: slog.New(slog.DiscardHandler)}
	if _, err := c.Curate(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	if len(store.added) != 1 {
		t.Fatalf("recorded %d, want 1", len(store.added))
	}
	u := store.added[0]
	if strings.Contains(u.Cause, "ghp_") || !strings.HasPrefix(u.Cause, "clone failed") || len(u.Cause) > maxUnfiledCause ||
		!strings.HasSuffix(u.Cause, "é") {
		t.Fatalf("cause = %q (%d bytes)", u.Cause, len(u.Cause))
	}
	if u.Resource != "infra/karpenter" || u.AlertResource != "tooling/harbor" || u.TriggerKey != "trig-1" || time.Since(u.At) > time.Minute {
		t.Fatalf("record = %+v", u)
	}
}

// The newest eight are offered.
func TestCurateSelfHealedCapsTheUnfiledCandidates(t *testing.T) {
	store := &fakeUnfiled{}
	for i := 12; i > 0; i-- { // the store's order is not relied on
		store.records = append(store.records, unfiledCause(time.Duration(i)*time.Hour, fmt.Sprintf("cause %d", i)))
	}
	cmp := &steps{}
	c := &Curator{Forge: &draftForge{}, MinConfidence: 0.5, Comparer: cmp, Unfiled: store, Log: slog.New(slog.DiscardHandler)}
	if _, err := c.Curate(context.Background(), healed()); err != nil {
		t.Fatal(err)
	}
	if len(cmp.offered) != maxCandidates || cmp.offered[0].Cause != "cause 1" || cmp.offered[7].Cause != "cause 8" {
		t.Fatalf("offered = %+v", cmp.offered)
	}
}

func TestCurateSelfHealedCountsTheHeldFinding(t *testing.T) {
	metrics, reader := meteredInstruments(t)
	c := &Curator{Forge: &draftForge{}, MinConfidence: 0.5, Comparer: &steps{}, Unfiled: &fakeUnfiled{},
		Metrics: metrics, Log: slog.New(slog.DiscardHandler)}
	if _, err := c.Curate(context.Background(), healed()); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if md.Name == "runlore_curations_total" {
				for _, dp := range md.Data.(metricdata.Sum[int64]).DataPoints {
					r, _ := dp.Attributes.Value("result")
					got[r.AsString()] += dp.Value
				}
			}
		}
	}
	if len(got) != 1 || got["unfiled"] != 1 {
		t.Fatalf("curations = %v, want one unfiled", got)
	}
}
