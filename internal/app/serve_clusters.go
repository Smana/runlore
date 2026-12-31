// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/providers/gitops/argocd"
	"github.com/Smana/runlore/internal/providers/gitops/flux"
	"github.com/Smana/runlore/internal/telemetry"
)

const clusterProbeInterval = 5 * time.Minute

// servedClusters holds the per-cluster scopes, GitOps watch providers, action
// executor, leader-election client, health tracker, circuit breakers, and
// periodic probe clients built for `lore serve`.
type servedClusters struct {
	Scopes         investigate.ClusterScopes
	WatchGitOps    map[string]providers.GitOpsProvider
	WatchEntries   []config.ClusterEntry
	watchFactory   map[string]func(onState func(bool)) providers.GitOpsProvider
	Executor       action.Executor
	ActionsCluster string
	LocalKube      *kubernetes.Clientset
	Health         *clusters.Health
	Breakers       map[string]*clusters.Breaker
	ProbeClients   map[string]kubernetes.Interface
	ProbePerms     map[string][]clusters.Permission
	ProbeFn        func(ctx context.Context, cs kubernetes.Interface, cluster string, need []clusters.Permission) clusters.ProbeResult
}

// ActionsAllowed reports whether cluster-mutating actions are enabled for cluster.
func (sc *servedClusters) ActionsAllowed(cluster string) bool {
	return sc != nil && sc.ActionsCluster != "" && cluster == sc.ActionsCluster
}

// MarkWatchesActive begins a new leadership watch epoch and marks every entry
// in WatchEntries as watched on Health. Call this only on the elected leader
// when watchers start so followers do not emit false-zero
// runlore_cluster_watch_up series.
func (sc *servedClusters) MarkWatchesActive() uint64 {
	if sc == nil || sc.Health == nil {
		return 0
	}
	names := make([]string, len(sc.WatchEntries))
	for i, entry := range sc.WatchEntries {
		names[i] = entry.Name
	}
	return sc.Health.BeginWatches(names...)
}

// MarkWatchesInactive clears watched state when leadership stops so a demoted
// replica stops emitting runlore_cluster_watch_up while on standby.
func (sc *servedClusters) MarkWatchesInactive() {
	if sc == nil || sc.Health == nil {
		return
	}
	sc.Health.ClearWatches()
}

// MarkWatchesInactiveForEpoch clears watched state only if epoch still matches
// the active watch epoch, preventing a late cleanup from an ended leadership
// term from wiping out a newly elected term's watches.
func (sc *servedClusters) MarkWatchesInactiveForEpoch(epoch uint64) {
	if sc == nil || sc.Health == nil {
		return
	}
	sc.Health.ClearWatchesForEpoch(epoch)
}

// WatchProviderForEpoch returns a GitOpsProvider for cluster whose watch health
// callback is bound to epoch, reusing the cluster's dynamic client and differ.
// Late watch callbacks from an ended leadership term are ignored even across
// rapid re-election.
func (sc *servedClusters) WatchProviderForEpoch(cluster string, epoch uint64) providers.GitOpsProvider {
	if sc == nil {
		return nil
	}
	if sc.watchFactory != nil && sc.Health != nil && epoch != 0 {
		if makeProvider := sc.watchFactory[cluster]; makeProvider != nil {
			return makeProvider(sc.Health.WatchCallback(epoch, cluster))
		}
	}
	return sc.WatchGitOps[cluster]
}

func buildServedClusters(ctx context.Context, cfg *config.Config, metrics *telemetry.Metrics, log *slog.Logger) (*servedClusters, error) {
	return buildServedClustersWith(ctx, cfg, clusters.Sources{UserAgent: clusterUserAgent()}, metrics, log)
}

