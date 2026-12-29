// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func renderings(t *testing.T, inv providers.Investigation) map[string]string {
	t.Helper()
	slack, err := json.Marshal(slackMessage(inv))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"plain": Format(inv), "slack": string(slack)}
}

func TestReviewReasonShown(t *testing.T) {
	inv := providers.Investigation{Title: "x", Confidence: 0.5, RootCauses: []providers.Hypothesis{{
		Summary: "bad tag", Confidence: 0.5, LoweredFrom: 0.9, ReviewReason: "the pull error <was> not read"}}}
	for name, out := range renderings(t, inv) {
		if !strings.Contains(out, "review lowered it from 90%: the pull error") {
			t.Errorf("%s: no reason:\n%s", name, out)
		}
		if name == "slack" && strings.Contains(out, `\u003cwas`) {
			t.Errorf("reason not escaped:\n%s", out)
		}
	}

	quiet := map[string]func(*providers.Investigation){
		"same percentage":    func(i *providers.Investigation) { i.RootCauses[0].LoweredFrom = 0.501 },
		"not lowered":        func(i *providers.Investigation) { i.RootCauses[0].LoweredFrom = 0 },
		"no reason given":    func(i *providers.Investigation) { i.RootCauses[0].ReviewReason = "" },
		"score from facts":   func(i *providers.Investigation) { i.ConfidenceFacts = "failure seen" },
		"cause not reviewed": func(i *providers.Investigation) { i.RootCauses[0].Unreviewed = true },
	}
	for name, change := range quiet {
		c := inv
		c.RootCauses = []providers.Hypothesis{inv.RootCauses[0]}
		change(&c)
		for r, out := range renderings(t, c) {
			if strings.Contains(out, "review lowered it") {
				t.Errorf("%s, %s:\n%s", name, r, out)
			}
		}
	}
}

func TestAppliedCauseShownFirst(t *testing.T) {
	inv := providers.Investigation{Title: "x", Confidence: 0.9, Recalled: true, RootCauses: []providers.Hypothesis{{
		Summary: "scaled to 0, paused, or suspended", Applies: "App apps/web is paused", Confidence: 0.9}}}
	for name, out := range renderings(t, inv) {
		if !strings.Contains(out, "App apps/web is paused") || strings.Contains(out, "or suspended") {
			t.Errorf("%s: the list is shown instead of the cause that applies:\n%s", name, out)
		}
	}
}
