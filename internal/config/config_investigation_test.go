// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestApplyDefaultsCoalesceEnabled(t *testing.T) {
	// Only coalesce.enabled set — all numeric fields should get safe defaults.
	var c Config
	c.Investigation.Coalesce.Enabled = true
	ApplyDefaults(&c)
	co := c.Investigation.Coalesce
	if co.Debounce.Std() != 30*time.Second {
		t.Fatalf("default Debounce: got %v, want 30s", co.Debounce.Std())
	}
	if co.MaxWait.Std() != 2*time.Minute {
		t.Fatalf("default MaxWait: got %v, want 2m", co.MaxWait.Std())
	}
	if co.MaxBatch != 50 {
		t.Fatalf("default MaxBatch: got %d, want 50", co.MaxBatch)
	}
	if co.Cooldown.Std() != 10*time.Minute {
		t.Fatalf("default Cooldown: got %v, want 10m", co.Cooldown.Std())
	}
}

func TestApplyDefaultsRateLimitWindow(t *testing.T) {
	var c Config
	n := 10
	c.Investigation.RateLimit.MaxPerWindow = &n
	ApplyDefaults(&c)
	if c.Investigation.RateLimit.Window.Std() != time.Hour {
		t.Fatalf("default Window: got %v, want 1h", c.Investigation.RateLimit.Window.Std())
	}
}

func TestApplyDefaultsInvestigationTimeout(t *testing.T) {
	// Unset ⇒ a 10m per-investigation deadline is applied (active out of the box).
	var c Config
	ApplyDefaults(&c)
	if c.Investigation.Timeout.Std() != 10*time.Minute {
		t.Fatalf("default investigation Timeout: got %v, want 10m", c.Investigation.Timeout.Std())
	}
	// Explicit value is respected, not overwritten.
	var c2 Config
	c2.Investigation.Timeout = Duration(2 * time.Minute)
	ApplyDefaults(&c2)
	if c2.Investigation.Timeout.Std() != 2*time.Minute {
		t.Fatalf("explicit Timeout overwritten: got %v, want 2m", c2.Investigation.Timeout.Std())
	}
}

func TestApplyDefaultsToolTimeout(t *testing.T) {
	// Unset ⇒ 60s default is applied so cfg.Investigation.ToolTimeout is non-zero
	// after Load(); BuildInvestigator's 0→60s guard then becomes a no-op safety net.
	var c Config
	ApplyDefaults(&c)
	if c.Investigation.ToolTimeout.Std() != 60*time.Second {
		t.Fatalf("default ToolTimeout: got %v, want 60s", c.Investigation.ToolTimeout.Std())
	}
	// Explicit value is respected, not overwritten.
	var c2 Config
	c2.Investigation.ToolTimeout = Duration(30 * time.Second)
	ApplyDefaults(&c2)
	if c2.Investigation.ToolTimeout.Std() != 30*time.Second {
		t.Fatalf("explicit ToolTimeout overwritten: got %v, want 30s", c2.Investigation.ToolTimeout.Std())
	}
}

func TestValidateRejectsNegativeToolTimeout(t *testing.T) {
	// time.ParseDuration accepts negative durations; a negative tool_timeout
	// silently disables the feature (fails the > 0 guard) instead of setting a
	// timeout, so it must be rejected at validation time.
	c := &Config{Investigation: Investigation{ToolTimeout: Duration(-1 * time.Second)}}
	if err := c.Validate(); err == nil {
		t.Fatal("negative investigation.tool_timeout must be rejected by Validate")
	}
	// Zero is the "use the default" sentinel and must be accepted.
	ok := &Config{}
	if err := ok.Validate(); err != nil {
		t.Fatalf("zero tool_timeout (use default) must validate clean: %v", err)
	}
	// Positive value is fine.
	pos := &Config{Investigation: Investigation{ToolTimeout: Duration(45 * time.Second)}}
	if err := pos.Validate(); err != nil {
		t.Fatalf("positive tool_timeout must validate clean: %v", err)
	}
}

