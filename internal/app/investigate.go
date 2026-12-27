// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/factory"
	"github.com/Smana/runlore/internal/httpx"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/logs"
	"github.com/Smana/runlore/internal/logs/elasticsearch"
	"github.com/Smana/runlore/internal/logs/loki"
	"github.com/Smana/runlore/internal/logs/victorialogs"
	"github.com/Smana/runlore/internal/mcp"
	"github.com/Smana/runlore/internal/metrics/prometheus"
	"github.com/Smana/runlore/internal/network/awsvpc"
	"github.com/Smana/runlore/internal/network/gcpfirewall"
	"github.com/Smana/runlore/internal/network/hubble"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	awscloud "github.com/Smana/runlore/internal/providers/cloud/aws"
	gcpcloud "github.com/Smana/runlore/internal/providers/cloud/gcp"
	"github.com/Smana/runlore/internal/providers/cluster"
	"github.com/Smana/runlore/internal/redact"
	"github.com/Smana/runlore/internal/sourcerepo"
	"github.com/Smana/runlore/internal/telemetry"
	"github.com/Smana/runlore/internal/thread"
	"github.com/Smana/runlore/internal/whatchanged"
)

// BuildModelAndTools assembles the model, investigation tools, and the instant-recall
// short-circuit from config + the GitOps provider. Shared by serve and investigate.
func BuildModelAndTools(ctx context.Context, cfg *config.Config, gp providers.GitOpsProvider, metrics *telemetry.Metrics, log *slog.Logger) (providers.ModelProvider, []investigate.Tool, *investigate.Recall, *catalog.Catalog) {
	kubeContext := kubeContextFrom(ctx)
	apiKey := ""
	if cfg.Model.APIKeyEnv != "" {
		apiKey = os.Getenv(cfg.Model.APIKeyEnv)
	}
	model := BuildModel(cfg, apiKey)
	// Catalog sync reads the KB repo, so it follows forge.provider — not the
	// GitHub-App-only source the curate/sweep paths talk to the API with.
	forgeTok := BuildCloneTokenSource(cfg, log)
	var tools []investigate.Tool
	if gp != nil {
		tools = append(tools, investigate.WhatChangedTool{GitOps: gp})
		// Deep read-only GitOps introspection (status/events + dependency tree), when
		// the GitOps provider supports it (both Flux and Argo CD do).
		//
		// Engine is passed so each tool advertises ONLY the kinds that engine can own.
		// Same reasoning as clusterTools gating controller_logs on Flux: a kind the engine
		// cannot own is answerable only with a MISLEADING negative, and a model reads
		// "HelmRelease not found" on an Argo CD cluster as "the workload is not deployed"
		// rather than "that question has no possible answer here". See
		// investigate.GitOpsKinds for the live case this comes from.
		//
		// It comes from the PROVIDER, not the config — see WiredGitopsEngine.
		if insp, ok := gp.(providers.GitOpsInspector); ok {
			engine := WiredGitopsEngine(gp, cfg)
			tools = append(tools,
				investigate.GitOpsStatusTool{Inspector: insp, Engine: engine},
				investigate.GitOpsTreeTool{Inspector: insp, Engine: engine},
			)
		}
	}
	var recall *investigate.Recall
	cat := BuildCatalog(ctx, cfg, forgeTok, metrics, log)
	if cat != nil {
		tools = append(tools, investigate.KBSearchTool{Catalog: cat})
		if cfg.Catalog.InstantRecall.Enabled {
			recall = &investigate.Recall{
				Catalog:              cat,
				MinScore:             cfg.Catalog.InstantRecall.MinScore,
				MarginGap:            cfg.Catalog.InstantRecall.MarginGap,
				SoloFloor:            cfg.Catalog.InstantRecall.SoloFloor,
				RequireWorkloadMatch: cfg.Catalog.InstantRecall.RequireWorkloadMatch,
				OutcomePrior:         cfg.Catalog.InstantRecall.OutcomePrior,
				OutcomeFloor:         cfg.Catalog.InstantRecall.OutcomeFloor,
				StaleAfter:           cfg.Catalog.InstantRecall.StaleAfter.Std(),
			}
			log.Info("instant recall enabled",
				"min_score", cfg.Catalog.InstantRecall.MinScore,
				"margin_gap", cfg.Catalog.InstantRecall.MarginGap, "solo_floor", cfg.Catalog.InstantRecall.SoloFloor,
				"outcome_prior", cfg.Catalog.InstantRecall.OutcomePrior, "outcome_floor", cfg.Catalog.InstantRecall.OutcomeFloor,
				"stale_after", cfg.Catalog.InstantRecall.StaleAfter.Std())
			// LLM reranker (ON by default): replace the corpus-dependent BM25-magnitude fire gate
			// with a CALIBRATED match-confidence gate. Route the one cheap call to the
			// verify tier (cheaper/faster) when configured, else the main model — mirroring
			// how verifyFindings picks its model. Metrics/Log are set here so the reranker
			// is fully wired from the shared builder (serve + investigate).
			if cfg.Catalog.InstantRecall.RerankEnabled() {
				rerankModel := model
				verifyTier := BuildVerifyModel(cfg)
				if verifyTier != nil {
					rerankModel = verifyTier
				}
				recall.Rerank = &investigate.Reranker{
					Model:     rerankModel,
					Threshold: cfg.Catalog.InstantRecall.RerankThreshold,
					K:         cfg.Catalog.InstantRecall.RerankK,
					MinScore:  cfg.Catalog.InstantRecall.RerankMinScore,
					Metrics:   metrics,
					Log:       log,
				}
				// Decision-model backend, when one is configured and switched on. The
				// warning is the load-bearing part of the fallback: an operator who
				// flipped enabled off during an incident must see that the consumer
				// still pointing here degraded, rather than wonder why nothing changed.
				backend := cfg.Catalog.InstantRecall.RerankBackend
				if backend != "llm" {
					if dec := BuildDecider(cfg); dec != nil {
						recall.Rerank.Decider = dec
						recall.Rerank.Backend = backend
						recall.Rerank.ThresholdJev = cfg.Catalog.InstantRecall.RerankThresholdJev
					} else {
						log.Warn("rerank_backend is set but no decision model is usable; falling back to the llm backend",
							"rerank_backend", backend, "decision_model_enabled", cfg.DecisionModel.Enabled)
					}
				}
				log.Info("instant-recall reranker enabled (calibrated-confidence gate replaces the BM25 solo_floor)",
					"threshold", cfg.Catalog.InstantRecall.RerankThreshold,
					"k", cfg.Catalog.InstantRecall.RerankK,
					"min_score", cfg.Catalog.InstantRecall.RerankMinScore,
					"verify_tier_model", verifyTier != nil)
			}
			// Hybrid (cosine-gated) recall — opt-in, and only effective once the catalog
			// actually built vectors (an embedder was configured + embedding succeeded).
			// The cosine gates are resolved by config.ApplyDefaults (0.80 / 0.05) rather
			// than coalesced here, so the effective thresholds are readable from the
			// config instead of existing only on this construction path.
			if cfg.Catalog.InstantRecall.Hybrid {
				recall.Hybrid = cat
				recall.HybridMinScore = cfg.Catalog.InstantRecall.HybridMinScore
				recall.HybridMarginGap = cfg.Catalog.InstantRecall.HybridMarginGap
				log.Info("hybrid recall enabled (EXPERIMENTAL — tune cosine thresholds via the instant-recall eval)",
					"hybrid_min_score", recall.HybridMinScore, "hybrid_margin_gap", recall.HybridMarginGap,
					"vectors_ready", cat.HasVectors())
			}
		}
	}
	if cfg.Metrics.URL != "" {
		warnIfBackendUnreachable(ctx, log, "metrics", cfg.Metrics.URL)
		m := prometheus.NewWithAuth(cfg.Metrics.URL, cfg.Metrics.TokenEnv, cfg.Metrics.Headers)
		// Backend flavor (P4): a config override wins; otherwise probe buildinfo once at
		// startup. VictoriaMetrics unlocks description-only MetricsQL guidance on the
		// query tools. Detection fails safe to FlavorUnknown (generic Prometheus, no
		// MetricsQL claims) if the probe can't identify the backend.
		flavor := prometheus.Flavor(cfg.Metrics.Flavor)
		if flavor != prometheus.FlavorUnknown {
			m.WithFlavor(flavor)
		} else {
			flavor = m.DetectFlavor(ctx)
		}
		vm := flavor == prometheus.FlavorVictoriaMetrics
		log.Info("metrics backend flavor", "flavor", string(m.Flavor()), "metricsql", vm)
		tools = append(tools,
			investigate.QueryMetricsTool{Metrics: m, MetricsQL: vm},
			investigate.QueryMetricsRangeTool{Metrics: m, MetricsQL: vm},
			// discover_metrics turns a "no series matched" into a recoverable step by
			// listing the metric names / label values that actually exist for a selector.
			investigate.DiscoverMetricsTool{Metrics: m},
			// alert_rule reads the firing rule's own expression, so a threshold alert is
			// judged against the series it actually thresholds (_maximum vs _average) rather
			// than a plausible neighbour. It degrades to "unavailable" when the backend
			// serves no /api/v1/rules, so it is safe to always register with the metrics
			// backend.
			// Telemetry counts its DEGRADED outcomes: they are strings, so the loop books
			// them as tool_calls_total{result="ok"} and a backend with no rules endpoint
			// otherwise looks identical to a working one.
			investigate.AlertRuleTool{Metrics: m, Telemetry: metrics},
		)
	}
	if cfg.Logs.URL != "" {
		warnIfBackendUnreachable(ctx, log, "logs", cfg.Logs.URL)
		// Backend provider (M1): a config pin wins; otherwise probe once at startup,
		// mirroring the metrics flavor detection above. Detection fails safe to
		// VictoriaLogs — the provider RunLore shipped with — so an existing deployment
		// (or an unreachable backend at startup) sees no behaviour change.
		provider := cfg.Logs.Provider
		if provider == "" {
			provider = logs.Detect(ctx, cfg.Logs.URL, cfg.Logs.TokenEnv, cfg.Logs.Headers)
		}
		// Resolve the OPTIONAL collector field convention once, per provider; an unset
		// config yields the provider's shipped defaults, so this is a no-op unless
		// logs.fields is set.
		lf := cfg.Logs.Fields.ResolvedFor(provider)
		var lg providers.LogsProvider
		limit := cfg.Investigation.LogNamespaces // nil ⇒ no limit; the clients enforce it
		dialect := investigate.DialectLogsQL
		switch provider {
		case config.LogsProviderLoki:
			lg = loki.NewWithAuth(cfg.Logs.URL, cfg.Logs.TokenEnv, cfg.Logs.Headers).WithLevelField(lf.LevelField).
				WithNamespaceLimit(lf.NamespaceField, limit)
			dialect = investigate.DialectLogQL
		case config.LogsProviderElasticsearch, config.LogsProviderOpenSearch:
			lg = elasticsearch.NewWithAuth(cfg.Logs.URL, cfg.Logs.Index, cfg.Logs.TokenEnv, cfg.Logs.Headers).
				WithLevelField(lf.LevelField).WithTimestampField(lf.TimestampField).WithMessageField(lf.MessageField).
				WithNamespaceLimit(lf.NamespaceField, limit)
			dialect = investigate.DialectElastic
		default: // victorialogs — the shipped default
			lg = victorialogs.NewWithAuth(cfg.Logs.URL, cfg.Logs.TokenEnv, cfg.Logs.Headers).WithLevelField(lf.LevelField).
				WithNamespaceLimit(lf.NamespaceField, limit)
		}
		log.Info("logs backend provider", "provider", provider, "pinned", cfg.Logs.Provider != "")
		flds := investigate.LogFields{
			ContainerField: lf.ContainerField,
			NamespaceField: lf.NamespaceField,
			PodField:       lf.PodField,
			LevelField:     lf.LevelField,
			UnpackPipe:     lf.UnpackPipe,
			Dialect:        dialect,
		}
		tools = append(tools,
			investigate.QueryLogsTool{Logs: lg, Fields: flds, Namespaces: limit},
			// logs_error_summary and discover_log_fields degrade gracefully when the
			// backend lacks the analytics/field capability (both VictoriaLogs and Loki
			// implement them), so they are safe to always register.
			investigate.LogsErrorSummaryTool{Logs: lg, Fields: flds, Namespaces: limit},
			investigate.DiscoverLogFieldsTool{Logs: lg, Fields: flds, Namespaces: limit},
		)
	}
	// Network-flow data source (the network_drops tool). Pluggable and CNI-agnostic:
	// no provider is enabled by default. The selected provider must match the cluster's
	// environment (Cilium Hubble, AWS VPC Flow Logs, or GCP Firewall Logs).
	switch cfg.Network.Provider {
	case config.NetworkHubble:
		if cfg.Network.Hubble.URL != "" {
			tools = append(tools, investigate.NetworkDropsTool{Network: hubble.New(cfg.Network.Hubble.URL, cfg.Network.Hubble.TLS)})
			log.Info("network provider enabled", "provider", config.NetworkHubble, "url", cfg.Network.Hubble.URL, "tls", cfg.Network.Hubble.TLS)
			if cfg.Network.URL != "" {
				log.Warn("config.network.url is deprecated; set config.network.provider=hubble and config.network.hubble.url")
			}
		}
	case config.NetworkAWSVPCFlowLogs:
		// Resolve the optional custom field-index map: nil → v2 default layout.
		var flowFieldIndex map[string]int
		if cfg.Network.AWS.FlowFormat == "custom" && len(cfg.Network.AWS.FlowFields) > 0 {
			flowFieldIndex = cfg.Network.AWS.FlowFields
		}
		if nw, err := awsvpc.New(ctx, cfg.Network.AWS.Region, cfg.Network.AWS.LogGroup, flowFieldIndex); err != nil {
			log.Warn("aws-vpc-flow-logs network provider unavailable; network_drops disabled", "err", err)
		} else {
			tools = append(tools, investigate.NetworkDropsTool{Network: nw})
			log.Info("network provider enabled", "provider", config.NetworkAWSVPCFlowLogs, "log_group", cfg.Network.AWS.LogGroup, "flow_format", cfg.Network.AWS.FlowFormat)
		}
	case config.NetworkGCPFirewallLogs:
		if nw, err := gcpfirewall.New(ctx, cfg.Network.GCP.Project); err != nil {
			log.Warn("gcp-firewall-logs network provider unavailable; network_drops disabled", "err", err)
		} else {
			tools = append(tools, investigate.NetworkDropsTool{Network: nw})
			log.Info("network provider enabled", "provider", config.NetworkGCPFirewallLogs, "project", cfg.Network.GCP.Project)
		}
	case "":
		// network signal disabled (default)
	default:
		log.Warn("unknown network provider; network_drops disabled", "provider", cfg.Network.Provider)
	}
	// Read-only cluster access (Flux controller logs + pod status + events), when a
	// cluster is reachable. The same reader backs all three tools — and, when present,
	// the fused incident_timeline below (as its KubeReader/EventWindower source).
	var kubeReader providers.KubeReader
	// Kept as the concrete type as well: the GCP cloud identity fallback needs a node
	// read, which is not part of the providers.KubeReader interface (and should not be —
	// no tool consumes it).
	var clusterReader *cluster.Reader
	if cs := KubeClientsetForContext(kubeContext, log); cs != nil {
		cr := cluster.New(cs)
		kubeReader = cr
		clusterReader = cr
		tools = append(tools, clusterTools(cr, cfg)...)
		// Recall answers for a resource an entry's cause only affects once the blamed
		// one shows the fault. Set from the concrete reader, so a typed nil never
		// reaches the interface; without a cluster such alerts are investigated.
		if recall != nil {
			recall.Culprit = investigate.KubeCulprit{Kube: cr}
		}
	}
	// resource_spec: read an arbitrary object's .spec/.status. Registered separately from
	// clusterTools because it needs a DYNAMIC client plus discovery (the typed clientset
	// cannot read a CRD), and it is absent rather than broken when either is unavailable —
	// a tool that cannot answer must not exist, per the same reasoning that gates
	// controller_logs on the engine.
	// list_resources rides the SAME reader: enumerating a kind needs exactly the dynamic
	// client and discovery that resource_spec needs, and pairing them is deliberate —
	// registering the by-name reader without the lister is what forces a model to guess
	// names, which it does badly and expensively (32 wasted calls in one real
	// investigation, and a card that could not name the policy it had proven was denying
	// traffic).
	if sr := BuildResourceSpecReaderForContext(kubeContext, log); sr != nil {
		tools = append(tools, investigate.ResourceSpecTool{Reader: sr}, investigate.ResourceListTool{Lister: sr})
	}
	// Cloud context: the control-plane "what changed" and node-health lenses. Opt-in.
	cloudProvider := wireCloudProvider(ctx, cfg, &tools, log, clusterReader)
	// source_diff (source-repo whitelist): read the code change behind an image
	// or module version bump. Registered only when the operator listed repos.
	tools = appendSourceDiffTool(cfg, tools, log)
	// incident_timeline (P1) fuses the timestamped facts from the providers above into
	// ONE chronologically-sorted view. Register it only when at least one contributing
	// source is wired (GitOps changes, cloud control-plane changes, or kube events) —
	// with none, the tool would have nothing to correlate. It fans out to whichever of
	// its (optional) sources are present and skips the rest gracefully.
	if gp != nil || cloudProvider != nil || kubeReader != nil {
		tools = append(tools, investigate.IncidentTimelineTool{GitOps: gp, Kube: kubeReader, Cloud: cloudProvider})
		log.Info("incident_timeline enabled", "gitops", gp != nil, "cloud", cloudProvider != nil, "kube", kubeReader != nil)
	}
	// workload_ownership (G4) walks a failing pod's ownerReferences to its top
	// controller and names the owning GitOps object from its tracking labels, then
	// surfaces live-vs-GitOps drift (the "someone kubectl-edited it" cause what_changed
	// can't see). It needs BOTH an OwnerWalker (the cluster reader supports it) AND a
	// GitOpsInspector for the authoritative engine drift verdict — the inspector is
	// optional (nil ⇒ the tool degrades to the last-applied fallback), but the walker is
	// required, so registration is gated on the walker being present.
	if ow, ok := kubeReader.(providers.OwnerWalker); ok {
		var insp providers.GitOpsInspector
		if gp != nil {
			insp, _ = gp.(providers.GitOpsInspector)
		}
		tools = append(tools, investigate.WorkloadOwnershipTool{Kube: ow, Inspector: insp})
		log.Info("workload_ownership enabled", "inspector", insp != nil)
	}
	tools = appendMCPTools(ctx, cfg, log, tools)
	return model, tools, recall, cat
}

