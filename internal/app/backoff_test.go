// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/outcome"
)

// The back-off is silent when unwired: the gate would keep the fixed cooldown and no line
// would ever be sent.
func TestBuildInvestigatorWiresTheBackoff(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	log := discardLog()
	cfg := &config.Config{Model: config.Model{Provider: "openai", BaseURL: "http://vllm:8000/v1", Model: "test-model"}}
	cfg.Investigation.RecurrenceCooldown = config.Duration(30 * time.Minute)
	config.ApplyDefaults(cfg)
	ledger, err := outcome.New(filepath.Join(t.TempDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	deps := BuildDeps(context.Background(), cfg, nil, nil, ledger, log)
	inv, _, _, err := BuildInvestigator(context.Background(), cfg, deps, nil, nil, nil, ledger, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	li, ok := inv.(*investigate.LoopInvestigator)
	if !ok || li.Recurrence == nil {
		t.Fatalf("want a LoopInvestigator with a gate, got %T", inv)
	}
	if li.Recurrence.Max != 12*time.Hour || li.Lines == nil {
		t.Fatalf("max = %s, lines = %v", li.Recurrence.Max, li.Lines)
	}
}
