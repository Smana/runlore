// SPDX-License-Identifier: Apache-2.0

package app

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/samecause"
	"github.com/Smana/runlore/internal/telemetry"

	github "github.com/Smana/runlore/internal/forge/github"
	gitlabforge "github.com/Smana/runlore/internal/forge/gitlab"
)

// forgeClient is the Learn-loop forge surface: both curator.Curator.Forge
// (providers.CurationForge) and investigate.Reinvestigator.Forge
// (providers.ReinvestForge) need a client satisfying BOTH, so buildForge
// returns one concrete type wired for whichever provider is configured.
//
// IsPROpen and AppendToEntryOnPR are included too (rather than left to a
// narrower cast at the thread call site) because it is the same concrete client
// either way: serve.go hands this exact value to thread.Responder, which needs
// IsPROpen to refuse to write onto a merged KB PR and AppendToEntryOnPR to put
// a thread's later notes INSIDE the entry its first note opened rather than
// beside it — see thread.Forge.
type forgeClient interface {
	providers.CurationForge
	providers.ReinvestForge
	CommentOnPR(ctx context.Context, number int, body string) error
	IsPROpen(ctx context.Context, number int) (bool, error)
	AppendToEntryOnPR(ctx context.Context, number int, body, key string) error
}

// buildForge constructs the curation/reinvestigation forge client selected by
// cfg.Forge.Provider ("github", the default, or "gitlab"), or nil when it
// cannot be built: no kb_repo, no usable credential, or (github only, since
// config.Validate already fail-closes gitlab's kb_repo shape at load time) a
// kb_repo that isn't "owner/name". Centralizing this here is what lets
// BuildCurator and BuildReinvestigator share one provider-selection point
// instead of drifting.
func buildForge(cfg *config.Config, log *slog.Logger) forgeClient {
	if cfg.Forge.KBRepo == "" {
		return nil
	}
	base := cfg.Forge.BaseBranch
	if base == "" {
		base = "main"
	}
	switch cfg.Forge.Provider {
	case "", "github":
		// A nil *github.Client must not become a non-nil forgeClient.
		if c := buildGitHubClient(cfg, log); c != nil {
			return c
		}
		return nil
	case "gitlab":
		token := BuildGitLabTokenSource(cfg, log)
		if token == nil {
			return nil
		}
		return gitlabforge.New(cfg.Forge.GitLab.BaseURL, cfg.Forge.KBRepo, base, gitlabforge.TokenFunc(token))
	default:
		// config.Validate already rejects an unknown provider at load time; this
		// is an extra fail-safe for a *Config built outside Load.
		log.Warn("forge disabled: unknown forge.provider", "provider", cfg.Forge.Provider)
		return nil
	}
}

// buildGitHubClient is the KB repository's GitHub client, or nil when forge.provider is not github,
// there is no kb_repo or usable credential, or kb_repo is not owner/name. buildForge returns the
// narrower forgeClient, which lacks PullSummary and PREntry, and one of its branches is GitLab, so
// the factory's wiring cannot assert its way back to a *github.Client.
func buildGitHubClient(cfg *config.Config, log *slog.Logger) *github.Client {
	if cfg.Forge.KBRepo == "" || (cfg.Forge.Provider != "" && cfg.Forge.Provider != "github") {
		return nil
	}
	token := BuildForgeTokenSource(cfg, log)
	if token == nil {
		return nil
	}
	owner, repo, ok := strings.Cut(cfg.Forge.KBRepo, "/")
	if !ok {
		log.Warn("forge disabled: kb_repo must be owner/name", "kb_repo", cfg.Forge.KBRepo)
		return nil
	}
	base := cfg.Forge.BaseBranch
	if base == "" {
		base = "main"
	}
	client := newKBClient(cfg, owner, repo, base, github.TokenFunc(token))
	// PullSummary reads the pull request of a fix, in a repository the KB token cannot reach.
	pulls := appTokenSource(cfg, github.PullRead, log)
	client.Elsewhere = func(ctx context.Context, _ string) (string, error) { return pulls.Token(ctx) }
	return client
}

// newKBClient is the one way to build the KB repository's client. Under factory.curation.defer the
// threat check runs and accepted skips it, so RunLore's own later write takes accepted off. Without
// defer accepted alone earns ready-to-merge, and a thread note must not cost it.
func newKBClient(cfg *config.Config, owner, repo, base string, token github.TokenFunc) *github.Client {
	client := github.New(cfg.Forge.GitHubAPIURL, owner, repo, base, token)
	client.RevokeAcceptedOnEdit = cfg.Factory.Curation.Defer
	return client
}