// clusterReader is the read-only cluster capability backing the cluster tools: it is
// both a LogReader (controller_logs, pod_logs) and a KubeReader (pod_status,
// kube_events). *cluster.Reader satisfies it; narrowing to an interface lets the
// engine-gating be unit-tested with a fake and no live cluster.
type clusterReader interface {
	providers.LogReader
	providers.KubeReader
}

// clusterTools assembles the read-only cluster tools (controller_logs + pod_logs +
// pod_status + kube_events) from a cluster reader. controller_logs enumerates the Flux
// controllers in flux-system, so it is a dead/misleading tool on an ArgoCD deployment:
// it is registered ONLY when the configured GitOps engine is Flux (the default). Making
// registration a function of the known engine capability keeps the gate in one testable
// place. See GitopsEngine.
func clusterTools(reader clusterReader, cfg *config.Config) []investigate.Tool {
	var tools []investigate.Tool
	if GitopsEngine(cfg) == "flux" {
		tools = append(tools, investigate.ControllerLogsTool{Logs: reader})
	}
	tools = append(tools,
		// pod_logs streams raw pod logs (secrets/PII) to the LLM, so it is
		// constrained at the app layer to the incident namespace plus this
		// operator allowlist. The per-incident namespace is set by the loop.
		investigate.PodLogsTool{Logs: reader, AllowedNamespaces: cfg.Investigation.PodLogNamespaces},
		investigate.PodStatusTool{Kube: reader},
		investigate.KubeEventsTool{Kube: reader},
	)
	return tools
}