func TestApplyDefaultsInstantRecall(t *testing.T) {
	// enabled with no tuning → margin/solo gates and decay knobs default to active values.
	var c Config
	c.Catalog.InstantRecall.Enabled = true
	ApplyDefaults(&c)
	ir := c.Catalog.InstantRecall
	if ir.MinScore != 1.0 || ir.MarginGap != 1.0 || ir.SoloFloor != 4.0 {
		t.Fatalf("instant-recall defaults not applied: %+v", ir)
	}
	if ir.OutcomePrior != 2.0 || ir.OutcomeFloor != 0.5 {
		t.Fatalf("recall-decay defaults not applied: %+v", ir)
	}
}

// TestApplyDefaultsCurationGates pins the curation gates to ApplyDefaults, where
// every sibling default already lives.
//
// They used to be filled inside app.BuildCurator, which meant any path that did
// not build a curator saw 0: `lore config show`, the Helm values guards, and
// telemetry's scoreBuckets alignment test, which had to restate 5.0 as a bare
// literal because there was no resolved value to read. A default that only
// exists on one construction path is not the deployment's default, it is that
// path's local variable.
//
// Applied unconditionally (not gated on forge credentials) precisely so the
// resolved value is readable without building a forge client; it is inert when
// no curator is wired.
func TestRejectionWindowDefaultAndBounds(t *testing.T) {
	c := &Config{}
	ApplyDefaults(c)
	if got := c.Curate.RejectionWindow.Std(); got != 90*24*time.Hour {
		t.Fatalf("default = %v, want 90 days", got)
	}
	c.Curate.RejectionWindow = Duration(-time.Hour)
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "curate.rejection_window") {
		t.Fatalf("a negative window must be refused, got %v", err)
	}
}

func TestApplyDefaultsCurationGates(t *testing.T) {
	var c Config
	ApplyDefaults(&c)
	if c.Forge.DupScore != 5.0 {
		t.Errorf("default forge.dup_score: got %g, want 5.0", c.Forge.DupScore)
	}
	if c.Forge.MinConfidence != 0.75 {
		t.Errorf("default forge.min_confidence: got %g, want 0.75", c.Forge.MinConfidence)
	}
	// Explicit values are respected, not overwritten.
	var c2 Config
	c2.Forge.DupScore, c2.Forge.MinConfidence = 2.5, 0.9
	ApplyDefaults(&c2)
	if c2.Forge.DupScore != 2.5 || c2.Forge.MinConfidence != 0.9 {
		t.Errorf("explicit curation gates overwritten: dup_score=%g min_confidence=%g", c2.Forge.DupScore, c2.Forge.MinConfidence)
	}
}

// TestApplyDefaultsHybridRecall covers the same class for hybrid recall's cosine
// gates, which had their defaults stranded in app.BuildInvestigator. Gated on
// `hybrid: true` for the same reason the other instant-recall knobs are gated on
// `enabled`: a disabled block stays at its zero value.
func TestApplyDefaultsHybridRecall(t *testing.T) {
	var c Config
	c.Catalog.InstantRecall.Enabled = true
	c.Catalog.InstantRecall.Hybrid = true
	ApplyDefaults(&c)
	ir := c.Catalog.InstantRecall
	if ir.HybridMinScore != 0.80 || ir.HybridMarginGap != 0.05 {
		t.Errorf("hybrid recall defaults not applied: min_score=%g margin_gap=%g", ir.HybridMinScore, ir.HybridMarginGap)
	}
	// Off ⇒ untouched, so the zero value still means "hybrid is not running".
	var off Config
	off.Catalog.InstantRecall.Enabled = true
	ApplyDefaults(&off)
	if off.Catalog.InstantRecall.HybridMinScore != 0 || off.Catalog.InstantRecall.HybridMarginGap != 0 {
		t.Errorf("hybrid defaults filled while hybrid is off: %+v", off.Catalog.InstantRecall)
	}
	// Explicit values are respected.
	var c2 Config
	c2.Catalog.InstantRecall.Enabled, c2.Catalog.InstantRecall.Hybrid = true, true
	c2.Catalog.InstantRecall.HybridMinScore, c2.Catalog.InstantRecall.HybridMarginGap = 0.6, 0.2
	ApplyDefaults(&c2)
	if c2.Catalog.InstantRecall.HybridMinScore != 0.6 || c2.Catalog.InstantRecall.HybridMarginGap != 0.2 {
		t.Errorf("explicit hybrid gates overwritten: %+v", c2.Catalog.InstantRecall)
	}
}

