// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof" //nolint:gosec // G108: pprof is opt-in (RUNLORE_PPROF) and bound to 127.0.0.1 only, never the Service
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/catalog"
	"github.com/Smana/runlore/internal/coalesce"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/notify"
	_ "github.com/Smana/runlore/internal/notify/templated" // self-registers the templated notifier
	_ "github.com/Smana/runlore/internal/notify/webhook"   // self-registers the generic outgoing-webhook notifier
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/ratelimit"
	"github.com/Smana/runlore/internal/server"
	"github.com/Smana/runlore/internal/source"
	_ "github.com/Smana/runlore/internal/source/alertmanager" // self-registers the alertmanager webhook source
	_ "github.com/Smana/runlore/internal/source/custom"       // self-registers the config-mapped generic webhook source
	gitopssrc "github.com/Smana/runlore/internal/source/gitops"
	_ "github.com/Smana/runlore/internal/source/grafana" // self-registers the Grafana Alerting webhook source
	"github.com/Smana/runlore/internal/source/pagerduty"
	"github.com/Smana/runlore/internal/telemetry"
	"github.com/Smana/runlore/internal/thread"
	"github.com/Smana/runlore/internal/trigger"
)

// RunServe runs the in-cluster agent: it loads config, builds the investigation
// pipeline (kube/GitOps/model/catalog/actions), runs leader election, and serves
// the webhook + readiness endpoints until SIGTERM, then drains gracefully. version
// is injected at build time and stays in package main; it is passed through for the
// build-info gauge.
func RunServe(version string, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", "runlore.yaml", "path to config file")
	addr := fs.String("addr", ":8080", "listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logging.FromConfig(os.Stdout, cfg.Logging.Format, cfg.Logging.Level)
	SetMemoryLimitFromCgroup(log) // make the GC respect the container memory cap

	// Opt-in pprof on loopback only (reachable via `kubectl port-forward`, never the
	// Service) — so a memory/CPU issue can be profiled in-cluster without exposing it.
	if os.Getenv("RUNLORE_PPROF") == "true" {
		go func() {
			log.Info("pprof listening", "addr", "127.0.0.1:6060")
			// ReadHeaderTimeout guards against a slow-header (Slowloris) hold even
			// on this loopback-only debug listener.
			pprofSrv := &http.Server{Addr: "127.0.0.1:6060", ReadHeaderTimeout: 10 * time.Second}
			if err := pprofSrv.ListenAndServe(); err != nil {
				log.Warn("pprof server stopped", "err", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// drainGracePeriod bounds how long shutdown waits for the in-flight investigation
	// to finish before forcing it. Keep it under the pod's terminationGracePeriodSeconds
	// (the chart sets 40s) so the process exits cleanly before SIGKILL.
	const drainGracePeriod = 25 * time.Second
	// deliveryDrainPeriod is added to it for the last attempt of waiting deliveries: an
	// investigation that used up the grace period must not cost them that attempt.
	const deliveryDrainPeriod = 5 * time.Second
	// missedDrainPeriod is added too, for the "Not investigated" message still waiting.
	// The three together stay under terminationGracePeriodSeconds.
	const missedDrainPeriod = 3 * time.Second
	// workCtx drives the leader-only work (leader election, the investigation queue,
	// failure watch, coalescer) and is intentionally SEPARATE from the SIGTERM signal
	// (ctx): on shutdown the leader keeps workCtx alive, drains the in-flight
	// investigation to completion (lease still held, so no other replica acts), then
	// cancels workCtx — releasing the lease. Lost leadership still cancels its own
	// LE-derived context and aborts promptly.
	workCtx, stopWork := context.WithCancel(context.Background())
	defer stopWork()

	// Rung-2 (approve) and rung-3 (auto) execution — mutually exclusive by mode, both
	// requiring a reachable cluster. Token + Slack secret gate the control endpoints.
	approvalToken := os.Getenv(cfg.Actions.ApprovalTokenEnv)
	if cfg.Actions.Enabled() && approvalToken == "" {
		return fmt.Errorf("actions enabled (mode=%s) but %s is empty: refusing to start with unauthenticated control endpoints (fail closed)",
			cfg.Actions.Mode, cfg.Actions.ApprovalTokenEnv)
	}
	// The leader opens the action log (startWork), and a log that cannot be used refuses
	// actions instead of failing the start.
	actions := newActionLog(cfg, log)
	aud := actions.auditor()
	// Audit every cluster/git mutation at the single Execute seam (both rungs go through it).
	var revertNotifier *notify.Multi
	onRevertOpened := func(ctx context.Context, act providers.Action, prURL string, reused bool) {
		if revertNotifier == nil || prURL == "" {
			return
		}
		verb := "Opened Draft revert PR"
		if reused {
			verb = "Reused existing open Draft revert PR"
		}
		repo := ""
		if act.Revert != nil {
			repo = act.Revert.Repo
		}
		_ = revertNotifier.DeliverLine(ctx, fmt.Sprintf("🔀 %s for %s: %s", verb, repo, prURL))
	}
	slackSigningSecret := os.Getenv(cfg.Notify.Slack.SigningSecretEnv)
	webhookToken := os.Getenv(cfg.Server.WebhookTokenEnv)
	if err := RequireWebhookAuth(cfg, webhookToken); err != nil {
		return err
	}
	// The PagerDuty source authenticates its own webhook via X-PagerDuty-Signature
	// (not the shared bearer token), so guard it separately on the same fail-closed
	// policy: an enabled source with a configured model must carry a signing secret.
	pdSecret, pdEnabled := pagerduty.Secret(cfg.Sources)
	if err := RequirePagerDutyAuth(cfg, pdEnabled, pdSecret); err != nil {
		return err
	}
	// RequireWebhookAuth above only fail-closes once a model is configured (it bills
	// per request); an empty token otherwise is a DELIBERATE fail-open default for
	// cluster-internal traffic, and config.Validate only hard-fails it under
	// actions.mode=auto. That default must not be silent, so surface it loudly here —
	// see WebhookAuthWarning for the full decision matrix.
	_, alertmanagerEnabled := cfg.Sources["alertmanager"]
	if msg := WebhookAuthWarning(alertmanagerEnabled, webhookToken, cfg.Actions.Mode); msg != "" {
		log.Warn(msg)
	}
	// A cost ceiling with no usable rate card is not a stricter limit that rarely
	// fires — it can never fire. Raised here, beside the other pure-config startup
	// warnings and once per process: the condition does not change between incidents,
	// so anywhere on the investigation path would repeat it per alert.
	if msg := CostCeilingWithoutPricingWarning(cfg); msg != "" {
		log.Warn(msg)
	}
	// Buttons that are shown and cannot work look like a feature that is on.
	if msg := SlackSigningSecretWarning(cfg, slackSigningSecret); msg != "" {
		log.Warn(msg)
	}

	// Set up the single shared OTel metrics instance before building the investigator
	// so recall + the investigation loop can record to it from the first request.
	var metricsHandler http.Handler
	if cfg.Telemetry.MetricsEnabled {
		h, shutdown, err := telemetry.Setup(ctx)
		if err != nil {
			return fmt.Errorf("telemetry setup: %w", err)
		}
		defer func() { _ = shutdown(context.Background()) }()
		metricsHandler = h
	}
	metrics := telemetry.NewMetrics() // bound to global provider (no-op when disabled)

	sc, err := buildServedClusters(ctx, cfg, metrics, log)
	if err != nil {
		return fmt.Errorf("build clusters: %w", err)
	}
	clientset := sc.LocalKube

	revertExec, err := BuildRevertExecutor(cfg, aud, onRevertOpened, log)
	if err != nil {
		return err
	}
	executor := CombineExecutors(sc.Executor, revertExec)
	if cfg.Clusters.Enabled() && executor != nil {
		// Wrap before NewAuditedExecutor so refused remote actions are audited
		// and Preflighter stays intact.
		executor = action.NewClusterGuard(executor, sc.ActionsCluster)
	}
	execForActions := executor
	if executor != nil {
		execForActions = action.NewAuditedExecutor(executor, aud,
			action.WithExecutorLogger(log), action.WithExecutorMetrics(metrics))
	}
	approvals := BuildApprovals(cfg, execForActions, aud, log)
	auto := BuildAuto(cfg, execForActions, aud, log)
	if cfg.Clusters.Enabled() {
		if approvals != nil {
			approvals.SetClusterAllowed(sc.ActionsAllowed)
		}
		if auto != nil {
			auto.SetClusterAllowed(sc.ActionsAllowed)
		}
	}

	ledger, setAside := openLedger(cfg.Outcome, log)
	// The silence cap lives on the ledger so there is ONE place the invariant
	// holds: a Matrix `silence:` command is free text and must not be able to
	// exceed what the Slack presets offer. Zero when silencing is off, which the
	// ledger reads as uncapped — harmless, since nothing can then record one.
	ledger.SetMaxSilenceWindow(cfg.Notify.Silence.MaxWindow.Std())
	// Built ONCE and shared: a second Deps means a second catalog, hence a second
	// git-sync goroutine racing the first on the same on-disk checkout.
	deps := BuildDeps(ctx, cfg, sc.WatchGitOps[""], metrics, ledger, log, WithClusterScopes(sc.Scopes))
	threadRegistry, err := BuildThreadRegistry(cfg)
	if err != nil {
		return fmt.Errorf("thread registry: %w", err)
	}
	// Matrix's detached mention handlers (one forge round-trip each), bounded
	// and drained exactly like the Slack server's eventDispatcher — see
	// matrixMentionConcurrency/matrixMentionTimeout. matrixBusyDispatch is the
	// separate, smaller pool for "I'm too busy" replies when matrixDispatch is
	// saturated — mirroring the Slack server's eventDispatcher/busyDispatcher
	// split (internal/server/server.go) so telling a human about an overload
	// never itself blocks the /sync goroutine.
	matrixDispatch := thread.NewDispatcher(matrixMentionConcurrency, matrixMentionTimeout, log)
	matrixBusyDispatch := thread.NewDispatcher(matrixBusyConcurrency, matrixMentionTimeout, log)
	// With the agent factory on, the Slack root of each incident is also recorded in the
	// factory ledger, so the broker's webhooks can be answered in that thread.
	factoryLedger, factoryClient, err := BuildFactory(cfg, log)
	if err != nil {
		return fmt.Errorf("factory: %w", err)
	}
	var threadSink notify.ThreadSink = threadRegistry
	if factoryLedger != nil {
		threadSink = notify.Sinks{threadRegistry, factoryLedger}
	}
	// With factory.curation.defer on, the Curation files, holds and drafts in the curator's place.
	// deps is nil without a model, so the catalog is read behind a check. nil unless defer is on.
	var depsCatalog *catalog.Catalog
	if deps != nil {
		depsCatalog = deps.Catalog
	}
	factoryCuration := BuildFactoryCuration(cfg, factoryLedger, factoryClient, ledger, depsCatalog, aud, log)
	inv, cat, notifier, err := BuildInvestigator(ctx, cfg, deps, approvals, auto, metrics, ledger, threadSink, log,
		WithFactoryCuration(factoryCuration))
	if err != nil {
		return fmt.Errorf("build investigator: %w", err)
	}
	revertNotifier = notifier
	addFactoryNotifier(notifier, cfg, factoryLedger, factoryClient, factoryCuration, log)
	announceSetAside(ctx, notifier, setAside)
	actions.notifier = notifier
	// The soak check: leader-only (started in startWork), and told of each merge by the receiver.
	factoryVerifier := BuildFactoryVerifier(cfg, deps, factoryLedger, factoryClient, notifier, metrics, log)
	// One responder, two transports: built ONCE and shared by both Slack's and
	// Matrix's thread-capture wiring below, so the per-hour forge-write budget
	// (buildThreadResponder) bounds forge writes system-wide rather than once
	// per transport — every write it covers, a CommentOnPR exactly like an
	// OpenPR, since gating only OpenPR was PR2's bug — and, with model.chat
	// configured, so the chat layer's per-hour token Budget bounds spend
	// system-wide for the same reason.
	// forge may be nil (no forge.kb_repo / credentials); the responder is still
	// built so it stays the single shared instance either way — each transport's
	// own guard reports the missing-forge case.
	//
	// Built here, AFTER BuildInvestigator, because the chat layer reads the same
	// single catalog the investigation path holds: pre-fetching knowledge-base
	// hits in Go is what keeps a conversational reply one model call instead of
	// an agent loop, and building a second catalog to get it would start a
	// second git-sync goroutine on the same checkout.
	forge := buildForge(cfg, log)
	threadChat := buildThreadChat(cfg, cat, metrics, log)
	threadResponder := buildThreadResponder(cfg, threadRegistry, forge, threadChat, notifier, metrics, log)
	// Opt-in `silence: <duration>` thread command, wired on the same terms as
	// the Slack silence button and Slack/Matrix feedback: the recorder is set
	// whenever a click or a command could arrive, gated on the ledger actually
	// persisting (Enabled() covers both "no ledger_path configured" and a
	// typed-nil *outcome.Ledger). Matrix is the only transport that can carry
	// an explicit duration in free text, but the responder is shared with
	// Slack's thread capture too, so wiring it here reaches both.
	if cfg.Notify.SilenceEnabled() && ledger.Enabled() {
		threadResponder.Silence = ledger
		threadResponder.SilenceMax = cfg.Notify.Silence.MaxWindow.Std()
		// Whether the acknowledgement may promise the 👎 escape. Deployment-wide,
		// because votes and silences share this one ledger — see
		// config.Notify.FeedbackEnabled and thread.SilenceAck.
		threadResponder.FeedbackEnabled = cfg.Notify.FeedbackEnabled()
		log.Info("thread silence command enabled", "max_window", threadResponder.SilenceMax)
	}
	queue := investigate.NewQueue(inv, log)
	var rlStarts *ratelimit.Window
	rl := cfg.Investigation.RateLimit
	var maxWait time.Duration
	if rl.MaxWait != nil { // ApplyDefaults always sets it
		maxWait = rl.MaxWait.Std()
	}
	if rl.MaxPerWindow != nil && *rl.MaxPerWindow > 0 {
		w := rl.Window.Std()
		rlStarts = ratelimit.New(*rl.MaxPerWindow, w)
		log.Info("investigation rate limit configured",
			"max_per_window", *rl.MaxPerWindow, "window", w, "max_wait", maxWait)
	}
	warnIgnoredSettings(cfg, log)
	// Always wire metrics into the Queue so InvestigationsStarted emits even when
	// rate-limiting is unconfigured (max_per_window == 0).
	queue.ConfigureRateLimit(rlStarts, maxWait, metrics)
	if cfg.Clusters.Enabled() {
		perCluster := make(map[string]*ratelimit.Window)
		for _, entry := range cfg.Clusters.Registry {
			if limit := entry.Cap(cfg.Clusters); limit > 0 {
				perCluster[entry.Name] = ratelimit.New(limit, time.Hour)
			}
		}
		if len(perCluster) > 0 {
			queue.ConfigureClusterLimits(perCluster)
		}
	}

	// Coalescer: fold correlated incidents into one investigation per group key.
	// out is the flush sink — converts a batch into a single Request and enqueues it.
	var cz *coalesce.Coalescer
	if cc := cfg.Investigation.Coalesce; cc.Enabled {
		out := func(batch []investigate.Request) { queue.Enqueue(mergeBatch(batch)) }
		cz = coalesce.New(coalesce.Config{
			Debounce:          cc.Debounce.Std(),
			MaxWait:           cc.MaxWait.Std(),
			MaxBatch:          cc.MaxBatch,
			Cooldown:          cc.Cooldown.Std(),
			CorrelationLabels: cc.CorrelationLabels,
		}, out)
		cz.Metrics = metrics
		cz.Log = log
		// Same ledger view as the recurrence gate, so the two layers cannot diverge
		// on what "contested" means (#288). Recurrence is a zero value for a
		// disabled ledger, so the bypass is inert without outcome.ledger_path.
		cz.Outcome = ledger
		log.Info("investigation coalescer enabled",
			"debounce", cc.Debounce.Std(), "max_wait", cc.MaxWait.Std(),
			"max_batch", cc.MaxBatch, "cooldown", cc.Cooldown.Std())
	}

	// Set before queue.Run.
	missed := newMissedReporter(missedSinkOf(notifier), log).withClusterLabels(cfg.Clusters.Labels())
	queue.OnGiveUp = onGiveUp(cz, missed)

	reinv := BuildReinvestigator(cfg, deps, metrics, log)

	// failureDedup is created ONCE (process scope), not per leadership term, so it
	// survives leader flaps: the gitops informer's initial-LIST replay of every
	// still-failing workload on each re-acquire is then suppressed instead of
	// re-investigated (GO-P1A). Deduper is safe for concurrent use across terms.
	failureDedup := trigger.NewDeduper(cfg.Triggers.Incidents.Dedup.Window.Std())

	// Source registry: build the enabled sources (webhook + watcher) and the shared
	// ingest pipeline. Webhook sources are mounted by the server and ingest through
	// the pipeline (policy → dedup → enqueue); watcher sources are run by RunWatchers.
	// Alerts enqueue via the coalescer when enabled, else straight to the queue.
	var alertEnq investigate.Enqueuer = queue
	if cz != nil {
		alertEnq = cz
	}
	// resolve records a resolved alert into the outcome ledger (+ metrics), mirroring
	// the legacy server.go resolved-alert handling.
	resolve := func(fp string, at time.Time) {
		if ep, ok, rerr := ledger.Resolve(fp, at); rerr != nil {
			log.Warn("outcome ledger resolve failed", "fingerprint", fp, "err", rerr)
		} else if ok && metrics != nil {
			metrics.IncidentsResolved.Add(ctx, 1)
			metrics.IncidentResolutionSeconds.Record(ctx, ep.Duration.Seconds())
			if ep.Kind == "recall" {
				metrics.RecallOutcome.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "resolved")))
			}
		}
	}
	built, err := source.BuildEnabled(source.Deps{Cfg: cfg, GitOps: sc.WatchGitOps[""], Log: log, Raw: cfg.Sources})
	if err != nil {
		return fmt.Errorf("build sources: %w", err)
	}
	// A ledger that accumulates no ground truth degrades instant recall's outcome gate
	// and the retirement pass — in opposite directions depending on the fingerprint,
	// and silently either way. Raised HERE rather than beside the ledger construction
	// above because the honest wording depends on `built`: with no webhook source
	// enabled, no resolve can arrive by construction and the warning drops its hedge.
	// Once, at startup — the condition is pure config, so anywhere on the incident path
	// would repeat the same paragraph per alert. See RecallDecayWarning for what this
	// can and cannot establish about the three ground-truth paths.
	// resolve_capable_source is the one fact here a machine wants that the prose cannot
	// give it: which of the two variants fired, without substring-matching a paragraph.
	// The feedback flags are not worth emitting — the warning only exists when both are
	// off — and the ledger path is already on the startup line above.
	resolveCapable := ResolveCapableSource(built)
	if msg := RecallDecayWarning(cfg, resolveCapable); msg != "" {
		log.Warn(msg, "resolve_capable_source", resolveCapable)
	}
	// What the loop will run WITHOUT — named once, here, for the same reason the
	// warning above is raised once: the condition is pure config. serve announces at
	// Info everything it turned on, so an install missing its evidence backends (the
	// `minimal` profile wires neither metrics.url nor logs.url) looked identical in
	// the logs to one that has them all. Info, not Warn: a deliberately-minimal
	// install boots this way every time, and a warning that fires on purpose is
	// tuned out. The same helper as `lore investigate`'s stderr note, so the two
	// commands cannot disagree about what counts as off (#467).
	if off := disabledTools(cfg); len(off) > 0 {
		log.Info("running without", "tools", off)
	}
	// The queue (not alertEnq, which may be the coalescer) is wired as the
	// pipeline's Canceller; the pipeline only calls it when
	// triggers.incidents.cancel_queued_on_resolve is on.
	pipe := source.NewPipeline(cfg, alertEnq, resolve, log).
		WithMetrics(metrics).WithContext(workCtx).WithCanceller(queue).WithFiring(ledger.Firing)
	if cfg.Clusters.Enabled() {
		pipe.WithClusters(cfg.Clusters).WithUnrouted(missed.Add)
	}
	if cz != nil { // a nil *Coalescer must not become a non-nil Group
		pipe.WithGroup(cz)
	}
	if w := cfg.Triggers.Incidents.DebounceWindow(); w > 0 {
		log.Info("incident debounce enabled",
			"window", w,
			"note", "non-critical firing alerts held; dropped if resolved within the window",
			"critical", "never held — critical alerts are investigated immediately")
	}
	if cfg.Triggers.Incidents.CancelQueuedOnResolveEnabled() {
		log.Info("cancel queued on resolve enabled",
			"note", "queued (not yet started) investigations are dropped when the alert resolves first")
	}

	// What Alertmanager is asked on taking the lead; nil when there is nothing to ask.
	firing := buildFiring(cfg, log)

	// startWork runs the leader-only loops (investigation queue + failure watch +
	// re-investigate poller), scoped to a context cancelled when leadership is lost.
	startWork := func(workCtx context.Context) {
		// Re-sync the outcome ledger's cached aggregate from the shared file on every
		// (re-)acquisition of leadership. In multi-replica HA the file may have grown
		// while another replica led and this process was a follower; the cache is built
		// incrementally and would otherwise be stale, corrupting recall-decay. A failed
		// reload must NOT crash the leader — log and keep serving the prior cache.
		if rerr := ledger.Reload(); rerr != nil {
			log.Warn("outcome ledger reload on leadership failed; serving prior cache", "err", rerr)
		}
		// Same for the factory ledger: the receiver and the thread lines read it.
		if factoryLedger != nil {
			if rerr := factoryLedger.Reload(); rerr != nil {
				log.Warn("factory ledger reload on leadership failed; serving prior state", "err", rerr)
			}
		}
		// Before anything that records: verified again on every term.
		upkeep := actions.lead(workCtx)
		// Draft, link, observe and record the held entries; the ledgers above are reloaded first.
		if factoryCuration != nil && upkeep {
			go factoryCuration.Run(workCtx, time.Minute)
		}
		// Resume the soak checks the previous leader left in the file (the deadline is in the
		// ledger, reloaded above).
		if factoryVerifier != nil {
			go factoryVerifier.Run(workCtx, time.Minute)
		}
		go queue.Run(workCtx)
		// Pick up what fired while nobody was looking; after the ledger reload above.
		if firing != nil {
			go catchUp(workCtx, firing, ledger, pipe, time.Minute, log)
		}
		var watchEpoch uint64
		if sc.Health != nil {
			watchEpoch = sc.MarkWatchesActive()
			go func() {
				<-workCtx.Done()
				sc.MarkWatchesInactiveForEpoch(watchEpoch)
			}()
			go runProbes(workCtx, sc, clusterProbeInterval, log)
		}
		// In multi-cluster mode each watched entry gets its own debouncer and
		// cluster-tagged GitOps watcher; in single-cluster mode RunWatchers
		// drives the single global watcher source unchanged.
		if cfg.Clusters.Enabled() {
			startClusterWatchers(workCtx, cfg, sc, watchEpoch, queue, failureDedup, metrics, log)
		} else if gitops := sc.WatchGitOps[""]; gitops != nil {
			deb := BuildFailureDebouncer(cfg, gitops, metrics, log)
			for _, b := range built {
				if b.Desc.Kind == source.Watcher {
					log.Info("watching gitops failures",
						"engine", GitopsEngine(cfg), "debounce", cfg.Triggers.GitOpsFailures.DebounceWindow())
					break
				}
			}
			source.RunWatchers(workCtx, built, queue, failureDedup, deb, log)
		}
		if reinv != nil {
			log.Info("re-investigate poller enabled", "label", investigate.ReinvestigateLabel)
			go reinv.Poll(workCtx, 2*time.Minute)
		}
		// Opt-in Matrix listener (reactions and/or thread capture) — leader-only
		// like the pollers above, so an HA deployment records each 👍/👎 exactly
		// once, into the leader's ledger, and answers each mention exactly once.
		// The "enabled" announcements are split so each only fires for the
		// option that is actually on: BuildMatrixFeedback itself logs
		// "matrix thread capture enabled" (see buildMatrixThreadMention) when
		// that half wires successfully, so it must not be repeated here.
		if mfb := BuildMatrixFeedback(cfg, ledger, threadResponder, matrixDispatch, matrixBusyDispatch, notifier, metrics, log); mfb != nil {
			if cfg.Notify.Matrix.FeedbackReactions {
				log.Info("matrix feedback reactions enabled", "room", cfg.Notify.Matrix.RoomID)
			}
			go mfb.Run(workCtx)
		}
		// In-server grooming sweeps (leader-only, like the pollers above, so one
		// replica grooms): the same passes as `lore curate`, on a timer, over the
		// live ledger. Cancelled with workCtx on leadership loss.
		if sw := BuildSweeper(cfg, ledger, cat, aud, log); sw != nil && upkeep {
			mode := config.SweepApply
			if cfg.Curate.Sweeps.DryRun() {
				mode = config.SweepDryRun
				log.Info("curate sweeps in dry-run: candidates are logged (and audited when actions.audit_log_path is set) " +
					"but nothing is written to the forge — set curate.sweeps.mode: apply to act, mode: off to silence")
			}
			log.Info("curate sweeps enabled", "mode", mode, "interval", cfg.Curate.Sweeps.Interval.Std())
			go sw.Run(workCtx)
		}
	}

	var leader atomic.Bool
	// tracker learns the current lease holder from OnNewLeader; combined with the
	// routable identity (<podName>_<podIP>, #264) it gives a follower the
	// leader's address so incoming work can be proxied there.
	tracker := &LeaderTracker{}
	useLE := cfg.LeaderElection.Enabled && clientset != nil
	if useLE {
		go RunLeaderElection(workCtx, cfg, clientset, &leader, tracker, log, startWork)
	} else {
		leader.Store(true) // no leader election: this replica is always active
		startWork(workCtx)
	}

	// Build-info + leadership gauges (runlore_build_info / runlore_leader). No-op
	// unless telemetry installed a real provider above.
	if cfg.Telemetry.MetricsEnabled {
		if err := telemetry.RegisterRuntimeGauges(version, leader.Load); err != nil {
			log.Warn("runtime gauges registration failed", "err", err)
		}
		if actions.log != nil {
			if err := telemetry.RegisterAuditHealthGauge(actions.log.Health); err != nil {
				log.Warn("audit health gauge registration failed", "err", err)
			}
		}
		if sc.Health != nil {
			if err := telemetry.RegisterClusterGauges(sc.Health.Snapshot); err != nil {
				log.Warn("cluster gauges registration failed", "err", err)
			}
		}
	}

	acts := server.Actions{
		Approvals:    approvals,
		Token:        approvalToken,
		SlackSecret:  slackSigningSecret,
		WebhookToken: webhookToken,
		ApproverIDs:  cfg.Notify.Slack.ApproverIDs,
		// metrics is always non-nil (bound to the global no-op provider when
		// telemetry is disabled), so this is unconditional — same as cz.Metrics
		// above — and the dropped-mentions counter is simply a no-op until a real
		// provider is configured.
		Metrics: metrics,
	}
	if auto != nil {
		acts.Pauser = auto // avoid a typed-nil interface when auto is disabled
	}
	// Opt-in 👍/👎 feedback: wire the recorder ONLY when the option is on AND the
	// ledger persists (Validate already requires ledger_path + signing secret with
	// the option, and Enabled() guards the typed-nil/disabled-ledger cases) — so
	// with the option off the endpoint behaves exactly as before.
	if cfg.Notify.Slack.FeedbackButtons && ledger.Enabled() {
		// The recorder is wired either way — a click that does arrive must land in the
		// ledger — but the capability is only ANNOUNCED when a Slack message can
		// actually carry the buttons. SlackFeedbackDeliverable warns instead when the
		// delivery credential is empty at runtime and the notifier was skipped:
		// "enabled" printed over a sink that delivers nothing is the lie this guard
		// exists to stop.
		acts.Feedback = ledger
		if SlackFeedbackDeliverable(cfg, log) {
			log.Info("slack feedback buttons enabled", "endpoint", "/slack/interactions")
		}
	}
	// Opt-in 🔕 silencing, wired on the same terms as feedback: the recorder is
	// wired whenever a click could arrive, but the capability is only ANNOUNCED
	// when a Slack message can actually carry the control.
	if cfg.Notify.Slack.SilenceButton && ledger.Enabled() {
		acts.Silence = ledger
		// Same deployment-wide fact the thread responder carries, for the same
		// acknowledgement — see server.Actions.FeedbackEnabled.
		acts.FeedbackEnabled = cfg.Notify.FeedbackEnabled()
		if SlackFeedbackDeliverable(cfg, log) {
			log.Info("slack silence button enabled", "endpoint", "/slack/interactions",
				"windows", cfg.Notify.Silence.Std(), "max_window", cfg.Notify.Silence.MaxWindow.Std())
		}
	}
	// Opt-in thread capture: wire the handler ONLY when the option is on, the
	// registry persists, a forge can be reached, and a notifier can reply. A
	// capture path that took someone's knowledge and said nothing back — or had
	// nowhere to write it — would be worse than not having one. See
	// BuildThreadMention for why deliverability is checked before the notifier.
	if cfg.Notify.Slack.ThreadCapture && threadRegistry.Enabled() {
		// Assigned through a nil-checked variable, never straight from the call:
		// acts.Threads is an INTERFACE and BuildThreadMention returns a CONCRETE
		// *thread.Mention that is nil on each of its three failure paths, so a raw
		// assignment stores a typed-nil the server's `threads == nil` guard cannot
		// see. Same shape, same reason, as acts.Pauser above.
		if mention := BuildThreadMention(cfg, threadResponder, notifier, log); mention != nil {
			acts.Threads = mention
		}
	}
	// The agent factory's webhook receiver, assigned through a nil-checked variable for the
	// same typed-nil reason as acts.Threads above.
	if rc := BuildFactoryReceiver(cfg, factoryLedger, notifier, log); rc != nil {
		if factoryVerifier != nil {
			rc.OnMerged = factoryVerifier.OnMerged
		}
		acts.Factory = rc
		log.Info("agent factory webhook enabled", "endpoint", "/factory/webhook")
	}
	// The read-only KB tools at /mcp, behind the same nil check (typed-nil) as above.
	if h := BuildKBMCPHandler(cfg, cat, version, log); h != nil {
		acts.MCP = h
		log.Info("kb mcp enabled", "endpoint", "/mcp")
	}
	// The read-only KB HTML explorer at /kb, behind the same nil check (typed-nil) as above.
	if h := BuildKBUIHandler(cfg, cat, ledger, log); h != nil {
		acts.KBUI = h
		log.Info("kb ui enabled", "endpoint", "/kb")
	}
	// /readyz is process + catalog health, NOT leadership (#264): every warm
	// replica reports Ready (so `helm upgrade --wait` / Flux kstatus succeeds
	// with replicaCount>1) and the Service may route a webhook to any of them —
	// a follower then proxies work-bearing requests to the leader via fwd. The
	// leader's address comes from the lease identity on this same serve port;
	// an old-format identity (no IP, pre-#264 holder during a mixed-version
	// rollout) yields no address and the follower sheds with 503 + Retry-After.
	port := ServePort(*addr)
	fwd := &server.Forward{
		IsLeader:   leader.Load, // pinned true when leader election is disabled
		LeaderAddr: func() string { return tracker.Addr(port) },
		// SelfName/LeaderName close the takeover self-race: during the window
		// after this pod wins the Lease but before IsLeader() flips — and, in a
		// StatefulSet, while the Lease still names a dead predecessor that reused
		// this pod's stable ordinal — the tracked holder's NAME is our own, so
		// the follower serves locally instead of proxying to a stale IP / itself.
		SelfName:   PodName(),
		LeaderName: tracker.Name,
		Secrets:    []string{webhookToken, approvalToken, slackSigningSecret},
		Log:        log,
	}
	srv := server.New(ReadyFunc(cat, CatalogExpected(cfg)), acts, built, pipe, metricsHandler, fwd, log)
	if cz != nil {
		go cz.Run(workCtx, cfg.Investigation.Coalesce.Debounce.Std()/2)
	}
	httpSrv := NewHTTPServer(*addr, srv.Handler())
	// Graceful shutdown: on SIGTERM, stop accepting webhooks, let the in-flight
	// investigation AND any detached Slack or Matrix mention handler (see
	// server.Server.Drain — handleSlackEvent acks and returns before its work is
	// done, so httpSrv.Shutdown alone does not wait for it) finish within a
	// bounded grace (lease still held), then release.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		log.Info("shutdown: stopping intake; draining in-flight investigation")
		// Bounded: an HTTP approval holds its request for as long as the action runs.
		dctx, cancelDrain := context.WithTimeout(context.Background(), drainGracePeriod)
		_ = httpSrv.Shutdown(dctx)
		// Detached mention handlers first: Slack's (srv.Drain) are a direct
		// extension of the HTTP intake httpSrv.Shutdown just stopped; Matrix's
		// (matrixDispatch.Drain, matrixBusyDispatch.Drain) are a direct extension
		// of the /sync long-poll loop, whose dispatched work already runs on a
		// context stripped of cancellation (thread.Dispatcher.Go), so it too
		// survives independently of workCtx. None of these depend on
		// workCtx/the leader lease — unlike the investigation queue — so
		// draining them has no ordering requirement relative to stopWork()
		// below. All five drains share dctx's single deadline rather than
		// getting drainGracePeriod each, so total shutdown time stays bounded
		// the same way it always has.
		//
		// The announcer is drained AFTER those three and that order is required,
		// not cosmetic: every announcement is scheduled BY a mention handler, so
		// the three drains above are exactly the code that can still hand it new
		// work. Drained earlier, it would return while Slack's and Matrix's
		// handlers were still landing knowledge writes, and each of those
		// announcements — for a write already on the forge — would be dropped by
		// a shutdown that looks like it waits. It sits before queue.Drain rather
		// than last because the investigation queue schedules no announcements
		// and can be slow: waiting on it first would spend the shared deadline
		// and hand the announcer an already-expired context, which is the
		// starvation server.Drain's own doc comment describes.
		//
		// Nil-safe: with notify.thread.announce_kb_updates off (the default)
		// there is no announcer, and Drain on a nil one returns immediately.
		srv.Drain(dctx)
		matrixDispatch.Drain(dctx)
		matrixBusyDispatch.Drain(dctx)
		threadResponder.Announcer.Drain(dctx)
		queue.Drain(dctx)
		cancelDrain()
		// After the queue, which gives up on its own goroutine, and before the notifier,
		// which retries a message that fails here. Its own period: dctx may be spent.
		mctx, cancelMissed := context.WithTimeout(context.Background(), missedDrainPeriod)
		missed.Drain(mctx)
		cancelMissed()
		// After the queue: the last investigation may have just failed to deliver.
		nctx, cancelDelivery := context.WithTimeout(context.Background(), deliveryDrainPeriod)
		notifier.Drain(nctx)
		cancelDelivery()
		stopWork() // release the leader lease + stop the queue/watch/coalescer
	}()
	log.Info("runlore serving", "addr", *addr, "leader_election", useLE)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	<-drained // wait for the graceful drain to finish before exiting
	return nil
}

// startClusterWatchers starts the per-cluster GitOps failure watcher and
// debouncer for every watched cluster entry in multi-cluster serve mode.
func startClusterWatchers(
	workCtx context.Context,
	cfg *config.Config,
	sc *servedClusters,
	watchEpoch uint64,
	enq investigate.Enqueuer,
	failureDedup *trigger.Deduper,
	metrics *telemetry.Metrics,
	log *slog.Logger,
) {
	for _, entry := range sc.WatchEntries {
		gp := sc.WatchProviderForEpoch(entry.Name, watchEpoch)
		if gp == nil {
			continue
		}
		deb := BuildFailureDebouncer(cfg, gp, metrics, log)
		src := gitopssrc.New(gp, entry.Name, entry.Environment)
		log.Info("watching gitops failures",
			"cluster", entry.Name,
			"engine", effectiveEngine(entry.Engine(cfg.GitOps)),
			"debounce", cfg.Triggers.GitOpsFailures.DebounceWindow())
		go source.RunWatcher(workCtx, "gitops/"+entry.Name, src, enq, failureDedup, deb, logging.WithCluster(log, entry.Name))
	}
}

// mergeBatch turns a coalesced batch into the one request that stands for it.
func mergeBatch(batch []investigate.Request) investigate.Request {
	rep := batch[0]
	if len(batch) > 1 {
		rep.Message = coalesce.Summarize(batch)
		rep.BatchSummary = rep.Message
		// Preserve the OTHER alerts' distinct workloads so the seed surfaces the
		// storm's full blast radius; batch[0].Message/Workload alone drops them.
		rep.CoalescedWorkloads = coalesce.Constituents(batch)
		rep.BatchKeys = make([]string, 0, len(batch))
		for _, r := range batch {
			rep.BatchKeys = append(rep.BatchKeys, reportKey(r))
		}
	}
	// Record every constituent fingerprint so each alert's resolve webhook
	// matches an open (a single incident stays one fingerprint).
	var fps []string
	for _, r := range batch {
		if r.Fingerprint != "" {
			fps = append(fps, r.Fingerprint)
		}
	}
	rep.Fingerprints = fps
	return rep
}