// appendSourceDiffTool registers source_diff when the operator listed
// source_repos.allow patterns. The allowlist is the security boundary (the
// model can only reach listed repos); auth reuses the forge GitHub App token
// exactly like what_changed; mirrors live under a "source" subdir of the
// gitops mirror root so source-repo and GitOps mirrors never contend.
func appendSourceDiffTool(cfg *config.Config, tools []investigate.Tool, log *slog.Logger) []investigate.Tool {
	if len(cfg.SourceRepos.Allow) == 0 {
		return tools
	}
	allow, err := sourcerepo.New(cfg.SourceRepos.Allow)
	if err != nil {
		// Config.Validate() already rejects bad patterns at load; this guard
		// only protects callers that skipped validation. Loud, not fatal.
		log.Warn("source_repos: invalid allowlist; source_diff disabled", "err", err)
		return tools
	}
	// Confine the forge credential to the forge's own git host: source_diff clone
	// URLs are model-chosen across the whole allowlist, so without this the token
	// would be transmitted to any other allowlisted host (e.g. a gitlab.com repo
	// on a GitHub forge). Off-host repos clone anonymously. The credential and the
	// host it is confined to come from the same provider switch that what_changed
	// uses, so a GitLab forge confines a GitLab token to the GitLab host rather
	// than pinning it to github.com — a mismatch there withholds silently.
	sd := &whatchanged.Differ{
		TokenSource:   BuildCloneTokenSource(cfg, log),
		TokenHost:     forgeGitHost(cfg),
		TokenOverHTTP: forgeIsPlainHTTP(cfg),
	}
	if cfg.GitOps.Mirror.IsEnabled() {
		base := cfg.GitOps.Mirror.Dir
		if base == "" {
			base = filepath.Join(os.TempDir(), "runlore-mirrors")
		}
		if mc, merr := whatchanged.NewMirrorCache(filepath.Join(base, "source"), cfg.GitOps.Mirror.Max); merr != nil {
			log.Warn("source_repos: mirror cache unavailable; falling back to clone-per-call", "err", merr)
		} else {
			sd.Mirrors = mc
		}
	}
	log.Info("source_diff enabled", "allow", cfg.SourceRepos.Allow, "token_host", sd.TokenHost)
	return append(tools, investigate.SourceDiffTool{Source: sd, Allow: allow})
}

// githubGitHost derives the git host the GitHub App token is valid for from the
// configured GitHub API URL. Default/empty ⇒ github.com. A GitHub Enterprise
// API URL (https://ghe.example.com/api/v3) shares its host with the git remote,
// so the host is returned as-is; the public api.github.com maps to github.com.
//
// The fold goes through asciiLowerHost because this result reaches TokenHost via
// forgeGitHost: a non-ASCII API host must not be folded into an ASCII name it is
// not. See asciiLowerHost.
func githubGitHost(apiURL string) string {
	if apiURL == "" {
		return "github.com"
	}
	u, err := url.Parse(apiURL)
	if err != nil || u.Hostname() == "" {
		return "github.com"
	}
	if h := asciiLowerHost(u.Hostname()); h != "api.github.com" {
		return h
	}
	return "github.com"
}