// BuildCurator returns a Curator when the forge credentials + KB repo are
// configured, else nil.
func BuildCurator(cfg *config.Config, cat *catalog.Catalog, metrics *telemetry.Metrics, log *slog.Logger) *curator.Curator {
	client := buildForge(cfg, log)
	if client == nil {
		return nil
	}
	// dup_score / min_confidence are resolved by config.ApplyDefaults (5.0 / 0.75),
	// not coalesced here. They used to be defaulted in this function, which made the
	// effective threshold visible on this construction path and nowhere else — the
	// same numbers were 0 to `lore config show` and to every guard reading the
	// config. Read them straight, so what the curator runs under is what the
	// resolved config says.
	dup, minConf := cfg.Forge.DupScore, cfg.Forge.MinConfidence
	// Verdicts the operator has configured to stay out of the KB review queue (e.g.
	// no_action). nil when unset ⇒ every verdict is eligible to draft a PR. Validated
	// against the verdict enum in Config.Validate, so entries here are already known.
	var skipVerdicts map[providers.Verdict]bool
	if len(cfg.Forge.SkipVerdicts) > 0 {
		skipVerdicts = make(map[providers.Verdict]bool, len(cfg.Forge.SkipVerdicts))
		for _, v := range cfg.Forge.SkipVerdicts {
			skipVerdicts[providers.Verdict(v)] = true
		}
	}
	cur := &curator.Curator{Forge: client, DupScore: dup, MinConfidence: minConf, SkipVerdicts: skipVerdicts, Metrics: metrics, Log: log}
	cur.ScopeEnvironments = cfg.Clusters.Enabled()
	if cat != nil { // assign via concrete check to avoid a typed-nil interface
		cur.Catalog = cat
	}
	cur.RejectionWindow = cfg.Curate.RejectionWindow.Std()
	wireComparer(cur, cfg, metrics, log)
	log.Info("curator enabled", append([]any{"provider", forgeProviderName(cfg), "repo", cfg.Forge.KBRepo,
		"min_confidence", minConf, "skip_verdicts", cfg.Forge.SkipVerdicts}, gateAttrs(cur, cfg)...)...)
	cur.Proposer = affectedProposer(client, cat, cur.RejectionWindow, log)
	return cur
}

// comparesByCause reports whether the configured backend can compare causes. It decides
// both the curator's gate (wireComparer) and whether the groomer may still close PRs on
// its own (BuildCurateAgent), so the two cannot disagree.
func comparesByCause(cfg *config.Config) bool {
	switch cfg.Forge.DedupBackend {
	case "model":
		return ModelConfigured(cfg)
	case "jev":
		return cfg.DecisionModelUsable()
	}
	return false
}

// affectedProposer takes a new affected resource for a merged entry: the shared upkeep PR on
// GitHub, a log line on GitLab, which has no upkeep merge request.
func affectedProposer(client forgeClient, cat *catalog.Catalog, window time.Duration, log *slog.Logger) curator.AffectedProposer {
	gh, ok := client.(*github.Client)
	if !ok {
		return logProposer{log}
	}
	u := &github.Upkeep{Client: gh, Window: window}
	if cat != nil {
		u.Entries = cat.Entries
	}
	return u
}

// logProposer records what the GitLab forge does not propose.
type logProposer struct{ log *slog.Logger }

// ProposeAffected logs the entry and the resource.
func (p logProposer) ProposeAffected(_ context.Context, entryPath, ref string) error {
	p.log.Info("new affected resource; not proposed on GitLab", "entry", entryPath, "resource", ref)
	return nil
}

// wireComparer turns on the by-cause path for the backends that compare causes. Without
// what the backend needs, Comparer stays nil and the bm25 gate runs. The warning is the
// load-bearing part of that fallback: an operator who asked for a comparison must see
// that the gate degraded rather than wonder why nothing changed.
func wireComparer(cur *curator.Curator, cfg *config.Config, metrics *telemetry.Metrics, log *slog.Logger) {
	if !comparesByCause(cfg) {
		switch cfg.Forge.DedupBackend {
		case "model":
			log.Warn("forge.dedup_backend is model but no model is configured; falling back to the bm25 gate")
		case "jev":
			log.Warn("forge.dedup_backend is set but no decision model is usable; falling back to the bm25 gate",
				"dedup_backend", cfg.Forge.DedupBackend, "decision_model_enabled", cfg.DecisionModel.Enabled)
		}
		return
	}
	if s := cfg.Forge.DupScore; s != 0 && s != config.DefaultDupScore {
		log.Warn("forge.dup_score is not used when causes are compared; set forge.dedup_backend to bm25 to keep that gate",
			"dup_score", s, "dedup_backend", cfg.Forge.DedupBackend)
	}
	switch cfg.Forge.DedupBackend {
	case "model":
		// The recall reranker's choice of tier.
		model := BuildVerifyModel(cfg)
		if model == nil {
			model = BuildModel(cfg, os.Getenv(cfg.Model.APIKeyEnv))
		}
		cur.Comparer = samecause.LLM{Model: model, Metrics: metrics, Log: log}
	case "jev":
		cur.Comparer = samecause.Decision{Decider: BuildDecider(cfg), Metrics: metrics}
	}
	cur.DedupSkipAbove = cfg.Forge.DedupSkipAbove
	cur.DedupAnnotateAbove = cfg.Forge.DedupAnnotateAbove
}

