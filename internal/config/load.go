// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/gitrev"
)

// Load reads, strictly parses, and validates a RunLore config file. Unknown keys
// are rejected (KnownFields) so a typo in a safety-critical field — e.g. an
// autonomy gate — fails loudly instead of being silently ignored.
func Load(path string) (*Config, error) {
	text, err := os.ReadFile(path) //nolint:gosec // G304: path is the operator-supplied config file
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	if err := checkRemoved(text); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(text))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	ApplyDefaults(&c)
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &c, nil
}

// ApplyDefaults fills in safe zero-value defaults for optional fields so that a
// minimal config (e.g. coalesce.enabled: true with no sub-fields) is valid and
// predictable without requiring every field to be spelled out.
//
// Exported so that a *Config built OUTSIDE Load — e.g. a config synthesized
// in-process from environment variables for the zero-config CLI path — can be
// brought to the same defaulted state as one read from a runlore.yaml. There must
// be exactly one place that knows these values; a second copy (even a "just the
// timeout" one) would drift the moment either side changes.
func ApplyDefaults(c *Config) {
	// Factory verification defaults, only once the integration is on.
	if c.Factory.Enabled() {
		if c.Factory.Soak == 0 {
			c.Factory.Soak = Duration(30 * time.Minute)
		}
		if c.Factory.Verify.MaxSteps == 0 {
			c.Factory.Verify.MaxSteps = 6
		}
		if c.Factory.Curation.Window == 0 {
			c.Factory.Curation.Window = Duration(7 * 24 * time.Hour)
		}
	}
	// Coalesce defaults: when enabled without explicit tuning, choose conservative
	// values that reduce storm noise without introducing too much investigation lag.
	if c.Investigation.Coalesce.Enabled {
		co := &c.Investigation.Coalesce
		if co.Debounce == 0 {
			co.Debounce = Duration(30 * time.Second)
		}
		if co.MaxWait == 0 {
			co.MaxWait = Duration(2 * time.Minute)
		}
		if co.MaxBatch == 0 {
			co.MaxBatch = 50
		}
		if co.Cooldown == 0 {
			co.Cooldown = Duration(10 * time.Minute)
		}
	}
	// GitOps-failure debounce default: when the window is unset (nil), wait 60s and
	// re-check before investigating — long enough to let reconcile-churn transients
	// clear, short enough to catch real failures promptly. An explicit `debounce: 0`
	// (non-nil) is left untouched, so it fires on every Ready=False as documented.
	// Applied unconditionally now that enablement lives under sources.gitops; it is
	// harmless when the gitops source is disabled (the debouncer is never built).
	if c.Triggers.GitOpsFailures.Debounce == nil {
		d := Duration(60 * time.Second)
		c.Triggers.GitOpsFailures.Debounce = &d
	}
	// Persistent what_changed mirror cap: an unset (0) max keeps at most 10 bare
	// mirrors on disk, evicting oldest-mtime first. NewMirrorCache applies the same
	// default, but filling it here keeps the effective config observable.
	if c.GitOps.Mirror.Max == 0 {
		c.GitOps.Mirror.Max = 10
	}
	if c.Outcome.ForgetAfter == nil {
		d := Duration(4320 * time.Hour)
		c.Outcome.ForgetAfter = &d
	}
	// Delivery retry default: an explicit `retry_for: 0` (non-nil) means one attempt.
	if c.Notify.RetryFor == nil {
		d := Duration(time.Hour)
		c.Notify.RetryFor = &d
	}
	// Incident debounce default: same 60s hold, for the same reason — let a transient,
	// self-resolving alert clear before burning a paid investigation on it. It also
	// keeps that alert's `resolved` webhook out of the outcome ledger, where it would
	// otherwise credit the recalled entry's resolve rate for a resolution the diagnosis
	// had nothing to do with. An explicit `debounce: 0` (non-nil) is left untouched and
	// investigates on every fire.
	if c.Triggers.Incidents.Debounce == nil {
		d := Duration(60 * time.Second)
		c.Triggers.Incidents.Debounce = &d
	}
	// cancel_queued_on_resolve defaults ON — and it, not the hold, is what filters
	// self-resolving noise on a default install. The debounce hold deliberately skips
	// CRITICAL alerts (a debounce must never delay the first look at a critical page),
	// and the shipped trigger matches `severity: [critical]` exclusively, so the hold
	// would otherwise be dead code there. Cancelling a QUEUED-but-not-started
	// investigation when the resolve lands gets the same saving — no paid investigation,
	// no `resolved` webhook crediting a recalled entry's resolve rate in the outcome
	// ledger — while adding ZERO latency to the page. An explicit `false` (non-nil) is
	// left untouched, for teams who want the post-hoc "why did it fire?" regardless.
	if c.Triggers.Incidents.CancelQueuedOnResolve == nil {
		b := true
		c.Triggers.Incidents.CancelQueuedOnResolve = &b
	}
	// Investigation rate limit: UNSET defaults to 30/h (cost-DoS guard — the count
	// of investigations was unbounded out of the box; the Helm chart already ships
	// an explicit 20). An explicit 0 keeps the documented unlimited meaning.
	if c.Investigation.RateLimit.MaxPerWindow == nil {
		n := 30
		c.Investigation.RateLimit.MaxPerWindow = &n
	}
	// Rate-limit window default: 1h when a per-window budget is in effect but no
	// window is given (a zero window would silently allow unlimited investigations).
	if *c.Investigation.RateLimit.MaxPerWindow > 0 && c.Investigation.RateLimit.Window == 0 {
		c.Investigation.RateLimit.Window = Duration(time.Hour)
	}
	// How long a request waits for a slot when the cap is full: unset is 1h, an
	// explicit 0 is kept (give up at once).
	if c.Investigation.RateLimit.MaxWait == nil {
		d := Duration(time.Hour)
		c.Investigation.RateLimit.MaxWait = &d
	}
	// Per-investigation deadline: bound a whole investigation (recall + every model/
	// tool call, incl. a hung git clone) so one stuck investigation can't starve the
	// single-worker queue. Default 10m when unset.
	if c.Investigation.Timeout == 0 {
		c.Investigation.Timeout = Duration(10 * time.Minute)
	}
	// Per-tool-call timeout: default to 60s when unset so one hung tool can't eat
	// the whole per-investigation budget while still allowing legitimately slow queries
	// (log scans, range PromQL) to finish. BuildInvestigator's 0→60s guard becomes a
	// no-op when already defaulted here; it remains as a safety net for callers that
	// bypass Load (e.g. tests that build a LoopInvestigator directly).
	if c.Investigation.ToolTimeout == 0 {
		c.Investigation.ToolTimeout = Duration(60 * time.Second)
	}
	// Safe-by-default resource caps (C3/B3-budget): anyone running `lore serve
	// --config` or `lore investigate` directly gets the same bounded defaults as
	// the Helm chart (values.yaml: max_tool_output_bytes=32768,
	// max_tokens_per_investigation=400000). Without these defaults only the chart
	// values.yaml applied the caps; a bare YAML config or a direct CLI run got
	// unlimited tool output and token budget, enabling unbounded LLM cost and
	// memory pressure.
	//
	// Consumer convention (unchanged — do NOT flip these, they are relied on across
	// internal/investigate): 0 is the "unlimited" sentinel for truncateOutput,
	// overBudget, and compactionTarget. We map the YAML opt-out value -1 back to 0
	// so consumers see the same unlimited sentinel they always have.
	//   -1 in YAML → 0 in struct (unlimited, opt-in)
	//    0 in YAML → bounded default (safe-by-default, applied here)
	//   >0 in YAML → preserved as-is (explicit user setting)
	switch c.Investigation.MaxToolOutputBytes {
	case -1:
		c.Investigation.MaxToolOutputBytes = 0 // -1 is the user-visible opt-out; map to consumer sentinel
	case 0:
		c.Investigation.MaxToolOutputBytes = 32768 // match the Helm chart default
	}
	switch c.Investigation.MaxTokensPerInvestigation {
	case -1:
		c.Investigation.MaxTokensPerInvestigation = 0 // -1 is the user-visible opt-out; map to consumer sentinel
	case 0:
		c.Investigation.MaxTokensPerInvestigation = 400000 // match the Helm chart default
	}
	// Interim progress-update default: when enabled without an explicit cadence,
	// ping every 5 steps — frequent enough to reassure on a long investigation,
	// sparse enough to avoid chat noise. Left at 0 when disabled (unused).
	if c.Investigation.ProgressUpdates.Enabled && c.Investigation.ProgressUpdates.EverySteps == 0 {
		c.Investigation.ProgressUpdates.EverySteps = 5
	}
	// Instant-recall trust defaults: when enabled without explicit tuning, keep the
	// margin and solo gates active. A zero margin_gap/solo_floor would degrade recall
	// to a bare similarity threshold — the exact brittleness this feature removes.
	// The commons syncer polls a SHARED, public upstream repo. Its documented default
	// is 24h ("a shared corpus changes slowly"), but nothing filled it — so an unset
	// interval reached Syncer.Run as 0 and fell through to the syncer's generic 5m
	// fallback: 288x the documented rate against someone else's GitHub repo, with the
	// startup log cheerfully printing "interval=0s".
	if cc := &c.Catalog.Commons; cc.URL != "" {
		if cc.Interval.Std() == 0 {
			cc.Interval = Duration(24 * time.Hour)
		}
		// branch and ref are two operator intentions — track a moving branch, or pin an
		// immutable revision — but a syncer follows exactly ONE revision. Collapse them
		// here, into git's own spelling, so the pin travels on the wire that already
		// exists rather than on a second field the syncer would have to reconcile.
		//
		// The fold deliberately refuses to overwrite a branch the operator set: that
		// leaves a conflicting pair intact for Validate (which runs after this) to
		// reject, instead of silently preferring one of the two.
		switch {
		case cc.Ref != "" && cc.Branch == "":
			cc.Branch = gitrev.QualifyTag(cc.Ref)
		case cc.Ref == "" && cc.Branch == "":
			cc.Branch = "main"
		}
	}
	if c.Catalog.InstantRecall.Enabled {
		ir := &c.Catalog.InstantRecall
		if ir.MinScore == 0 {
			ir.MinScore = 1.0
		}
		if ir.MarginGap == 0 {
			ir.MarginGap = 1.0
		}
		if ir.SoloFloor == 0 {
			ir.SoloFloor = 4.0
		}
		if ir.OutcomePrior == 0 {
			ir.OutcomePrior = 2.0
		}
		if ir.OutcomeFloor == 0 {
			ir.OutcomeFloor = 0.5
		}
		// Reranker (ON by default) defaults: a STABLE, corpus-independent threshold (0.7) is the
		// whole point — unlike solo_floor it does not need per-cluster tuning. K is bounded
		// small (one cheap call over a few candidates); the trivial min-score floor keeps
		// the paid call from ever running when retrieval surfaced nothing plausible.
		if ir.RerankEnabled() {
			if ir.RerankThreshold == 0 {
				ir.RerankThreshold = 0.7
			}
			if ir.RerankK == 0 {
				ir.RerankK = 5
			}
			if ir.RerankMinScore == 0 {
				ir.RerankMinScore = 0.1
			}
		}
		// Hybrid (cosine-gated) recall defaults, filled only once hybrid is on so a
		// disabled block stays at its zero value — the same rule the reranker above
		// follows. These were previously applied in app.BuildInvestigator, so nothing
		// but that one construction path could see them.
		if ir.Hybrid {
			if ir.HybridMinScore == 0 {
				ir.HybridMinScore = 0.80
			}
			if ir.HybridMarginGap == 0 {
				ir.HybridMarginGap = 0.05
			}
		}
	}
	if c.Catalog.InstantRecall.RerankBackend == "" {
		c.Catalog.InstantRecall.RerankBackend = "llm"
	}
	// The back-off cap is at least the cooldown: a lower one would mean nothing.
	if c.Investigation.RecurrenceCooldownMax == 0 {
		c.Investigation.RecurrenceCooldownMax = max(Duration(12*time.Hour), c.Investigation.RecurrenceCooldown)
	}
	// Causes are compared wherever a model can compare them.
	if c.Forge.DedupBackend == "" {
		c.Forge.DedupBackend = "bm25"
		if c.Model.Configured() {
			c.Forge.DedupBackend = "model"
		}
	}
	// The model backend's bars were measured with TestReplayLive (internal/samecause): on
	// glm-5.2, no labelled pair of different causes scored above 0.72. jev's stay required.
	if c.Forge.DedupBackend == "model" {
		if c.Forge.DedupSkipAbove == 0 {
			c.Forge.DedupSkipAbove = 0.85
		}
		if c.Forge.DedupAnnotateAbove == 0 {
			c.Forge.DedupAnnotateAbove = 0.5
		}
	}
	// Curation gates: the file-time dedup threshold and quality bar. Applied
	// UNCONDITIONALLY — unlike the opt-in blocks above — because the point is that
	// the resolved value is readable from the config alone, by `lore config show`,
	// by the Helm/telemetry guards, by anything that wants to know what the curator
	// would do without constructing one. They were previously filled inside
	// app.BuildCurator, so every other path saw 0: a threshold of 0 makes the dedup
	// gate fire on any hit at all, and a quality bar of 0 admits every finding.
	// Filling them here is inert when no forge is configured (no curator is built).
	if c.Forge.DupScore == 0 {
		c.Forge.DupScore = DefaultDupScore
	}
	if c.Forge.MinConfidence == 0 {
		c.Forge.MinConfidence = 0.75
	}
	if c.Curate.RejectionWindow == 0 {
		c.Curate.RejectionWindow = Duration(90 * 24 * time.Hour)
	}
	// Retirement pass defaults (opt-in): only fill the tuning knobs once the pass is
	// enabled, so a disabled block stays at its zero value and never wires the pass
	// in. Prior/Floor mirror the recall gate's outcome_prior/outcome_floor defaults
	// (2.0 / 0.5) so recall's fire gate and retirement agree on decay by default.
	if c.Curate.Retirement.Enabled {
		r := &c.Curate.Retirement
		if r.MinObservations == 0 {
			r.MinObservations = 3
		}
		if r.Floor == 0 {
			r.Floor = 0.5
		}
		if r.Prior == 0 {
			r.Prior = 2.0
		}
	}
	// Revalidation pass defaults (opt-in), filled on the same terms as retirement's.
	// MinInterval caps one entry to one confirmation PR a month; MaxOpen caps the
	// whole review queue.
	//
	// Floor/Prior INHERIT retirement's (already defaulted just above) rather than
	// restating the constants, because the disjointness the two passes claim is
	// arithmetic, not editorial: retirement fires strictly below the floor and
	// revalidation at or above it, which partitions entries only while both read the
	// SAME number. Deriving one from the other means an operator who tunes
	// retirement gets a still-coherent pair by default instead of a silent overlap
	// band. Retirement's own default backstops the case where it is disabled or
	// unset, so an unconfigured revalidation still lands on the recall gate's 0.5/2.0.
	if c.Curate.Revalidation.Enabled {
		r := &c.Curate.Revalidation
		if r.MinInterval == 0 {
			r.MinInterval = Duration(720 * time.Hour)
		}
		if r.MaxOpen == 0 {
			r.MaxOpen = 5
		}
		if r.Floor == 0 {
			r.Floor = c.Curate.Retirement.Floor
		}
		if r.Floor == 0 {
			r.Floor = 0.5
		}
		if r.Prior == 0 {
			r.Prior = c.Curate.Retirement.Prior
		}
		if r.Prior == 0 {
			r.Prior = 2.0
		}
	}
	// In-server sweep interval: always filled (harmless when mode: off) so callers
	// never see a zero interval.
	if c.Curate.Sweeps.Interval == 0 {
		c.Curate.Sweeps.Interval = Duration(6 * time.Hour)
	}
}