func TestApplyDefaultsRecallDecayExplicit(t *testing.T) {
	// Explicit decay knobs must not be overwritten.
	var c Config
	c.Catalog.InstantRecall.Enabled = true
	c.Catalog.InstantRecall.OutcomePrior = 5.0
	c.Catalog.InstantRecall.OutcomeFloor = 0.3
	ApplyDefaults(&c)
	ir := c.Catalog.InstantRecall
	if ir.OutcomePrior != 5.0 || ir.OutcomeFloor != 0.3 {
		t.Fatalf("explicit recall-decay values overwritten: %+v", ir)
	}
}

// rerankPtr is a *bool literal helper for the three-state rerank knob.
func rerankPtr(b bool) *bool { return &b }

// TestRerankEnabledDefault pins the three-state default: instant_recall enabled
// with rerank UNSET ⇒ the reranker is ON (the calibrated gate is what makes recall
// fire out of the box); explicit false disables; disabled recall is always off.
func TestRerankEnabledDefault(t *testing.T) {
	on := InstantRecall{Enabled: true} // Rerank nil ⇒ default ON
	if !on.RerankEnabled() {
		t.Fatal("instant_recall enabled with unset rerank must default the reranker ON")
	}
	if (InstantRecall{Enabled: true, Rerank: rerankPtr(false)}).RerankEnabled() {
		t.Fatal("explicit rerank:false must disable the reranker")
	}
	if !(InstantRecall{Enabled: true, Rerank: rerankPtr(true)}).RerankEnabled() {
		t.Fatal("explicit rerank:true must enable the reranker")
	}
	if (InstantRecall{Enabled: false, Rerank: rerankPtr(true)}).RerankEnabled() {
		t.Fatal("recall disabled ⇒ reranker off regardless of the rerank knob")
	}
}

func TestApplyDefaultsRecallRerank(t *testing.T) {
	// Enabled with no tuning → the reranker is ON by default and its knobs default to
	// the stable, corpus-independent values (nothing to set for it to work).
	var c Config
	c.Catalog.InstantRecall.Enabled = true // Rerank unset ⇒ ON
	ApplyDefaults(&c)
	ir := c.Catalog.InstantRecall
	if ir.RerankThreshold != 0.7 || ir.RerankK != 5 || ir.RerankMinScore != 0.1 {
		t.Fatalf("rerank defaults not applied under the default-on path: %+v", ir)
	}
	// Explicit rerank:false (legacy BM25-magnitude gate) ⇒ knobs stay zero (unused).
	var off Config
	off.Catalog.InstantRecall.Enabled = true
	off.Catalog.InstantRecall.Rerank = rerankPtr(false)
	ApplyDefaults(&off)
	if off.Catalog.InstantRecall.RerankThreshold != 0 || off.Catalog.InstantRecall.RerankK != 0 {
		t.Fatalf("rerank knobs must stay zero when rerank is explicitly off: %+v", off.Catalog.InstantRecall)
	}
	// Explicit rerank knobs are respected, not overwritten.
	var ex Config
	ex.Catalog.InstantRecall.Enabled = true
	ex.Catalog.InstantRecall.RerankThreshold = 0.85
	ex.Catalog.InstantRecall.RerankK = 3
	ApplyDefaults(&ex)
	if ex.Catalog.InstantRecall.RerankThreshold != 0.85 || ex.Catalog.InstantRecall.RerankK != 3 {
		t.Fatalf("explicit rerank values overwritten: %+v", ex.Catalog.InstantRecall)
	}
}

