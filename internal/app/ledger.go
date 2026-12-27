// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
)

const (
	// setAsideLine tells people that the ledger was set aside.
	setAsideLine = "RunLore could not read its memory (past findings, votes, silences). It set the file aside and started empty."
	// setAsideTimeout bounds that message, so that it cannot hold up the start.
	setAsideTimeout = 10 * time.Second
)

// openLedger opens the outcome ledger for serve. It never fails the start: a file that
// cannot be read is set aside (aside is its new name), and when even that fails the
// ledger is disabled.
func openLedger(cfg config.Outcome, log *slog.Logger) (ledger *outcome.Ledger, aside string) {
	// max_events is a three-state knob: unset (nil) ⇒ the generous default; explicit 0 ⇒
	// compaction disabled; N ⇒ compact when the ledger exceeds N events.
	maxEvents := outcome.DefaultMaxEvents
	if cfg.MaxEvents != nil {
		maxEvents = *cfg.MaxEvents
	}
	var forgetAfter time.Duration
	if cfg.ForgetAfter != nil {
		forgetAfter = cfg.ForgetAfter.Std()
	}
	ledger, aside, err := outcome.OpenOrSetAside(cfg.LedgerPath, maxEvents, forgetAfter)
	if err != nil {
		log.Error("outcome ledger disabled: it cannot be read or set aside", "path", cfg.LedgerPath, "err", err)
	}
	if aside != "" {
		log.Error("outcome ledger could not be read: set aside, starting empty", "path", cfg.LedgerPath, "aside", aside)
	}
	if ledger.Enabled() {
		log.Info("outcome ledger enabled", "path", cfg.LedgerPath, "max_events", maxEvents, "forget_after", forgetAfter)
	}
	return ledger, aside
}

// announceSetAside tells people, once a notifier exists, that the ledger was set aside.
// An empty aside says nothing. The notifier logs its own delivery errors.
func announceSetAside(ctx context.Context, notifier *notify.Multi, aside string) {
	if aside == "" || notifier == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, setAsideTimeout)
	defer cancel()
	_ = notifier.DeliverLine(ctx, setAsideLine)
}