// appendMCPTools discovers tools from each configured MCP server and appends them
// (namespaced, read-only) to the loop's tool set. A server that fails initialize/list is
// logged and skipped — RunLore continues with the built-in tools. A namespaced name that
// collides with an already-registered tool is skipped (built-ins win).
func appendMCPTools(ctx context.Context, cfg *config.Config, log *slog.Logger, tools []investigate.Tool) []investigate.Tool {
	if len(cfg.MCP.Servers) == 0 {
		return tools
	}
	have := map[string]bool{}
	for _, t := range tools {
		have[t.Name()] = true
	}
	for _, s := range cfg.MCP.Servers {
		apiKey := ""
		if s.TokenEnv != "" {
			apiKey = os.Getenv(s.TokenEnv)
		}
		c := mcp.NewClient(s.Name, s.URL, apiKey, s.Headers, log)
		if err := c.Initialize(ctx); err != nil {
			log.Warn("mcp: skipping server (initialize failed)", "server", s.Name, "err", err)
			continue
		}
		remote, err := c.ListTools(ctx)
		if err != nil {
			log.Warn("mcp: skipping server (tools/list failed)", "server", s.Name, "err", err)
			continue
		}
		allowed := map[string]bool{}
		for _, tn := range s.Tools {
			allowed[tn] = true
		}
		advertised := map[string]bool{}
		var skipped []string
		added := 0
		for _, rt := range remote {
			advertised[rt.Name] = true
			if len(allowed) > 0 && !allowed[rt.Name] {
				skipped = append(skipped, rt.Name)
				continue
			}
			tl := mcp.NewTool(c, rt)
			if have[tl.Name()] {
				log.Warn("mcp: skipping tool (name collision)", "server", s.Name, "tool", tl.Name())
				continue
			}
			have[tl.Name()] = true
			tools = append(tools, tl)
			added++
		}
		if len(skipped) > 0 {
			log.Info("mcp: tools excluded by allowlist", "server", s.Name, "skipped", skipped)
		}
		for tn := range allowed {
			if !advertised[tn] {
				log.Warn("mcp: allowlisted tool not advertised by server (typo?)", "server", s.Name, "tool", tn)
			}
		}
		log.Info("mcp: registered server tools", "server", s.Name, "tools", added)
	}
	return tools
}

// toPricing converts the optional config pricing to the loop's Pricing carrier
// (nil ⇒ nil, i.e. unpriced — token totals are reported without a cost).
func toPricing(p *config.Pricing) *investigate.Pricing {
	if p == nil {
		return nil
	}
	return &investigate.Pricing{
		InputUSDPerMTok:       p.InputUSDPerMTok,
		OutputUSDPerMTok:      p.OutputUSDPerMTok,
		CachedInputUSDPerMTok: p.CachedInputUSDPerMTok,
	}
}

// investigationPricing returns the two rate cards every LoopInvestigator needs: the
// main model's, and the verify pass's — which inherits the main one WHOLE when the
// override sets none, so a cheaper verify model is costed at its own rates and an
// unset one is not accidentally costed at zero.
//
// Shared by all four construction sites rather than repeated at each: pricing is no
// longer only a reporting detail (a wrong or missing rate card used to mean a missing
// dollar figure on a notification; it now means a cost ceiling that cannot fire), so
// the derivation must be identical everywhere it is built.
func investigationPricing(cfg *config.Config) (loop, verify *investigate.Pricing) {
	loop = toPricing(cfg.Model.Pricing)
	verify = loop
	if v := cfg.Model.Verify; v != nil && v.Pricing != nil {
		verify = toPricing(v.Pricing)
	}
	return loop, verify
}

// kbMatchScore returns the BM25 bar the kb-match visibility signal
// (Investigation.MatchedKnowledge — the "📚 Matches known runbook" block) uses to decide
// a full investigation's kb_search hit is a clear known-runbook match worth surfacing.
// kb_search runs in the SAME corpus/query-dependent BM25 score regime as instant recall,
// so we borrow the operator's CONFIGURED recall SoloFloor (recall's most conservative
// single-hit bar) instead of a hardcoded constant: a cluster that tunes solo_floor DOWN
// for its sub-1.0 label-derived alert-query scores then gets a correspondingly low
// visibility bar, rather than the signal silently never firing (live-found). A nil recall
// (instant recall disabled) ⇒ 0, so the loop's tracker falls back to its historical 4.0
// default (investigate.kbClearMatchScoreDefault) and behaviour is unchanged.
func kbMatchScore(recall *investigate.Recall) float64 {
	if recall == nil {
		return 0
	}
	return recall.SoloFloor
}

// defaultToolTimeout bounds a single tool call when investigation.tool_timeout is
// unset (0). It keeps a hung/slow provider (a stuck git clone, an unresponsive
// metrics/logs endpoint) from consuming the whole per-investigation budget while
// still allowing legitimately slow queries (log scans, range PromQL) to finish.
const defaultToolTimeout = 60 * time.Second

// wireRecall attaches the runtime dependencies BuildModelAndTools cannot supply,
// for every path that builds a Recall.
//
// It exists because there is more than one such path — the investigator and the
// reinvestigator — and each used to wire these by hand. They diverged: the
// reinvestigate path set Metrics and Log but left Outcome nil, and Recall
// documents `nil ⇒ no outcome decay`. So a KB entry whose recorded outcomes
// should have suppressed it stayed suppressed for a normal investigation and
// could still fire instant recall on a re-investigation — the same
// confidently-wrong-answer failure the outcome gate exists to prevent.
//
// One function, so a field added here reaches every path by construction.
// TestWireRecallIsTheOnlyPlaceRecallDepsAreSet keeps it that way.
func wireRecall(r *investigate.Recall, metrics *telemetry.Metrics, ledger *outcome.Ledger, log *slog.Logger) {
	if r == nil {
		return
	}
	r.Metrics = metrics
	r.Log = log
	// *outcome.Ledger satisfies OutcomeStats; a nil ledger disables decay, which is
	// correct when the operator disabled the ledger and wrong when we simply forgot.
	if ledger != nil {
		r.Outcome = ledger
	}
}

// Deps are the investigation dependencies that must be built ONCE per process and
// shared by every consumer.
//
// The catalog is why this type exists. When catalog.git is configured, building one
// starts a background Syncer goroutine that git-clones and pulls into
// catalog.dir — and on a failed clone it os.RemoveAll's that directory. serve used
// to build the catalog twice (once for the investigator, once for the
// reinvestigator), so two syncers ran concurrently against the SAME path, either
// able to delete the checkout from under the other mid-pull. Live pods showed both:
// two "catalog git-sync enabled" lines and two "catalog synced" 4ms apart.
//
// It also meant the reinvestigator searched a DIFFERENT index than the
// investigator, so a freshly curated entry was visible to one and not the other.
type Deps struct {
	Model   providers.ModelProvider
	Tools   []investigate.Tool
	Recall  *investigate.Recall // nil when instant recall is disabled
	Catalog *catalog.Catalog    // nil when no catalog is configured
}

// BuildDeps assembles the shared dependencies, or nil when no model is configured
// (in which case there is nothing to investigate WITH, and callers fall back to
// their read-only paths). Call it once; pass the result everywhere.
func BuildDeps(ctx context.Context, cfg *config.Config, gp providers.GitOpsProvider, metrics *telemetry.Metrics, ledger *outcome.Ledger, log *slog.Logger) *Deps {
	if !ModelConfigured(cfg) {
		warnDatasourcesWithoutModel(cfg, log)
		return nil
	}
	model, tools, recall, cat := BuildModelAndTools(ctx, cfg, gp, metrics, log)
	wireRecall(recall, metrics, ledger, log)
	return &Deps{Model: model, Tools: tools, Recall: recall, Catalog: cat}
}

// warnDatasourcesWithoutModel warns when a datasource is configured but no model is, so
// nothing that datasource feeds is ever registered.
//
// BuildDeps returns nil the moment ModelConfigured is false, and EVERY investigation
// tool is wired inside BuildModelAndTools, below that line. The result was total
// silence: a first install with `cloud: {provider: gcp}` and no model logged nothing
// whatsoever about GCP — no resolved-identity line, no preflight verdict, not even
// "cloud tools disabled" — and the operator reasonably read that as the cloud block
// being ignored (#562). Every other outcome for that block, including outright failure,
// says something; only the one that is nobody's fault says nothing.
//
// Scoped to keys an operator sets DELIBERATELY and then waits for a startup line from.
// The broader "tell me which tools are unconfigured" signal is #467; this is its inverse
// — configured, and inert for a reason nothing states.
func warnDatasourcesWithoutModel(cfg *config.Config, log *slog.Logger) {
	var configured []string
	if cfg.Cloud.Provider != "" {
		configured = append(configured, "cloud.provider="+cfg.Cloud.Provider)
	}
	if len(configured) == 0 {
		return
	}
	log.Warn("datasource configured but no model is: none of its tools are registered, because "+
		"every investigation tool is wired behind a configured model. Set model.provider "+
		"(anthropic/gemini/mistral) or model.base_url to enable them.",
		"configured", configured)
}