func TestValidateRecallRerank(t *testing.T) {
	base := func() Config {
		var c Config
		c.Catalog.InstantRecall.Enabled = true // Rerank unset ⇒ ON
		return c
	}
	// Defaulted config validates.
	ok := base()
	ApplyDefaults(&ok)
	if err := ok.Validate(); err != nil {
		t.Fatalf("defaulted rerank config must validate, got %v", err)
	}
	// Threshold out of (0,1] is rejected (it is a calibrated probability).
	for _, bad := range []float64{-0.1, 0, 1.5} {
		c := base()
		c.Catalog.InstantRecall.RerankThreshold = bad
		c.Catalog.InstantRecall.RerankK = 5
		c.Catalog.InstantRecall.RerankMinScore = 0.1
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "rerank_threshold") {
			t.Fatalf("threshold %g must be rejected, got %v", bad, err)
		}
	}
	// K < 1 is rejected.
	c := base()
	c.Catalog.InstantRecall.RerankThreshold = 0.7
	c.Catalog.InstantRecall.RerankK = 0 // explicit-but-would-default; force via a post-default check
	c.Catalog.InstantRecall.RerankMinScore = 0.1
	// ApplyDefaults would fill K=5, so exercise Validate directly with an out-of-range K.
	c.Catalog.InstantRecall.RerankK = -1
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "rerank_k") {
		t.Fatalf("rerank_k -1 must be rejected, got %v", err)
	}
	// Negative min-score is rejected.
	c2 := base()
	c2.Catalog.InstantRecall.RerankThreshold = 0.7
	c2.Catalog.InstantRecall.RerankK = 5
	c2.Catalog.InstantRecall.RerankMinScore = -1
	if err := c2.Validate(); err == nil || !strings.Contains(err.Error(), "rerank_min_score") {
		t.Fatalf("negative rerank_min_score must be rejected, got %v", err)
	}
	// Explicit rerank:false ⇒ the knobs are not validated (they are unused).
	off := Config{}
	off.Catalog.InstantRecall.Enabled = true
	off.Catalog.InstantRecall.Rerank = rerankPtr(false)
	off.Catalog.InstantRecall.RerankThreshold = 99 // nonsense, but ignored while rerank is off
	if err := off.Validate(); err != nil {
		t.Fatalf("rerank OFF must ignore rerank knobs, got %v", err)
	}
}

func TestApplyDefaultsDoesNotOverride(t *testing.T) {
	// Explicit values must not be overwritten.
	var c Config
	c.Investigation.Coalesce.Enabled = true
	c.Investigation.Coalesce.Debounce = Duration(5 * time.Second)
	c.Investigation.Coalesce.MaxBatch = 3
	ApplyDefaults(&c)
	if c.Investigation.Coalesce.Debounce.Std() != 5*time.Second {
		t.Fatalf("explicit Debounce overwritten: got %v", c.Investigation.Coalesce.Debounce.Std())
	}
	if c.Investigation.Coalesce.MaxBatch != 3 {
		t.Fatalf("explicit MaxBatch overwritten: got %d", c.Investigation.Coalesce.MaxBatch)
	}
}

