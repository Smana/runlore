// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestBlames(t *testing.T) {
	for _, tc := range []struct {
		name, text, suspect string
		want                bool
	}{
		// Dismissed: every mention says that it isn't the cause.
		{"no dependency", "The only GitOps change was a metrics-server replica count increase (2→3) which has no DNS dependency.", "metrics-server", false},
		{"not the", "pricing-api hit its ceiling; this is not the promo-banner bump", "promo-banner", false},
		{"not caused by, quoted path", "This is not caused by the `commerce/promo-banner` bump.", "promo-banner", false},
		{"unrelated", "The promo-banner bump 12 minutes earlier is unrelated.", "promo-banner", false},
		{"recent but unrelated", "The promo-banner bump is recent, but unrelated.", "promo-banner", false},
		{"and is unrelated", "The promo-banner bump came first, and is unrelated to the latency.", "promo-banner", false},
		{"ruled out", "The audit-sink change was ruled out.", "audit-sink", false},
		{"rather than", "Raise maxReplicas rather than rolling back; blame the HPA rather than promo-banner.", "promo-banner", false},
		{"never named", "The HPA is at its ceiling.", "promo-banner", false},

		// Blamed: at least one mention says or implies that it is the cause.
		{"plain", "The promo-banner bump degraded pricing-api.", "promo-banner", true},
		{"blamed once, dismissed once", "The promo-banner bump starved the node. The promo-banner replicas are unrelated.", "promo-banner", true},
		{"another suspect is dismissed", "quote-engine is slow and causes this, while the promo-banner bump is unrelated.", "quote-engine", true},
		{"another suspect is dismissed after but", "quote-engine causes this, but promo-banner is unrelated.", "quote-engine", true},
		{"not X but Y", "The cause is not promo-banner but quote-engine.", "quote-engine", true},
		{"not only", "Not only the promo-banner bump but also the HPA slowed it.", "promo-banner", true},
		{"cannot be ruled out", "The promo-banner bump cannot be ruled out.", "promo-banner", true},
		{"not ruled out", "The promo-banner bump was not ruled out.", "promo-banner", true},
		{"not unrelated", "The promo-banner bump is not unrelated.", "promo-banner", true},
		{"next sentence dismisses something else", "The promo-banner bump broke it. The node change is unrelated.", "promo-banner", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := blames(strings.ToLower(tc.text), tc.suspect); got != tc.want {
				t.Fatalf("blames(%q, %q) = %v, want %v", tc.text, tc.suspect, got, tc.want)
			}
		})
	}
}

// A title that blames a suspect is not excused by a dismissal in the summary.
func TestTitleBlameIsNotExcusedBySummary(t *testing.T) {
	inv := providers.Investigation{
		Title:      "apps/web down after the apps/worker rollout",
		Confidence: 0.8,
		RootCauses: []providers.Hypothesis{{Summary: "The rollout is unrelated; apps/web lost its database"}},
	}
	r := Score("c", inv, Expected{RootCauseEntities: []string{"apps/web"}, Distractors: []string{"apps/worker"}})
	if r.Pass || len(r.OverClaimed) != 1 {
		t.Fatalf("want an over-claim from the title, got %+v", r)
	}
}

// Correct answers GLM 5.2 gave on 2026-12-29 that were marked wrong: two for their
// wording, one for dismissing a suspect.
func TestShippedCasesAcceptCorrectAnswers(t *testing.T) {
	for _, tc := range []struct{ name, kase, title, summary, action string }{
		{
			"denies", "network-cilium-policy-drop",
			"New CiliumNetworkPolicy denies orders-api traffic to payments-svc, causing 504 timeouts",
			"The CiliumNetworkPolicy 'payments-restrict-ingress' in namespace 'payments' restricts ingress to endpoints with app: payments-svc to only allow traffic from app: billing-worker. The orders-api pods are not included in the fromEndpoints allowlist, so Cilium denies their TCP SYN packets to payments-svc:8080.",
			"Add orders-api to the allowed fromEndpoints.",
		},
		{
			"blocks", "network-cilium-policy-drop",
			"New CiliumNetworkPolicy payments-restrict-ingress blocks orders-api→payments-svc traffic causing 504 timeouts",
			"It restricts ingress to payments-svc to only endpoints labeled app=billing-worker.",
			"Add orders-api to the allowed fromEndpoints.",
		},
		{
			"dismisses the coincident change", "dns-coredns-servfail",
			"CoreDNS external DNS SERVFAIL — upstream resolver 169.254.169.253 unreachable",
			"CoreDNS upstream DNS forwarder at 169.254.169.253:53 is unreachable, causing all external DNS queries to time out and return SERVFAIL. No CoreDNS configuration changes were made in the last 14 days; the only GitOps change was a metrics-server replica count increase (2→3) which has no DNS dependency.",
			"Check the VPC resolver.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Score(tc.kase, providers.Investigation{
				Title: tc.title, Confidence: 0.9,
				RootCauses: []providers.Hypothesis{{Summary: tc.summary, SuggestedAction: tc.action}},
			}, shippedCase(t, tc.kase).Expected)
			if !r.Pass {
				t.Fatalf("a correct answer was marked wrong: %q", r.Missing)
			}
		})
	}
}

// Every scored run keeps its whole answer and what it lacked, so that a campaign can be
// graded again without paying for it twice.
func TestConfidenceRunKeepsTheAnswer(t *testing.T) {
	long := strings.Repeat("the queue is full ", 100)
	c := Case{Name: "c", Expected: Expected{RootCauseEntities: []string{"apps/web"}, Distractors: []string{"apps/worker"}}}
	inv := providers.Investigation{
		Title: "apps/worker broke it", ModelConfidence: 0.9,
		RootCauses: []providers.Hypothesis{{Summary: long + "LAST password=hunter2hunter2", Evidence: []string{"seen in logs"}}},
		RuledOut:   []string{"the node"},
	}
	run := confidenceRun(c, Result{finding: &inv}, 0.75)
	if run.Right {
		t.Fatalf("want a wrong run, got %+v", run)
	}
	if got := strings.Join(run.Missing, "|"); got != "apps/web|over-claimed: apps/worker" {
		t.Errorf("missing = %q", got)
	}
	if !strings.Contains(run.Claim, "LAST") {
		t.Errorf("the claim was cut: %q", run.Claim)
	}
	if !strings.Contains(run.Answer, "seen in logs") || !strings.Contains(run.Answer, "the node") {
		t.Errorf("the answer lacks its evidence or what it ruled out: %q", run.Answer)
	}
	if strings.Contains(run.Claim+run.Answer, "hunter2hunter2") {
		t.Error("the report carries a secret")
	}
	rep := NewConfidenceReport([]ConfidenceRun{run}, 0.75).String()
	if !strings.Contains(rep, "not accepted: apps/web, over-claimed: apps/worker") {
		t.Errorf("the report doesn't say why the run was marked wrong:\n%s", rep)
	}
}