func buildServedClustersWith(ctx context.Context, cfg *config.Config, sourcesBase clusters.Sources, metrics *telemetry.Metrics, log *slog.Logger) (*servedClusters, error) {
	if cfg == nil {
		return nil, errors.New("config is nil")
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	if !cfg.Clusters.Enabled() {
		return buildSingleServedCluster(ctx, cfg, metrics, log), nil
	}

	// LocalKube is used solely for leader election; unavailability outside a
	// cluster is never fatal.
	var localKube *kubernetes.Clientset
	if localRest, err := RestConfig(); err != nil {
		log.Warn("no kube client; leader election disabled", "err", err)
	} else if cs, cerr := kubernetes.NewForConfig(localRest); cerr != nil {
		log.Warn("clientset unavailable; leader election disabled", "err", cerr)
	} else {
		localKube = cs
	}

	roles := sourcesBase.Roles
	if roles == nil {
		var err error
		roles, err = newRoleCacheIfNeeded(ctx, cfg.Clusters.Registry, cfg.Cloud)
		if err != nil {
			return nil, err
		}
	}

	sources := sourcesBase
	sources.Roles = roles
	if sources.UserAgent == "" {
		sources.UserAgent = clusterUserAgent()
	}
	// Base rest.Config stays unwrapped so probes, watches, and actions bypass
	// the investigation-tool circuit breaker.
	sources.Breaker = nil

	names := make([]string, len(cfg.Clusters.Registry))
	for i, entry := range cfg.Clusters.Registry {
		names[i] = entry.Name
	}
	health := clusters.NewHealth(names)

	sc := &servedClusters{
		Scopes:       make(investigate.ClusterScopes, len(cfg.Clusters.Registry)),
		WatchGitOps:  make(map[string]providers.GitOpsProvider),
		watchFactory: make(map[string]func(onState func(bool)) providers.GitOpsProvider),
		LocalKube:    localKube,
		Health:       health,
		Breakers:     make(map[string]*clusters.Breaker, len(cfg.Clusters.Registry)),
		ProbeClients: make(map[string]kubernetes.Interface, len(cfg.Clusters.Registry)),
		ProbePerms:   make(map[string][]clusters.Permission, len(cfg.Clusters.Registry)),
		ProbeFn:      clusters.Probe,
	}

	for _, entry := range cfg.Clusters.Registry {
		baseRest, err := clusters.RestConfig(entry, sources)
		if err != nil {
			return nil, err
		}

		breaker := clusters.NewBreaker(entry.Name, time.Now)
		sc.Breakers[entry.Name] = breaker

		// Wrap ONLY the investigation-tool config copy with the circuit breaker.
		toolRest := rest.CopyConfig(baseRest)
		toolRest.Wrap(breaker.Wrap)

		engine := effectiveEngine(entry.Engine(cfg.GitOps))
		scope, _ := BuildClusterScope(ctx, cfg, clusterTarget{
			Entry:   entry,
			Rest:    toolRest,
			Network: entry.Auth.Type == config.ClusterAuthInCluster,
		}, roles, metrics, log)
		sc.Scopes[entry.Name] = scope

		// Probe client uses an unwrapped copy of baseRest with a per-request timeout
		// (never set on baseRest so long-lived GitOps watches are not aborted).
		probeRest := rest.CopyConfig(baseRest)
		if probeRest.Timeout == 0 {
			probeRest.Timeout = clusterProbeTimeout
		}
		probeClient, err := kubernetes.NewForConfig(probeRest)
		if err != nil {
			return nil, fmt.Errorf("cluster %q: build probe client: %w", entry.Name, err)
		}
		sc.ProbeClients[entry.Name] = probeClient
		sc.ProbePerms[entry.Name] = clusters.RequiredPermissions(engine, clusterProbeLogNamespaces(cfg, entry, engine))

		if entryWatchEnabled(cfg, entry) {
			dc, err := dynamic.NewForConfig(baseRest)
			if err != nil {
				return nil, fmt.Errorf("cluster %q: build watch dynamic client: %w", entry.Name, err)
			}
			clusterName := entry.Name
			clusterLog := logging.WithCluster(log, clusterName)
			differ := buildGitOpsDiffer(cfg, clusterLog)
			eng := effectiveEngine(engine)
			clusterLog.Info("gitops engine", "engine", eng)
			makeProvider := func(onState func(bool)) providers.GitOpsProvider {
				if eng == "argocd" {
					return argocd.New(argocd.NewDynamicReaderWithWatchState(dc, onState), differ)
				}
				return flux.New(flux.NewDynamicReaderWithWatchState(dc, onState), differ)
			}
			sc.WatchGitOps[clusterName] = makeProvider(func(up bool) { health.SetWatch(clusterName, up) })
			sc.watchFactory[clusterName] = makeProvider
			sc.WatchEntries = append(sc.WatchEntries, entry)
		}

		if entry.Actions.Enabled {
			sc.ActionsCluster = entry.Name
			dc, err := dynamic.NewForConfig(baseRest)
			if err != nil {
				return nil, fmt.Errorf("cluster %q: build action executor dynamic client: %w", entry.Name, err)
			}
			sc.Executor = BuildExecutorForEngine(engine, dc)
		}
	}

	return sc, nil
}

func buildSingleServedCluster(ctx context.Context, cfg *config.Config, metrics *telemetry.Metrics, log *slog.Logger) *servedClusters {
	var (
		restCfg   *rest.Config
		gp        providers.GitOpsProvider
		exec      action.Executor
		localKube *kubernetes.Clientset
	)
	if rc, err := RestConfig(); err != nil {
		log.Warn("no kube client; GitOps features + leader election disabled", "err", err)
	} else {
		restCfg = rc
		if dc, derr := dynamic.NewForConfig(rc); derr != nil {
			log.Warn("dynamic client unavailable; GitOps features disabled", "err", derr)
		} else {
			gp = BuildGitOps(cfg, dc, log)
			exec = BuildExecutor(cfg, dc)
		}
		if cs, cerr := kubernetes.NewForConfig(rc); cerr != nil {
			log.Warn("clientset unavailable; leader election disabled", "err", cerr)
		} else {
			localKube = cs
		}
	}

	scope, _ := BuildClusterScope(ctx, cfg, singleClusterTarget(restCfg, gp), nil, metrics, log)
	watchGitOps := make(map[string]providers.GitOpsProvider)
	if gp != nil {
		watchGitOps[""] = gp
	}
	return &servedClusters{
		Scopes:      investigate.SingleScope(scope),
		WatchGitOps: watchGitOps,
		Executor:    exec,
		LocalKube:   localKube,
	}
}

func gitopsSourceEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	node, ok := cfg.Sources["gitops"]
	if !ok {
		return false
	}
	var s struct {
		Enabled bool `yaml:"enabled"`
	}
	if err := node.Decode(&s); err != nil {
		return false
	}
	return s.Enabled
}

