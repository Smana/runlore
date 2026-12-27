// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func unreviewed() providers.Investigation {
	return providers.Investigation{Title: "api down", Confidence: 0.85, Verdict: providers.VerdictActionRequired,
		RootCauses: []providers.Hypothesis{
			{Summary: "bad tag", Confidence: 0.85, Unreviewed: true, Evidence: []string{"pull failed"}},
			{Summary: "quota", Confidence: 0.4, Unreviewed: true},
		}}
}

// Every notifier renders through Format, the Slack blocks, the fallback line or the
// payload, so these four are all of them.
func TestNotReviewedLabel(t *testing.T) {
	inv := unreviewed()
	slack, err := json.Marshal(slackMessage(inv))
	if err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"plain": Format(inv), "slack": string(slack), "fallback": fallbackText(inv),
		"payload text": NewPayload(inv).Text} {
		if !strings.Contains(out, "not reviewed") {
			t.Errorf("%s: no label:\n%s", name, out)
		}
		if strings.Contains(out, "%") {
			t.Errorf("%s: a percentage is shown:\n%s", name, out)
		}
	}
	p := NewPayload(inv)
	if !p.NotReviewed || p.Confidence != 0 {
		t.Errorf("payload: not_reviewed=%v confidence=%v", p.NotReviewed, p.Confidence)
	}
}

func TestUnreviewedSecondCauseHasNoPercentage(t *testing.T) {
	inv := unreviewed()
	inv.RootCauses[0].Unreviewed = false
	inv.RootCauses[1].Confidence = 0.99
	slack, _ := json.Marshal(slackMessage(inv))
	for name, out := range map[string]string{"plain": Format(inv), "slack": string(slack)} {
		if strings.Contains(out, "99%") || !strings.Contains(out, "85%") || !strings.Contains(out, "not reviewed") {
			t.Errorf("%s:\n%s", name, out)
		}
	}
}

func TestConfidenceFactsShown(t *testing.T) {
	inv := providers.Investigation{Title: "x", Confidence: 0.9, ConfidenceFacts: "failure seen, link <not> seen",
		RootCauses: []providers.Hypothesis{{Summary: "bad tag", Confidence: 0.9}}}
	slack, _ := json.Marshal(slackMessage(inv))
	if !strings.Contains(Format(inv), "failure seen, link <not> seen") || !strings.Contains(string(slack), "failure seen") {
		t.Errorf("facts missing:\n%s\n%s", Format(inv), slack)
	}
	if strings.Contains(string(slack), `\u003cnot`) {
		t.Errorf("facts not escaped: %s", slack)
	}
}