func TestInvestigationConfigParse(t *testing.T) {
	const y = `
investigation:
  coalesce:
    enabled: true
    debounce: 30s
    max_wait: 2m
    max_batch: 50
    cooldown: 10m
    correlation_labels: [alertname, namespace]
  rate_limit:
    max_per_window: 20
    window: 1h
    max_requeues: 10
  max_steps: 15
  max_tool_output_bytes: 16384
  max_tokens_per_investigation: 120000
  tool_timeout: 45s
  pod_log_namespaces: [flux-system, kube-system]
telemetry:
  metrics_enabled: true
`
	var c Config
	if err := yaml.Unmarshal([]byte(y), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := strings.Join(c.Investigation.PodLogNamespaces, ","); got != "flux-system,kube-system" {
		t.Fatalf("pod_log_namespaces: got %q", got)
	}
	if !c.Investigation.Coalesce.Enabled {
		t.Fatal("coalesce.enabled should be true")
	}
	if c.Investigation.Coalesce.Debounce.Std() != 30*time.Second {
		t.Fatalf("debounce: got %v", c.Investigation.Coalesce.Debounce.Std())
	}
	if c.Investigation.RateLimit.MaxPerWindow == nil || *c.Investigation.RateLimit.MaxPerWindow != 20 {
		t.Fatalf("max_per_window: got %v", c.Investigation.RateLimit.MaxPerWindow)
	}
	if c.Investigation.RateLimit.MaxRequeues != 10 {
		t.Fatalf("max_requeues: got %d", c.Investigation.RateLimit.MaxRequeues)
	}
	if c.Investigation.MaxSteps != 15 || c.Investigation.MaxToolOutputBytes != 16384 {
		t.Fatalf("scalar fields: %+v", c.Investigation)
	}
	if c.Investigation.ToolTimeout.Std() != 45*time.Second {
		t.Fatalf("tool_timeout: got %v, want 45s", c.Investigation.ToolTimeout.Std())
	}
	if got := strings.Join(c.Investigation.Coalesce.CorrelationLabels, ","); got != "alertname,namespace" {
		t.Fatalf("correlation_labels: got %q", got)
	}
	if !c.Telemetry.MetricsEnabled {
		t.Fatal("telemetry.metrics_enabled should be true")
	}
}

func TestPodLogNamespacesNilVsEmptyVsPopulated(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantNil bool
		want    []string
	}{
		{
			name:    "omitted is nil (incident namespace fallback)",
			yaml:    "investigation: {}\n",
			wantNil: true,
		},
		{
			name:    "explicit null is nil (incident namespace fallback)",
			yaml:    "investigation:\n  pod_log_namespaces: null\n",
			wantNil: true,
		},
		{
			name:    "explicit empty list is non-nil empty (disables pod_logs)",
			yaml:    "investigation:\n  pod_log_namespaces: []\n",
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "populated allowlist is preserved",
			yaml:    "investigation:\n  pod_log_namespaces: [flux-system]\n",
			wantNil: false,
			want:    []string{"flux-system"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := loadLogs(t, tc.yaml)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := c.Investigation.PodLogNamespaces
			if (got == nil) != tc.wantNil {
				t.Fatalf("PodLogNamespaces == nil is %v, want %v (got=%#v)", got == nil, tc.wantNil, got)
			}
			if !tc.wantNil && strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("PodLogNamespaces = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestValidateGlobalPodLogNamespaces(t *testing.T) {
	cases := []struct {
		name     string
		yaml     string
		wantErrs []string
	}{
		{
			name: "omitted accepted",
			yaml: "investigation: {}\n",
		},
		{
			name: "null accepted",
			yaml: "investigation:\n  pod_log_namespaces: null\n",
		},
		{
			name: "empty list accepted",
			yaml: "investigation:\n  pod_log_namespaces: []\n",
		},
		{
			name: "valid list accepted",
			yaml: "investigation:\n  pod_log_namespaces: [flux-system, payments]\n",
		},
		{
			name:     "empty string rejected",
			yaml:     "investigation:\n  pod_log_namespaces: [\"\"]\n",
			wantErrs: []string{"investigation.pod_log_namespaces[0]"},
		},
		{
			name:     "whitespace-only rejected",
			yaml:     "investigation:\n  pod_log_namespaces: [\"  \"]\n",
			wantErrs: []string{"investigation.pod_log_namespaces[0]"},
		},
		{
			name:     "surrounding whitespace rejected",
			yaml:     "investigation:\n  pod_log_namespaces: [\" flux-system \"]\n",
			wantErrs: []string{"investigation.pod_log_namespaces[0]", "whitespace"},
		},
		{
			name:     "internal whitespace rejected",
			yaml:     "investigation:\n  pod_log_namespaces: [\"flux system\"]\n",
			wantErrs: []string{"investigation.pod_log_namespaces[0]", "whitespace"},
		},
		{
			name:     "duplicate rejected",
			yaml:     "investigation:\n  pod_log_namespaces: [flux-system, payments, flux-system]\n",
			wantErrs: []string{"investigation.pod_log_namespaces[2]", "duplicate"},
		},
		{
			name:     "trimmed duplicate rejected",
			yaml:     "investigation:\n  pod_log_namespaces: [flux-system, \" flux-system \"]\n",
			wantErrs: []string{"investigation.pod_log_namespaces[1]", "whitespace", "duplicate"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadLogs(t, tc.yaml)
			if len(tc.wantErrs) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %v, got nil", tc.wantErrs)
			}
			for _, sub := range tc.wantErrs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q does not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestApplyDefaultsProgressUpdates(t *testing.T) {
	// Enabled without an explicit cadence ⇒ default 5.
	var c Config
	c.Investigation.ProgressUpdates.Enabled = true
	ApplyDefaults(&c)
	if c.Investigation.ProgressUpdates.EverySteps != 5 {
		t.Fatalf("default every_steps: got %d, want 5", c.Investigation.ProgressUpdates.EverySteps)
	}
	// Explicit cadence respected.
	var c2 Config
	c2.Investigation.ProgressUpdates.Enabled = true
	c2.Investigation.ProgressUpdates.EverySteps = 3
	ApplyDefaults(&c2)
	if c2.Investigation.ProgressUpdates.EverySteps != 3 {
		t.Fatalf("explicit every_steps overwritten: got %d, want 3", c2.Investigation.ProgressUpdates.EverySteps)
	}
	// Disabled ⇒ left at 0 (unused).
	var c3 Config
	ApplyDefaults(&c3)
	if c3.Investigation.ProgressUpdates.EverySteps != 0 {
		t.Fatalf("disabled every_steps must stay 0, got %d", c3.Investigation.ProgressUpdates.EverySteps)
	}
}

func TestValidateProgressUpdatesEverySteps(t *testing.T) {
	// Enabled with a negative cadence is rejected (ApplyDefaults fills unset 0 with 5,
	// so only an explicit negative reaches Validate).
	var c Config
	c.Investigation.ProgressUpdates.Enabled = true
	c.Investigation.ProgressUpdates.EverySteps = -1
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "every_steps") {
		t.Fatalf("expected every_steps validation error, got %v", err)
	}
	// Enabled + positive cadence passes.
	var ok Config
	ok.Investigation.ProgressUpdates.Enabled = true
	ok.Investigation.ProgressUpdates.EverySteps = 5
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid progress config rejected: %v", err)
	}
}

func TestValidatePricingNonNegative(t *testing.T) {
	// Negative rate on the main model is rejected.
	var c Config
	c.Model.Pricing = &Pricing{InputUSDPerMTok: -1}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "model.pricing") {
		t.Fatalf("expected model.pricing validation error, got %v", err)
	}
	// Negative rate on the verify override is rejected.
	var c2 Config
	c2.Model.Verify = &ModelOverride{Pricing: &Pricing{OutputUSDPerMTok: -5}}
	if err := c2.Validate(); err == nil || !strings.Contains(err.Error(), "model.verify.pricing") {
		t.Fatalf("expected model.verify.pricing validation error, got %v", err)
	}
	// And on the chat override: model.chat.pricing is decoded like its siblings
	// and documented like its siblings, so an invalid rate must fail at startup
	// like its siblings rather than sit in the config looking authoritative.
	var c3 Config
	c3.Model.Chat = &ModelOverride{Model: "small-cheap-model", Pricing: &Pricing{CachedInputUSDPerMTok: -0.5}}
	if err := c3.Validate(); err == nil || !strings.Contains(err.Error(), "model.chat.pricing") {
		t.Fatalf("expected model.chat.pricing validation error, got %v", err)
	}
	// Non-negative rates pass.
	var ok Config
	ok.Model.Pricing = &Pricing{InputUSDPerMTok: 3, OutputUSDPerMTok: 15, CachedInputUSDPerMTok: 0.3}
	ok.Model.Chat = &ModelOverride{Model: "small-cheap-model", Pricing: &Pricing{InputUSDPerMTok: 1, OutputUSDPerMTok: 5}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid pricing rejected: %v", err)
	}
}

// TestApplyDefaultsResourceCaps locks in the safe-by-default resource caps
// (C3/B3-budget): a zero-value config must get the bounded Helm-chart defaults
// (32768 bytes / 400000 tokens) so that `lore serve --config` and `lore
// investigate` are never silently unbounded.
func TestApplyDefaultsResourceCaps(t *testing.T) {
	// Unset (zero) → bounded defaults are applied (match the Helm chart values.yaml).
	var c Config
	ApplyDefaults(&c)
	if c.Investigation.MaxToolOutputBytes != 32768 {
		t.Fatalf("default MaxToolOutputBytes: got %d, want 32768", c.Investigation.MaxToolOutputBytes)
	}
	if c.Investigation.MaxTokensPerInvestigation != 400000 {
		t.Fatalf("default MaxTokensPerInvestigation: got %d, want 400000", c.Investigation.MaxTokensPerInvestigation)
	}
}

// TestApplyDefaultsResourceCapsUnlimited confirms that -1 (the user-visible
// opt-out) maps to 0 (the consumer's unlimited sentinel used by truncateOutput,
// overBudget, and compactionTarget) so internal/investigate never has to know
// about -1.
func TestApplyDefaultsResourceCapsUnlimited(t *testing.T) {
	var c Config
	c.Investigation.MaxToolOutputBytes = -1
	c.Investigation.MaxTokensPerInvestigation = -1
	ApplyDefaults(&c)
	if c.Investigation.MaxToolOutputBytes != 0 {
		t.Fatalf("-1 MaxToolOutputBytes must map to 0 (unlimited sentinel), got %d", c.Investigation.MaxToolOutputBytes)
	}
	if c.Investigation.MaxTokensPerInvestigation != 0 {
		t.Fatalf("-1 MaxTokensPerInvestigation must map to 0 (unlimited sentinel), got %d", c.Investigation.MaxTokensPerInvestigation)
	}
}

// TestApplyDefaultsResourceCapsExplicit asserts that an explicitly-set positive
// value is preserved and not clobbered by the defaulting logic.
func TestApplyDefaultsResourceCapsExplicit(t *testing.T) {
	var c Config
	c.Investigation.MaxToolOutputBytes = 16384
	c.Investigation.MaxTokensPerInvestigation = 50000
	ApplyDefaults(&c)
	if c.Investigation.MaxToolOutputBytes != 16384 {
		t.Fatalf("explicit MaxToolOutputBytes overwritten: got %d, want 16384", c.Investigation.MaxToolOutputBytes)
	}
	if c.Investigation.MaxTokensPerInvestigation != 50000 {
		t.Fatalf("explicit MaxTokensPerInvestigation overwritten: got %d, want 50000", c.Investigation.MaxTokensPerInvestigation)
	}
}

// TestMaxCostPerInvestigationIsOptIn pins the config surface of the USD ceiling and,
// deliberately, its DIFFERENCE from the token sibling above.
//
// max_tokens_per_investigation ships a bounded default (400000) because a token is a
// provider-neutral unit: the same number means the same thing on every model, so a
// safe default can be chosen for an operator. A dollar is not. A self-hosted operator
// picks their own model and supplies their own rates via model.pricing, so any default
// denominated in USD would be generous for one deployment and punitive for the next —
// and would silently cut runs short on an upgrade nobody asked for. Unset therefore
// means NO cost ceiling, and there is no -1 opt-out to mirror (0 already means off,
// so -1 would have no job).
func TestMaxCostPerInvestigationIsOptIn(t *testing.T) {
	var c Config
	ApplyDefaults(&c)
	if c.Investigation.MaxCostPerInvestigation != 0 {
		t.Fatalf("max_cost_per_investigation must default to 0 (no ceiling), got %v — "+
			"a dollar figure cannot be defaulted for an operator whose model and rates RunLore does not choose",
			c.Investigation.MaxCostPerInvestigation)
	}
	var explicit Config
	explicit.Investigation.MaxCostPerInvestigation = 2.5
	ApplyDefaults(&explicit)
	if explicit.Investigation.MaxCostPerInvestigation != 2.5 {
		t.Fatalf("explicit max_cost_per_investigation overwritten: got %v, want 2.5",
			explicit.Investigation.MaxCostPerInvestigation)
	}
}

// TestMaxCostPerInvestigationParsesFromYAML pins the yaml key an operator actually
// types; a struct-only test would pass with any tag.
func TestMaxCostPerInvestigationParsesFromYAML(t *testing.T) {
	var c Config
	if err := yaml.Unmarshal([]byte("investigation:\n  max_cost_per_investigation: 1.75\n"), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if c.Investigation.MaxCostPerInvestigation != 1.75 {
		t.Fatalf("max_cost_per_investigation did not parse: got %v, want 1.75", c.Investigation.MaxCostPerInvestigation)
	}
}

// TestValidateRejectsNegativeMaxCost fails a negative ceiling loudly instead of
// treating it as "off". The token sibling teaches operators that -1 means unlimited;
// copying that idiom here would produce a config that reads as an opt-out and
// behaves as one only by accident, so it is rejected with the reason spelled out.
func TestValidateRejectsNegativeMaxCost(t *testing.T) {
	var c Config
	c.Investigation.MaxCostPerInvestigation = -1
	err := c.Validate()
	if err == nil {
		t.Fatal("a negative max_cost_per_investigation must be rejected, not silently disabled")
	}
	if !strings.Contains(err.Error(), "max_cost_per_investigation") {
		t.Fatalf("error must name the offending key, got %v", err)
	}
	c.Investigation.MaxCostPerInvestigation = 1.5
	if err := c.Validate(); err != nil {
		t.Fatalf("a positive ceiling must be accepted: %v", err)
	}
}

// An unset max_wait is one hour; an explicit 0 stays 0 (give up at once).
func TestRateLimitMaxWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want time.Duration
	}{
		{"unset", "investigation: {}\n", time.Hour},
		{"zero", "investigation:\n  rate_limit:\n    max_wait: 0s\n", 0},
		{"set", "investigation:\n  rate_limit:\n    max_wait: 5m\n", 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Config
			if err := yaml.Unmarshal([]byte(tc.yaml), &c); err != nil {
				t.Fatal(err)
			}
			ApplyDefaults(&c)
			got := c.Investigation.RateLimit.MaxWait
			if got == nil || got.Std() != tc.want {
				t.Fatalf("max_wait = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestRateLimitNegativeMaxWaitRefused(t *testing.T) {
	var c Config
	ApplyDefaults(&c)
	d := Duration(-time.Second)
	c.Investigation.RateLimit.MaxWait = &d
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "max_wait") {
		t.Fatalf("Validate = %v, want an error naming max_wait", err)
	}
}