// gateAttrs describes the duplicate gate that actually runs, for the start-up line. The other
// gate's settings stay out: a dup_score there reads as the threshold in force.
func gateAttrs(cur *curator.Curator, cfg *config.Config) []any {
	if cur.Comparer == nil {
		return []any{"dedup_backend", "bm25", "dup_score", cur.DupScore}
	}
	return []any{"dedup_backend", cfg.Forge.DedupBackend,
		"dedup_skip_above", cur.DedupSkipAbove, "dedup_annotate_above", cur.DedupAnnotateAbove}
}

// forgeProviderName returns the effective forge provider name for logging
// ("github" when Provider is left at its empty default).
func forgeProviderName(cfg *config.Config) string {
	return cmp.Or(cfg.Forge.Provider, "github")
}

// BuildReinvestigator returns a poller that re-runs KB issues labelled
// "reinvestigate" and posts the fresh findings back, or nil when the forge isn't
// configured. RunLore polls the forge (outbound) — it has no inbound webhooks.
func BuildReinvestigator(cfg *config.Config, deps *Deps, metrics *telemetry.Metrics, log *slog.Logger) *investigate.Reinvestigator {
	client := buildForge(cfg, log)
	if client == nil {
		return nil
	}
	if deps == nil {
		// No model: there is nothing to re-investigate WITH. Previously this built a
		// second model/catalog anyway and produced an investigator that could not run.
		log.Info("reinvestigate poller disabled: no model configured")
		return nil
	}
	run := reinvestigateRun(cfg, deps, metrics, log, cfg.Investigation.MaxSteps)
	return &investigate.Reinvestigator{Forge: client, Run: run, Log: log}
}

// reinvestigateRun returns the closure that runs one full paid re-investigation with the
// investigator's own model, tools, recall and catalog, capped at maxSteps: the reinvestigate
// poller passes investigation.max_steps, the factory verifier its shorter factory.verify.max_steps.
func reinvestigateRun(cfg *config.Config, deps *Deps, metrics *telemetry.Metrics, log *slog.Logger, maxSteps int) func(context.Context, investigate.Request) (providers.Investigation, error) {
	// The SAME model, tools, recall and catalog the investigator uses — not a second
	// copy. See Deps: a second catalog means a second git-sync goroutine on the same
	// directory, and an index that disagrees with the investigator's.
	model, tools, recall := deps.Model, deps.Tools, deps.Recall
	// A re-investigation is a full paid loop, so it gets the same rate cards and the
	// same ceilings as the serve path — without Pricing the cost ceiling below would
	// be handed through and then be structurally unable to fire.
	loopPricing, verifyPricing := investigationPricing(cfg)
	return func(ctx context.Context, req investigate.Request) (providers.Investigation, error) {
		var res providers.Investigation
		var got bool
		// No TriggerHistory here: this run exists to reach a verdict INDEPENDENTLY of the
		// one on record, and seeding it with the standing answer would work against that.
		// The omission is belt-and-braces rather than the guard itself — a reinvestigate
		// poll carries no TriggerKey (see Reinvestigator.pollOnce), so there is nothing to
		// look up either way. The guard that actually holds for every construction site is
		// investigate.replayableStandingAnswer, which withholds a contested answer from
		// the prompt.
		li := &investigate.LoopInvestigator{
			Model: model, Tools: tools, Recall: recall, Verify: true, Log: log,
			RulesConfidence:           cfg.Investigation.Confidence == config.ConfidenceRules,
			Metrics:                   metrics,
			ModelProvider:             cfg.Model.Provider,
			Pricing:                   loopPricing,
			Verifier:                  investigate.VerifyOn(BuildVerifyModel(cfg), verifyPricing),
			MaxSteps:                  maxSteps,
			MaxToolOutputBytes:        cfg.Investigation.MaxToolOutputBytes,
			MaxTokensPerInvestigation: cfg.Investigation.MaxTokensPerInvestigation,
			MaxCostPerInvestigation:   cfg.Investigation.MaxCostPerInvestigation,
			Timeout:                   cfg.Investigation.Timeout.Std(),
			ToolTimeout:               effectiveToolTimeout(cfg),
			KBMatchScore:              kbMatchScore(recall),      // visibility bar tracks the configured recall floor
			HostStyles:                provenanceHostStyles(cfg), // server-derived Git provenance permalinks
			Scopes:                    deps.Scopes,               // per-cluster tools, culprit checker, and discovery kind scoper
			OnComplete:                func(inv providers.Investigation) { res, got = inv, true },
		}
		if err := li.Investigate(ctx, req); err != nil {
			return providers.Investigation{}, err
		}
		if !got {
			return providers.Investigation{}, fmt.Errorf("re-investigation was inconclusive")
		}
		return res, nil
	}
}