func entryWatchEnabled(cfg *config.Config, entry config.ClusterEntry) bool {
	if entry.GitOps.Watch != nil {
		return *entry.GitOps.Watch
	}
	return gitopsSourceEnabled(cfg)
}

type clusterProbeLogState struct {
	seen    bool
	up      bool
	missing []string
}

// runProbes probes every configured cluster immediately and then every interval
// until ctx is cancelled. It updates sc.Health, resets a cluster's circuit
// breaker on a healthy probe, and logs state transitions without ever affecting
// pod readiness.
func runProbes(ctx context.Context, sc *servedClusters, every time.Duration, log *slog.Logger) {
	if sc == nil || len(sc.ProbeClients) == 0 {
		return
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if every <= 0 {
		every = clusterProbeInterval
	}
	probeFn := sc.ProbeFn
	if probeFn == nil {
		probeFn = clusters.Probe
	}

	names := slices.Sorted(maps.Keys(sc.ProbeClients))
	var stateMu sync.Mutex
	prev := make(map[string]clusterProbeLogState, len(names))

	runOnce := func() {
		if ctx.Err() != nil {
			return
		}
		var wg sync.WaitGroup
		for _, name := range names {
			cs := sc.ProbeClients[name]
			need := sc.ProbePerms[name]
			wg.Add(1)
			go func(cluster string, client kubernetes.Interface, perms []clusters.Permission) {
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
				defer cancel()

				res := probeFn(pctx, client, cluster, perms)
				if res.Err != nil && ctx.Err() != nil {
					return
				}
				if res.Cluster == "" {
					res.Cluster = cluster
				}

				sc.Health.SetProbe(res)
				up := res.Reachable && res.Err == nil
				if up {
					if b := sc.Breakers[cluster]; b != nil {
						b.Reset()
					}
				}

				missing := make([]string, len(res.Missing))
				for i, p := range res.Missing {
					missing[i] = p.String()
				}

				stateMu.Lock()
				old := prev[cluster]
				changed := !old.seen || old.up != up || !slices.Equal(old.missing, missing)
				if changed {
					prev[cluster] = clusterProbeLogState{
						seen:    true,
						up:      up,
						missing: missing,
					}
				}
				stateMu.Unlock()

				if changed {
					if res.Err != nil {
						log.Info("cluster state", "cluster", cluster, "up", up, "missing", missing, "err", res.Err)
					} else {
						log.Info("cluster state", "cluster", cluster, "up", up, "missing", missing)
					}
				}
			}(name, cs, need)
		}
		wg.Wait()
	}

	runOnce()

	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}