// recurrenceGateWanted reports whether the suppression gate must exist at all.
//
// Extracted as a named predicate rather than left inline because getting it wrong
// is invisible: recurrence_cooldown defaults to 0, so a deployment that enabled
// ONLY silencing would get a nil gate, and every click would be durably recorded,
// acked as successful, and then ignored. The gate is needed whenever EITHER a
// machine cooldown or a human silence can suppress — see RecurrenceGate.
func recurrenceGateWanted(cfg *config.Config) bool {
	return cfg.Investigation.RecurrenceCooldown.Std() > 0 || cfg.Notify.SilenceEnabled()
}

// warnSilenceWithoutFeedback warns when silencing is on and no transport offers
// a 👍/👎 control.
//
// A 🔕 is documented — and argued to be safe as an UNPRIVILEGED action —
// because its blast radius is bounded four independent ways: the window expires,
// a CRITICAL firing is never silenced, the alert resolving clears it, and a
// standing 👎 re-arms it. That last one is not a property of the silence: it is a
// property of a control the deployment may not have. With feedback_buttons and
// feedback_reactions both off — which is exactly the deployment the Slack page
// recommends, "the 🔕 menu and nothing else" — there is no way to cast a 👎 at
// all. Pair that with a GitOps-sourced trigger, which has no severity and no
// resolve channel, and the expiry is the ONLY remaining bound: a mistaken 24h
// click cannot be lifted by anyone.
//
// That is a legitimate configuration; being silently unaware of it is not. A
// warning rather than a validation error, deliberately: the silence-only
// deployment is documented and supported, and failing startup would break it.
func warnSilenceWithoutFeedback(cfg *config.Config, log *slog.Logger) {
	if !cfg.Notify.SilenceEnabled() || cfg.Notify.FeedbackEnabled() {
		return
	}
	log.Warn("investigation silencing is enabled with no 👍/👎 control on any transport: "+
		"the 👎 escape from a silence does not exist here, so a silence can only be lifted by its expiry, "+
		"a CRITICAL firing, or the alert resolving — and a GitOps-sourced trigger has neither of those last "+
		"two, leaving its expiry as the only bound. Enable notify.slack.feedback_buttons or "+
		"notify.matrix.feedback_reactions to restore it, or lower notify.silence.max_window",
		"max_window", cfg.Notify.Silence.MaxWindow.Std())
}

// InvestigatorOption adjusts BuildInvestigator.
type InvestigatorOption func(*investigatorOptions)

type investigatorOptions struct{ curation *factory.Curation }

// WithFactoryCuration makes c curate in the curator's place: BuildInvestigator sets c.Inner to the
// curator it built, when there is one, and onInvestigationComplete calls c. A nil c changes nothing.
func WithFactoryCuration(c *factory.Curation) InvestigatorOption {
	return func(o *investigatorOptions) { o.curation = c }
}

// BuildInvestigator returns the LLM ReAct investigator when a model is configured,
// otherwise the read-only LogInvestigator. It also returns the catalog (nil when
// no model is configured or no catalog is wired) and the notifier it builds
// internally (nil on the log-only path), so a caller that needs a handle on the
// replier — e.g. to wire thread capture — does not have to build a second one.
func BuildInvestigator(ctx context.Context, cfg *config.Config, deps *Deps, approvals *action.Approvals, auto *action.Auto, metrics *telemetry.Metrics, ledger *outcome.Ledger, threads notify.ThreadSink, log *slog.Logger, opts ...InvestigatorOption) (investigate.Investigator, *catalog.Catalog, *notify.Multi, error) {
	var o investigatorOptions
	for _, opt := range opts {
		opt(&o)
	}
	if deps == nil {
		log.Info("no model configured; using log-only investigator")
		return investigate.LogInvestigator{Log: log}, nil, nil, nil
	}
	model, tools, recall, cat := deps.Model, deps.Tools, deps.Recall, deps.Catalog
	log.Info("using LLM investigator", "provider", ModelProvider(cfg), "model", cfg.Model.Model, "tools", len(tools))
	notifier, err := BuildNotifier(cfg, threads, metrics, log)
	if err != nil {
		return nil, nil, nil, err
	}
	log.Info("delivery notifiers", "count", notifier.Len())
	cur := BuildCurator(cfg, cat, metrics, log)
	// Assign via a concrete-nil check so a disabled curator (BuildCurator returns a
	// nil *curator.Curator) stays a nil interface — not a non-nil typed-nil that would
	// pass onInvestigationComplete's `cur != nil` guard and panic on Curate.
	var curOrNil investigationCurator
	if cur != nil {
		// Fingerprint-dedup matches become recovery evidence for contested entries
		// (👎 recovery, N5). A disabled ledger (no outcome.ledger_path) no-ops inside
		// Confirm, so this wiring is unconditional.
		cur.Confirmations = ledger
		// A known cause lengthens the trigger's next quiet time.
		cur.Repeats = ledger
		// A self-healed incident waits for its return. Without a ledger there is no memory,
		// so it is filed at once: a disabled ledger must not be wired as one.
		if ledger.Enabled() {
			cur.Unfiled = ledger
		}
		curOrNil = cur
	}
	if o.curation != nil {
		// The concrete-nil check again: a nil *curator.Curator in Inner would pass Curation's nil check.
		if cur != nil {
			o.curation.Inner = cur
		}
		curOrNil = o.curation
	}
	actions := action.New(cfg.Actions)
	if actions.Enabled() {
		log.Info("action policy enabled", "mode", string(actions.Mode()))
	}
	// The suppression gate: the machine's cooldown, the human's silence, or both.
	// Cooldown may legitimately be 0 here — a silence-only deployment gets a gate
	// whose cooldown ladder never fires but whose silence branch does.
	var recurrence *investigate.RecurrenceGate
	if recurrenceGateWanted(cfg) && ledger.Enabled() {
		d := cfg.Investigation.RecurrenceCooldown.Std()
		recurrence = &investigate.RecurrenceGate{Cooldown: d, Max: cfg.Investigation.RecurrenceCooldownMax.Std()}
		if d > 0 {
			log.Info("recurrence cooldown enabled", "cooldown", d, "max", recurrence.Max)
		}
		if cfg.Notify.SilenceEnabled() {
			log.Info("investigation silencing enabled", "max_window", cfg.Notify.Silence.MaxWindow.Std())
			warnSilenceWithoutFeedback(cfg, log)
		}
	}
	// Per-tool timeout: default to 60s when unset (0) so one hung tool can't eat the
	// whole per-investigation budget; an explicit config value flows through as-is.
	toolTimeout := cfg.Investigation.ToolTimeout.Std()
	if toolTimeout == 0 {
		toolTimeout = defaultToolTimeout
	}
	// Interim progress notifications (opt-in). Wire the loop's callback to any
	// notifier that implements the ProgressNotifier capability (Multi type-asserts
	// per sink); delivery is best-effort — a failing ping is logged and swallowed,
	// never failing the investigation. Left unset (nil, 0) when disabled ⇒ the loop
	// emits nothing and makes zero extra model calls.
	var onProgress func(providers.ProgressUpdate)
	progressEverySteps := 0
	if pu := cfg.Investigation.ProgressUpdates; pu.Enabled {
		progressEverySteps = pu.EverySteps
		onProgress = func(up providers.ProgressUpdate) {
			// A progress ping must never fail an investigation: swallow its errors.
			if err := notifier.DeliverProgress(context.Background(), up); err != nil {
				log.Warn("progress notification failed", "err", err)
			}
		}
		log.Info("interim progress updates enabled", "every_steps", progressEverySteps)
	}
	// Per-investigation cost reporting (optional). The verify override inherits the
	// main pricing when it sets none (whole-struct inherit), so a cheaper verify
	// model is costed correctly.
	mainPricing, verifyPricing := investigationPricing(cfg)
	// A nil *catalog.Catalog must stay a nil INTERFACE here: assigning a typed-nil
	// *catalog.Catalog to prior would make prior != nil true (interface holds a
	// non-nil type descriptor even with a nil pointer), and onInvestigationComplete's
	// guard would then call FindFingerprint on a nil receiver and panic.
	var prior priorEntryFinder
	if cat != nil {
		prior = cat
	}
	return &investigate.LoopInvestigator{
		Model:      model,
		Pricing:    mainPricing,
		Verifier:   investigate.VerifyOn(BuildVerifyModel(cfg), verifyPricing),
		Tools:      tools,
		Log:        log,
		Actions:    actions,
		Recall:     recall,
		Recurrence: recurrence,
		Lines:      notifier,
		// The cluster's own answer for the delivered resource's kind, taken from the
		// resource_spec tool's reader so the process keeps one memoised discovery
		// client. nil when no cluster is reachable, which leaves every workload at
		// ScopeUnknown and every consumer on its prior behaviour.
		KindScope: kindScoperFromTools(tools),
		// Unconditional, unlike the opt-in cooldown above: the seed's known-recurrence
		// block needs a trigger's history whether or not suppression is on. A disabled
		// ledger answers with zero values (as with cur.Confirmations).
		TriggerHistory:            ledger,
		Verify:                    true, // adversarial review of root causes before delivery/curation
		RulesConfidence:           cfg.Investigation.Confidence == config.ConfidenceRules,
		Metrics:                   metrics,
		ModelProvider:             cfg.Model.Provider,
		MaxSteps:                  cfg.Investigation.MaxSteps,
		MaxToolOutputBytes:        cfg.Investigation.MaxToolOutputBytes,
		MaxTokensPerInvestigation: cfg.Investigation.MaxTokensPerInvestigation,
		MaxCostPerInvestigation:   cfg.Investigation.MaxCostPerInvestigation,
		Compaction:                cfg.Investigation.Compaction,
		Timeout:                   cfg.Investigation.Timeout.Std(),
		ToolTimeout:               toolTimeout,
		KBMatchScore:              kbMatchScore(recall), // visibility bar tracks the configured recall floor
		HostStyles:                provenanceHostStyles(cfg),
		OnProgress:                onProgress,
		ProgressEverySteps:        progressEverySteps,
		OnComplete: func(found providers.Investigation) {
			onInvestigationComplete(ctx, found, ledger, prior, curOrNil, notifier, auto, approvals, metrics, log)
		},
	}, cat, notifier, nil
}

