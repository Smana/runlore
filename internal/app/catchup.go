// SPDX-License-Identifier: Apache-2.0

package app

import (
	"cmp"
	"context"
	"log/slog"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/httpx"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/source"
	"github.com/Smana/runlore/internal/source/alertmanager"
)

const (
	catchUpTries   = 5
	catchUpTimeout = 30 * time.Second // one request to Alertmanager
)

// buildFiring returns the question catchUp asks, or nil when there is nobody to ask: the
// Alertmanager source is off, or no URL is configured (said once, here).
func buildFiring(cfg *config.Config, log *slog.Logger) func(context.Context) ([]investigate.Request, error) {
	if _, on := cfg.Sources["alertmanager"]; !on {
		return nil
	}
	sc, err := cfg.AlertmanagerSource()
	if err != nil { // config.Load already refused it
		log.Warn("alerts firing at startup are not picked up", "err", err)
		return nil
	}
	baseURL := cmp.Or(sc.URL, cfg.Factory.Verify.AlertmanagerURL)
	if baseURL == "" {
		log.Info("alerts firing at startup are not picked up: set sources.alertmanager.url")
		return nil
	}
	hc := httpx.SecureClient(catchUpTimeout)
	return func(ctx context.Context) ([]investigate.Request, error) {
		return alertmanager.Firing(ctx, hc, baseURL, sc.Receiver)
	}
}

// catchUp sends the firing alerts nobody has looked at through the pipeline. It returns when
// ctx, one leadership term, is cancelled.
func catchUp(ctx context.Context, firing func(context.Context) ([]investigate.Request, error),
	stats investigate.RecurrenceStats, pipe *source.Pipeline, wait time.Duration, log *slog.Logger) {
	var alerts []investigate.Request
	for try := 1; ; try++ {
		var err error
		alerts, err = firing(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			break
		}
		if try == catchUpTries {
			log.Warn("could not ask Alertmanager what is firing; alerts sent while RunLore was down wait for their next notification",
				"tries", try, "err", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}

	todo := make([]investigate.Request, 0, len(alerts))
	for _, a := range alerts {
		// A look made after the alert started firing has answered it.
		// Resolve the routed TriggerKey first so multi-cluster alerts compare against
		// the target cluster's ledger entries, and unroutable alerts (tk == "") flow
		// into pipe.Ingest for unrouted reporting and metrics.
		tk := pipe.ResolvedTriggerKey(a)
		if tk != "" && !a.At.IsZero() && stats.Recurrence(tk).Last.After(a.At) {
			continue
		}
		todo = append(todo, a)
	}
	log.Info("caught up with Alertmanager",
		"firing", len(alerts), "already_answered", len(alerts)-len(todo), "submitted", len(todo))
	pipe.Ingest(ctx, source.MatchGated, source.DecodeResult{Requests: todo})
}
