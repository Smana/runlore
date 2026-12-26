// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

// A repeat goes to the PR as facts: the alerting resource, the cause observed this time
// (redacted here, since internal/providers cannot), and no claim that the cause matches.
func TestCurateRepeatUpsertsOneComment(t *testing.T) {
	const token = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	inv := goodFinding()
	inv.Confidence = 0.82
	inv.RootCauses[0].Summary = "clone failed with " + token
	inv.Resource = providers.Workload{Namespace: "db", Name: "postgres"}
	inv.AlertResource = providers.Workload{Namespace: "apps", Name: "harbor"}
	f := &fakeForge{openPRs: []providers.CuratedIssue{
		{Number: 12, Body: providers.FingerprintMarker(DupFingerprint(inv))},
	}}

	if _, err := newCurator(f, fakeScored{}).Curate(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	if f.openedPR != nil || len(f.repeats) != 1 || f.commented[0] != 12 {
		t.Fatalf("want one repeat on PR 12 and no new PR, got %+v on %v", f.repeats, f.commented)
	}
	r := f.repeats[0]
	if r.Resource != inv.AlertResource.Ref() || r.Confidence != 0.82 || r.SameCause || time.Since(r.At) > time.Minute {
		t.Fatalf("repeat = %+v", r)
	}
	if strings.Contains(r.Cause, token) || !strings.Contains(r.Cause, "clone failed") {
		t.Fatalf("cause must be redacted, got %q", r.Cause)
	}
}

func TestRepeatOfFallsBackToTheFindingResource(t *testing.T) {
	inv := providers.Investigation{Resource: providers.Workload{Namespace: "db", Name: "postgres"}}
	if r := repeatOf(inv, time.Now()); r.Resource != inv.Resource.Ref() || r.Cause != "" {
		t.Fatalf("repeat = %+v", r)
	}
}