// investigationCurator opens a KB issue/PR for an investigation's findings.
// Satisfied by *curator.Curator; abstracted so onInvestigationComplete's ordering
// is unit-testable with a stub that need not talk to a forge.
type investigationCurator interface {
	Curate(ctx context.Context, inv providers.Investigation) (providers.Ref, error)
}

// priorEntryFinder is the catalog's exact-identity lookup used to quote the
// merged KB entry on a recurring incident (implemented by *catalog.Catalog).
// Narrowed to an interface so the completion pipeline is testable without an index.
type priorEntryFinder interface {
	FindFingerprint(fp string) (catalog.Entry, bool)
}

// warnIfBackendUnreachable probes a configured metrics/logs backend once at startup
// and logs a loud WARN if it can't be reached. Without this the failure is SILENT and
// insidious: a NetworkPolicy that blocks egress (or a wrong URL) doesn't stop startup —
// the agent runs, but every metrics/logs tool call hangs until it times out mid-
// investigation, starving the analysis of those signals (and burning the per-
// investigation deadline half-blind). Any HTTP response — even 401/404 — counts as
// reachable; only a connection error or timeout is a problem. Best-effort and
// non-fatal: the probe never blocks startup beyond its short timeout.
func warnIfBackendUnreachable(ctx context.Context, log *slog.Logger, kind, rawURL string) {
	if log == nil || rawURL == "" {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return // a malformed URL is caught by config validation, not here
	}
	// Use the SSRF-guarded egress client (redirect guard + credential stripping) with a
	// bounded timeout — never http.DefaultClient (unbounded, no redirect guard). The
	// request context still carries the 3s probe deadline above.
	resp, err := httpx.SecureClient(3 * time.Second).Do(req)
	if err != nil {
		log.Warn("configured "+kind+" backend is UNREACHABLE — investigations will run WITHOUT it "+
			"(check the NetworkPolicy egress to this endpoint's port, or the URL)",
			"kind", kind, "url", rawURL, "err", err)
		return
	}
	_ = resp.Body.Close()
}

