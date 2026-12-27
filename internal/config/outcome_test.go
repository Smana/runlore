// SPDX-License-Identifier: Apache-2.0

package config

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestOutcomeConfigParse(t *testing.T) {
	const y = "outcome:\n  ledger_path: /var/lib/runlore/catalog/outcomes.jsonl\n"
	var c Config
	if err := yaml.Unmarshal([]byte(y), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if c.Outcome.LedgerPath != "/var/lib/runlore/catalog/outcomes.jsonl" {
		t.Fatalf("ledger_path: %q", c.Outcome.LedgerPath)
	}
	// max_events absent ⇒ nil (the wiring applies the default).
	if c.Outcome.MaxEvents != nil {
		t.Fatalf("absent max_events must be nil, got %v", *c.Outcome.MaxEvents)
	}
}

// TestOutcomeMaxEventsThreeState pins the tri-state max_events knob: an explicit 0
// (compaction disabled) must be distinguishable from an absent key (nil ⇒ default).
func TestOutcomeMaxEventsThreeState(t *testing.T) {
	var zero Config
	if err := yaml.Unmarshal([]byte("outcome:\n  max_events: 0\n"), &zero); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if zero.Outcome.MaxEvents == nil || *zero.Outcome.MaxEvents != 0 {
		t.Fatalf("explicit max_events: 0 must parse to &0, got %v", zero.Outcome.MaxEvents)
	}
	var n Config
	if err := yaml.Unmarshal([]byte("outcome:\n  max_events: 1000\n"), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if n.Outcome.MaxEvents == nil || *n.Outcome.MaxEvents != 1000 {
		t.Fatalf("max_events: 1000 must parse to &1000, got %v", n.Outcome.MaxEvents)
	}
}

// TestOutcomeForgetAfterDefault pins the forget horizon: six months when the key is
// absent, and an explicit 0 (keep everything) left alone.
func TestOutcomeForgetAfterDefault(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"{}", 4320 * time.Hour},
		{"outcome:\n  forget_after: 0\n", 0},
		{"outcome:\n  forget_after: \"0\"\n", 0},
		{"outcome:\n  forget_after: 30d\n", 720 * time.Hour},
	} {
		var c Config
		if err := yaml.Unmarshal([]byte(tc.yaml), &c); err != nil {
			t.Fatalf("%q: %v", tc.yaml, err)
		}
		ApplyDefaults(&c)
		if c.Outcome.ForgetAfter == nil || c.Outcome.ForgetAfter.Std() != tc.want {
			t.Errorf("%q: forget_after = %v, want %v", tc.yaml, c.Outcome.ForgetAfter, tc.want)
		}
	}
}
