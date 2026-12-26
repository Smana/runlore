// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
)

// recordingDecider keeps the state it was asked about, so a test can read what the
// decider was actually shown rather than what the caller meant to show it.
type recordingDecider struct{ state string }

func (r *recordingDecider) Decide(_ context.Context, state string, qs []providers.Question) (providers.Answers, error) {
	r.state = state
	return providers.Answers{qs[0].ID: {Choice: "none", Confidence: 0.9}}, nil
}

// TestDedupDeciderIsShownBothResources: the question is whether the same thing broke
// for the same reason, so both sides must name their resources in what is sent.
func TestDedupDeciderIsShownBothResources(t *testing.T) {
	entry := catalog.Entry{
		Path: "incidents/harbor-db-migration-lock.md", Title: "harbor-db migration lock",
		Description:   "CrashLoopBackOff on harbor-db while a schema migration holds the lock",
		Resource:      "harbor/harbor-db",
		AlertResource: "harbor/harbor-core",
	}
	dec := &recordingDecider{}
	c := newCurator(&fakeForge{}, entryCatalog{entry})
	c.Comparer = samecause.Decision{Decider: dec}
	c.DedupSkipAbove, c.DedupAnnotateAbove = 0.85, 0.60

	inv := goodFinding()
	inv.Resource = providers.Workload{Kind: "Pod", Namespace: "harbor", Name: "harbor-core-59598dbd57-ltkzw"}
	if _, err := c.Curate(context.Background(), inv); err != nil {
		t.Fatalf("Curate: %v", err)
	}
	for _, want := range []string{"resource: harbor/harbor-core\n", entry.Resource, "alert_resource: " + entry.AlertResource} {
		if !strings.Contains(dec.state, want) {
			t.Errorf("decider state lacks %q:\n%s", want, dec.state)
		}
	}
	if strings.Contains(dec.state, "59598dbd57") {
		t.Errorf("decider state carries the finding's volatile pod hash:\n%s", dec.state)
	}
}