// onInvestigationComplete runs the post-investigation pipeline once the loop returns
// findings: stamp recurrence facts, curate, record the outcome open, handle actions,
// then deliver. Extracted from BuildInvestigator's OnComplete closure so the ordering
// (which the outcome open and recurrence pointers depend on) is unit-testable.
//
// Order matters: recurrence facts are read BEFORE this run's own open is recorded,
// and curate runs BEFORE the open so the open durably carries the KB link.
func onInvestigationComplete(ctx context.Context, found providers.Investigation, ledger *outcome.Ledger, prior priorEntryFinder, cur investigationCurator, notifier *notify.Multi, auto *action.Auto, approvals *action.Approvals, metrics *telemetry.Metrics, log *slog.Logger) {
	// Recurrence facts BEFORE recording this run's own open, so the count and
	// "previous" pointer describe prior investigations only. Occurrences returns the
	// total opens recorded so far for this TriggerKey; this run adds one, hence n+1
	// (and 1 the first time a key with no prior opens is seen).
	if n, last, url := ledger.Occurrences(found.TriggerKey); n > 0 {
		found.Occurrences = n + 1
		found.LastOccurrence = last
		found.PrevCuratedURL = url
	} else if found.TriggerKey != "" {
		found.Occurrences = 1
	}
	// The dedup fingerprint is this incident's deterministic identity: the merged
	// KB entry carries it in frontmatter and the ledger opens below stamp it —
	// computed once for both uses.
	dupFP := curator.DupFingerprint(found)
	// Prior knowledge: on a RECURRING fresh investigation, quote what the merged
	// KB entry already says (cause + human-reviewed resolution + recall track
	// record) so the on-call reads the previous answer in the notification
	// instead of clicking through to the forge. Recalls are excluded — the
	// recalled entry IS the answer being delivered. Best-effort by construction:
	// no merged entry, empty sections, or a ledger error leave Prior nil and the
	// notification falls back to the counter+link it already carries.
	//
	// The excerpts are redacted HERE, at the assignment, for the same reason
	// CurateError is below: the egress chokepoint has already run. These two are the
	// only fields on the delivered Investigation stamped past it, and both carry free
	// text of external origin — a KB entry's Cause/Resolution is whatever the
	// investigation wrote plus whatever a human edited in during review, so a pasted
	// controller log or kubectl transcript carries what it carried. EntryPath is a
	// catalog path (the loop's redactionSkipField treats it as server-derived) and
	// stays verbatim. The chat path already scrubs the SAME excerpt
	// (thread.chatSafe over catalog.Entry.Section), so leaving it raw here made the
	// two egress paths disagree — and notify.NewPayload copies Cause/Resolution
	// straight into the webhook JSON under a comment promising an "(already-redacted)"
	// Investigation, with no second pass at render to save it. redact.Secrets is
	// idempotent, so scrubbing here costs the render sites nothing.
	if found.Occurrences > 1 && !found.Recalled && prior != nil {
		if e, ok := prior.FindFingerprint(dupFP); ok {
			cause, resolution := redact.Secrets(e.Section("Cause")), redact.Secrets(e.Section("Resolution"))
			if cause != "" || resolution != "" {
				pk := &providers.PriorKnowledge{Cause: cause, Resolution: resolution, EntryPath: e.Path}
				if counts, err := ledger.OpenCounts(); err == nil {
					agg := counts[e.Path]
					pk.Recalls, pk.Resolved = agg.Recalls, agg.Resolved
				}
				found.Prior = pk
			}
		}
	}
	// A recall already carries Prior (cause + resolution, stamped by recalledInvestigation
	// from the matched entry); enrich it with the entry's recall track record so the
	// "⚡ instant recall" block can show the resolve rate — the outcome-ledger signal that
	// makes the cache hit trustworthy. Read before this run's own open is recorded, so the
	// rate describes prior recalls only.
	if found.Recalled && found.Prior != nil && found.RecalledEntry != "" {
		if counts, err := ledger.OpenCounts(); err == nil {
			agg := counts[found.RecalledEntry]
			found.Prior.Recalls, found.Prior.Resolved = agg.Recalls, agg.Resolved
		}
	}
	// The alerts this investigation answers: one, or a coalesced batch.
	fps := found.Fingerprints
	if len(fps) == 0 && found.Fingerprint != "" {
		fps = []string{found.Fingerprint}
	}
	// An incident whose every alert resolved while it was investigated healed by itself.
	if len(fps) > 0 && !slices.ContainsFunc(fps, func(fp string) bool {
		return !ledger.ResolvedSince(fp, found.InvestigationStartedAt)
	}) {
		found.SelfHealed = true
	}
	// Curate BEFORE recording the outcome open — the open event is the durable record
	// of THIS investigation and must carry the KB link that recurrence pointers and
	// the learning loop later read back; delivery also links to the KB issue/PR. A
	// curate failure is non-fatal (log + continue) so opens are still recorded and the
	// findings are still delivered.
	if cur != nil {
		if ref, err := cur.Curate(context.Background(), found); err != nil {
			// Redacted ONCE, here, for both uses below.
			//
			// The egress chokepoint has already run. investigate.LoopInvestigator.deliver
			// calls redactInvestigation and THEN OnComplete, so anything stamped onto
			// `found` from here on has missed it — which would give CurateError the
			// treatment of a redactionSkipField entry without being on that list, and
			// falsify notify/templated's "the Investigation is already secret-redacted
			// before any notifier runs". Every sink redacts again at render today, so
			// there is no live leak; there would be one the moment curate_error is added
			// to notify.Payload, which is the natural answer to #506's second ask.
			// redact.Secrets is idempotent, so the render-site calls stay.
			//
			// The log line needs it just as much: a forge error carries a
			// server-provided body, and this wrote it — credential and all — into
			// whatever aggregator collects RunLore's logs.
			reason := redact.Secrets(err.Error())
			log.Error("curate findings", "err", reason)
			// Carry the reason to delivery. Logging alone made this failure invisible to
			// the human: an empty CuratedURL renders identically whether the write was
			// skipped by design (below min_confidence, or a skip_verdicts verdict) or
			// attempted and failed, and skipping is by far the common case. Observed live
			// — an 85%-confidence finding whose KB PR 403'd was indistinguishable from a
			// below-threshold one, and the operator only noticed because they happened to
			// write a thread note, which DOES report the failure.
			found.CurateError = reason
		} else if ref.URL != "" {
			found.CuratedURL = ref.URL
			log.Info("curated", "url", ref.URL)
		}
	}
	// Record the outcome "open": this investigation happened for an incident, with the
	// answer we used (recall vs fresh) and the KB link curate just produced. A matching
	// resolved-alert webhook later stamps whether it actually resolved. Skip sources
	// without an alert fingerprint (GitOps watch, reinvestigate poller) — they could
	// never be matched by a resolved-alert webhook.
	if len(fps) > 0 {
		kind := OutcomeKind(found.Recalled)
		now := time.Now()
		// One open per constituent fingerprint (coalesced batches fan out), so
		// every alert's resolve webhook can later match this investigation.
		for i, fp := range fps {
			// The per-fingerprint opens exist for resolve-webhook pairing, but the
			// TriggerKey occurrence index (ledger.byTrigger) counts investigations,
			// not constituents — and it is rebuilt from a raw replay of the file
			// (loadLocked), which has no notion of batches. Stamping the TriggerKey on
			// every open of an N-alert coalesced batch would therefore inflate
			// Occurrences by N, both live and again on every restart; first-open-only
			// keeps the count right by construction on both paths. CuratedURL/Verdict
			// stay on every open (the index ignores TriggerKey-less events, and a
			// complete per-fingerprint record keeps future readers from seeing gaps).
			triggerKey, tokens := "", 0
			if i == 0 {
				triggerKey = found.TriggerKey
				// The investigation's spend rides its first open only, so Measures counts it once.
				tokens = found.Usage.InputTokens + found.Usage.OutputTokens
			}
			// Whether a resolve signal can ever arrive for this open: true for sources
			// with a resolve channel (Alertmanager/PagerDuty — real fingerprints), false
			// for sources that never emit one (GitOps/reinvestigate — synthetic derived
			// fingerprints). A non-resolvable recall open is recorded for recurrence but
			// kept out of recall decay (see outcome.applyOpenLocked).
			resolvable := !outcome.Derived(fp)
			if err := ledger.Open(outcome.Event{
				Fingerprint:    fp,
				DupFingerprint: dupFP,
				Kind:           kind,
				Entry:          found.RecalledEntry,
				Title:          found.Title,
				Resource:       found.Resource.Ref(),
				TriggerKey:     triggerKey,
				Tokens:         tokens,
				CuratedURL:     found.CuratedURL,
				Verdict:        string(found.Verdict),
				Resolvable:     &resolvable,
				At:             now,
				// When the investigation BEGAN (`now` above is its COMPLETION). The gap is the
				// enqueue→open latency — queue wait behind the single worker, rate-limit
				// backoff, then the run — and it is the exact window in which a resolve may
				// legitimately land before this open (see outcome.resolvesSince).
				StartedAt: found.InvestigationStartedAt,
			}); err != nil {
				log.Warn("outcome ledger open failed", "fingerprint", fp, "err", err)
			}
			if metrics != nil {
				metrics.OutcomesOpened.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", kind)))
			}
		}
	}
	// Post-investigation action handling, by mode. The loop has already
	// filtered found.Actions to the envelope (rung 1). auto and approvals are
	// mutually exclusive (one is nil unless that mode is configured).
	switch {
	case auto != nil:
		// Rung 3: evaluate + execute eligible actions (reversible/confidence/
		// rate/kill-switch gated); descriptions are annotated with the outcome.
		found.Actions = auto.Run(ctx, found)
	case approvals != nil:
		// Rung 2: register the actions that can run for human approval. The ApprovalID
		// is what the notifiers build the buttons and the approve route from.
		offerActions(ctx, approvals, found.Actions, log)
	}
	log.Info("findings",
		"confidence", found.Confidence, "root_causes", len(found.RootCauses), "unresolved", len(found.Unresolved))
	if err := notifier.Deliver(context.Background(), found); err != nil {
		if notifier.WillRetry(err) {
			log.Error("deliver findings failed, will be retried", "err", err)
		} else {
			log.Error("deliver findings", "err", err)
		}
	} else {
		log.Info("delivered findings",
			"confidence", found.Confidence, "root_causes", len(found.RootCauses), "curated_url", found.CuratedURL)
	}
}

// maxNotOffered bounds the reason shown for an action that is not offered for approval.
// The tail is kept: a wrapped error names the cause last.
const maxNotOffered = 300

// offerActions registers each executable action for approval. One that could not run
// stays a suggestion that says why: a failed preflight must not lose the finding.
func offerActions(ctx context.Context, approvals *action.Approvals, actions []providers.Action, log *slog.Logger) {
	registered := 0
	for i := range actions {
		a := &actions[i]
		a.ApprovalID, a.NotOffered = "", ""
		if a.Op == "" {
			continue
		}
		// The investigation's deadline may be spent; the preflight has its own.
		id, err := approvals.Offer(context.WithoutCancel(ctx), *a)
		if err != nil {
			reason := []rune(thread.SingleLine(redact.Secrets(err.Error())))
			if len(reason) > maxNotOffered {
				reason = append([]rune("…"), reason[len(reason)-maxNotOffered:]...)
			}
			a.NotOffered = string(reason)
			log.Warn("action not offered for approval", "op", a.Op, "action", action.Describe(*a), "reason", a.NotOffered)
			continue
		}
		a.ApprovalID = id
		registered++
	}
	if registered > 0 {
		log.Info("actions registered for approval", "count", registered)
	}
}

