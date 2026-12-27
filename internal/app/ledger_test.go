// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
)

type lineRecorder struct{ lines []string }

func (*lineRecorder) Deliver(context.Context, providers.Investigation) error { return nil }

func (r *lineRecorder) DeliverLine(_ context.Context, text string) error {
	r.lines = append(r.lines, text)
	return nil
}

func TestOpenLedgerSetsAsideAndSaysSo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.jsonl")
	if err := os.WriteFile(p, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	ledger, aside := openLedger(config.Outcome{LedgerPath: p}, log)
	if !ledger.Enabled() || aside == "" {
		t.Fatalf("enabled = %v, aside = %q", ledger.Enabled(), aside)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), aside) {
		t.Errorf("want an Error log naming the file: %s", logs.String())
	}
	rec := &lineRecorder{}
	announceSetAside(context.Background(), notify.NewMulti(log, rec), aside)
	want := []string{"RunLore could not read its memory (past findings, votes, silences). It set the file aside and started empty."}
	if !slices.Equal(rec.lines, want) {
		t.Errorf("lines = %q", rec.lines)
	}
}

func TestAnnounceSetAsideSaysNothing(t *testing.T) {
	rec := &lineRecorder{}
	announceSetAside(context.Background(), notify.NewMulti(slog.Default(), rec), "")
	if len(rec.lines) != 0 {
		t.Errorf("lines = %q, want none", rec.lines)
	}
	announceSetAside(context.Background(), nil, "x") // no model, so no notifier
}

// A ledger that can be neither read nor moved leaves serve with a disabled one.
func TestOpenLedgerGoesOnWithADisabledLedger(t *testing.T) {
	// A file as the parent directory: nothing under it can be read or renamed.
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	ledger, aside := openLedger(config.Outcome{LedgerPath: filepath.Join(parent, "o.jsonl")}, log)
	if ledger == nil || ledger.Enabled() || aside != "" {
		t.Fatalf("want a disabled ledger and nothing moved, aside = %q", aside)
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("want an Error log: %s", logs.String())
	}
	// What serve does with its ledger must hold.
	ledger.SetMaxSilenceWindow(time.Hour)
	if err := ledger.Reload(); err != nil {
		t.Errorf("Reload: %v", err)
	}
	if _, ok, err := ledger.Resolve("f", time.Now()); ok || err != nil {
		t.Errorf("Resolve = %v, %v", ok, err)
	}
	if BuildKBUIHandler(&config.Config{}, nil, ledger, log) != nil {
		t.Error("kb ui must stay off")
	}
}