// BuildFailureDebouncer wires a Debouncer whose "still failing?" re-check reads
// the workload's CURRENT Ready condition via GitOpsInspector.ResourceStatus. When
// the engine offers no inspector, the predicate is nil and the debouncer just
// waits out the window before enqueuing (still filtering instantly-clearing
// flaps). A zero window makes Debounce enqueue immediately.
func BuildFailureDebouncer(cfg *config.Config, gp providers.GitOpsProvider, metrics *telemetry.Metrics, log *slog.Logger) *investigate.Debouncer {
	var check investigate.StillFailing
	if insp, ok := gp.(providers.GitOpsInspector); ok {
		check = func(ctx context.Context, w providers.Workload) (bool, error) {
			rs, err := insp.ResourceStatus(ctx, w)
			if err != nil {
				return false, err
			}
			// A recovered (Ready=True) or vanished resource is no longer worth
			// investigating; anything else (False/Unknown) is still failing.
			if rs.NotFound || rs.Ready == "True" {
				return false, nil
			}
			return true, nil
		}
	}
	return investigate.NewDebouncer(cfg.Triggers.GitOpsFailures.DebounceWindow(), check, log).WithMetrics(metrics)
}

// cloudPreflightTimeout bounds the startup credential probe.
//
// BuildInvestigator runs synchronously before any listener starts, and its context is a
// signal.NotifyContext with no deadline, so an un-deadlined probe can block startup
// indefinitely. That is not hypothetical for this particular call: the chart's own
// network-policy comment documents that Cilium classifies the metadata endpoint as the
// "host" entity and DROPS the token fetch rather than refusing it, and a dropped packet
// is exactly the case that hangs instead of erroring. A pod that never serves is a
// strange outcome for a lens whose every failure path is already non-fatal.
const cloudPreflightTimeout = 10 * time.Second

// newGCPCloud resolves the GKE scope and builds the provider.
//
// nodes is the tier-3 identity fallback and may be nil; see gcp/identity.go. Resolution
// is deadlined for the same reason the preflight below is: the metadata client dials a
// link-local address that, on a misconfigured network policy, simply never answers.
func newGCPCloud(ctx context.Context, cfg *config.Config, nodes gcpcloud.NodeLookup, log *slog.Logger) (providers.CloudProvider, error) {
	rctx, cancel := context.WithTimeout(ctx, cloudPreflightTimeout)
	defer cancel()
	id := gcpcloud.ResolveIdentity(rctx, gcpcloud.Identity{
		Project:     cfg.Cloud.GCP.Project,
		Location:    cfg.Cloud.GCP.Location,
		ClusterName: cfg.Cloud.GCP.ClusterName,
		// Pod identity comes from the layer that owns the question, rather than the
		// provider reading the environment for itself: PodNamespace falls back to the
		// service-account mount, which exists in every pod even where the chart's
		// downward-API value does not.
		PodNamespace:      PodNamespace(),
		PodServiceAccount: PodServiceAccount(),
	}, nodes, log)
	return gcpcloud.New(ctx, id)
}

// nodeLookupFor adapts the cluster reader to the GCP identity fallback, or returns nil
// when no cluster is reachable.
//
// Returning nil rather than a lookup that always errors is deliberate: the provider
// treats a nil lookup as "tier 3 unavailable" and a returning-error lookup as "tier 3
// tried and failed", and only the first is true when there is no cluster client at all.
func nodeLookupFor(cr *cluster.Reader) gcpcloud.NodeLookup {
	if cr == nil {
		return nil
	}
	return func(ctx context.Context) (gcpcloud.NodeIdentity, error) {
		providerID, region, err := cr.AnyNode(ctx)
		if err != nil {
			return gcpcloud.NodeIdentity{}, err
		}
		return gcpcloud.NodeIdentity{ProviderID: providerID, Region: region}, nil
	}
}

// wireCloudProvider selects and builds the cloud provider named in config, registering
// its two tools and returning it, or nil when cloud context is off or unavailable.
//
// A construction-only factory table, with everything AFTER construction shared. The
// per-provider switch this replaced duplicated the tool registration and the "cloud
// provider enabled" line once per branch, kept a hand-maintained `supported` list beside
// the switch's own cases, and reached the startup preflight through a method on one
// concrete type — so AWS never got one, even though a missing cloudtrail:LookupEvents on
// its IRSA role produces the identical mid-investigation 403 that the preflight exists to
// pre-empt. A third cloud now adds one map entry and nothing else.
func wireCloudProvider(ctx context.Context, cfg *config.Config, tools *[]investigate.Tool, log *slog.Logger, cr *cluster.Reader) providers.CloudProvider {
	if cfg.Cloud.Provider == "" {
		// Cloud context is opt-in; saying nothing is correct here.
		return nil
	}
	factories := map[string]func() (providers.CloudProvider, error){
		config.CloudAWS: func() (providers.CloudProvider, error) {
			return awscloud.New(ctx, cfg.Cloud.Region, cfg.Cloud.ClusterName)
		},
		config.CloudGCP: func() (providers.CloudProvider, error) {
			return newGCPCloud(ctx, cfg, nodeLookupFor(cr), log)
		},
	}
	build, ok := factories[cfg.Cloud.Provider]
	if !ok {
		log.Warn("unknown cloud.provider; cloud tools disabled",
			"provider", cfg.Cloud.Provider, "supported", sortedKeys(factories))
		return nil
	}
	cl, err := build()
	if err != nil {
		log.Warn("cloud provider unavailable; cloud tools disabled",
			"provider", cfg.Cloud.Provider, "err", err)
		return nil
	}
	return enableCloudProvider(ctx, cfg.Cloud.Provider, cl, tools, log)
}

// enableCloudProvider probes an already-built provider and, if the verdict allows it,
// registers the two cloud tools.
//
// Split from the construction above because everything here is provider-AGNOSTIC — it
// reads nothing from config and knows nothing about any cloud — while construction is
// the only part that reaches for credentials. Keeping them in one function meant the
// only way to exercise this policy was to build a real provider first, and the GCP one
// resolves Application Default Credentials: the test then passed or failed on whether
// the machine running it happened to have `gcloud` configured. See
// TestPreflightDistinguishesADenialFromABlip.
func enableCloudProvider(ctx context.Context, provider string, cl providers.CloudProvider, tools *[]investigate.Tool, log *slog.Logger) providers.CloudProvider {
	if !cloudPreflightOK(ctx, provider, cl, log) {
		return nil
	}
	*tools = append(*tools, investigate.CloudWhatChangedTool{Cloud: cl}, investigate.CloudResourceHealthTool{Cloud: cl})
	log.Info("cloud provider enabled", "provider", provider)
	return cl
}

// cloudPreflightOK runs the optional startup credential probe and reports whether the
// cloud tools should be registered.
//
// The distinction it draws is the whole point. Wiring happens exactly once per process
// (BuildModelAndTools is called from serve at startup and never again), so disabling the
// lens is permanent until someone restarts the pod. Only an authorization denial — the
// failure that genuinely cannot work until a binding changes — earns that. A 503, a DNS
// hiccup or a deadline during a slow pod start gets a warning and the tools anyway,
// because the alternative is strictly worse than the no-probe behaviour this replaced:
// the provider would have worked fine on the first real investigation.
func cloudPreflightOK(ctx context.Context, provider string, cl providers.CloudProvider, log *slog.Logger) bool {
	pf, ok := cl.(providers.CloudPreflighter)
	if !ok {
		return true
	}
	pctx, cancel := context.WithTimeout(ctx, cloudPreflightTimeout)
	defer cancel()
	err := pf.Preflight(pctx)
	if err == nil {
		return true
	}
	if !providers.CloudPreflightDenied(err) {
		log.Warn("cloud preflight inconclusive; registering cloud tools anyway",
			"provider", provider, "err", err)
		return true
	}
	// The remediation command is written to stderr rather than logged, and this is the
	// only reason it is worth generating: under the chart's default JSON logging any
	// multi-line value becomes one escaped string, with the backslash-continuations and
	// the %q-quoted principal:// member rendered literally. An operator cannot paste
	// that. Stderr keeps it copyable; the summary stays in the log where it is queryable.
	var denied *gcpcloud.DeniedError
	if errors.As(err, &denied) {
		log.Warn("cloud provider unavailable; cloud tools disabled",
			"provider", provider, "err", denied.Summary)
		fmt.Fprintf(os.Stderr, "\nRunLore: %s cloud lens disabled. To fix:\n\n  %s\n\n", provider, denied.Command)
		return false
	}
	log.Warn("cloud provider unavailable; cloud tools disabled", "provider", provider, "err", err)
	return false
}

// sortedKeys returns m's keys in a stable order, so a log line listing supported values
// does not reorder itself between restarts.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
