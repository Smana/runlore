// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"log/slog"
	"strings"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/network/awsvpc"
	"github.com/Smana/runlore/internal/network/gcpfirewall"
	"github.com/Smana/runlore/internal/network/hubble"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/providers/cluster"
	"github.com/Smana/runlore/internal/signalscope"
	"github.com/Smana/runlore/internal/telemetry"
)

// clusterTarget describes one cluster for which BuildClusterScope assembles
// cluster-bound tools and discovery capabilities.
type clusterTarget struct {
	Entry     config.ClusterEntry      // Name "" in single-cluster mode
	Rest      *rest.Config             // nil: no cluster access (no kube-backed tools)
	Network   bool                     // bind cfg.Network (in_cluster entry, or single-cluster mode)
	GitOps    providers.GitOpsProvider // optional pre-built GitOps provider (single-cluster callers)
	GitOpsSet bool                     // true when caller supplied GitOps explicitly (even nil)
}

func singleClusterTarget(restCfg *rest.Config, gp providers.GitOpsProvider) clusterTarget {
	return clusterTarget{
		Entry:     config.ClusterEntry{Auth: config.ClusterAuth{Type: config.ClusterAuthInCluster}},
		Rest:      restCfg,
		Network:   true,
		GitOps:    gp,
		GitOpsSet: true,
	}
}

// effectiveEngine normalizes a configured GitOps engine string ("argocd" passes
// through; anything else defaults to "flux").
func effectiveEngine(engine string) string {
	if engine == "argocd" {
		return "argocd"
	}
	return "flux"
}

// wiredGitopsEngineFor returns the engine reported by gp when it implements
// GitOpsEngineReporter, falling back to effectiveEngine(fallbackEngine).
func wiredGitopsEngineFor(gp providers.GitOpsProvider, fallbackEngine string) string {
	if r, ok := gp.(providers.GitOpsEngineReporter); ok {
		return string(r.GitOpsEngine())
	}
	return effectiveEngine(fallbackEngine)
}

// BuildClusterScope assembles the cluster-bound tools, culprit checker, and kind
// scoper for t, returning both the scope and the GitOps provider wired into it.
func BuildClusterScope(ctx context.Context, cfg *config.Config, t clusterTarget, roles *clusters.RoleCache, metrics *telemetry.Metrics, log *slog.Logger) (investigate.ClusterScope, providers.GitOpsProvider) {
	// metrics is threaded for future per-cluster instrumentation.
	_ = metrics
	log = logging.WithCluster(log, t.Entry.Name)

	engine := effectiveEngine(t.Entry.Engine(cfg.GitOps))
	gp := t.GitOps
	if !t.GitOpsSet && gp == nil && t.Rest != nil {
		dc, err := dynamic.NewForConfig(t.Rest)
		if err != nil {
			log.Warn("dynamic client unavailable; what-changed disabled", "err", err)
		} else {
			gp = BuildGitOpsForEngine(cfg, engine, dc, log)
		}
	}

	var tools []investigate.Tool
	if gp != nil {
		tools = append(tools, investigate.WhatChangedTool{GitOps: gp})
		// Deep read-only GitOps introspection (status/events + dependency tree), when
		// the GitOps provider supports it (both Flux and Argo CD do). Engine comes from
		// the wired provider first, falling back to the entry/config engine.
		if insp, ok := gp.(providers.GitOpsInspector); ok {
			wiredEngine := wiredGitopsEngineFor(gp, engine)
			tools = append(tools,
				investigate.GitOpsStatusTool{Inspector: insp, Engine: wiredEngine},
				investigate.GitOpsTreeTool{Inspector: insp, Engine: wiredEngine},
			)
		}
	}
	if t.Network {
		tools = appendNetworkTool(ctx, cfg, tools, log)
	}

	var kubeReader providers.KubeReader
	var clusterReader *cluster.Reader
	var culprit investigate.CulpritChecker
	if t.Rest != nil {
		if cs, err := kubernetes.NewForConfig(t.Rest); err != nil {
			log.Warn("clientset unavailable; controller_logs disabled", "err", err)
		} else {
			cr := cluster.New(cs)
			kubeReader = cr
			clusterReader = cr
			podLogNS := t.Entry.PodLogNamespacesFor(cfg.Investigation.PodLogNamespaces)
			tools = append(tools, clusterToolsForEngine(cr, engine, podLogNS)...)
			// Recall answers for a resource an entry's cause only affects once the
			// blamed one shows the fault. Set from the concrete reader, so a typed nil
			// never reaches the interface.
			culprit = investigate.KubeCulprit{Kube: cr}
		}
		if sr := buildResourceSpecReaderFromRest(t.Rest, log); sr != nil {
			tools = append(tools, investigate.ResourceSpecTool{Reader: sr}, investigate.ResourceListTool{Lister: sr})
		}
	}

	// Cloud context: control-plane "what changed" and node-health lenses. Opt-in.
	var cloudProvider providers.CloudProvider
	if cloudCfg := t.Entry.CloudFor(cfg.Cloud); cloudCfg != nil && cloudCfg.Provider != "" {
		cloudProvider = wireCloudProviderFor(ctx, *cloudCfg, roles, &tools, log, clusterReader)
	}

	// incident_timeline (P1) fuses timestamped facts from GitOps, cloud, and kube events.
	if gp != nil || cloudProvider != nil || kubeReader != nil {
		tools = append(tools, investigate.IncidentTimelineTool{GitOps: gp, Kube: kubeReader, Cloud: cloudProvider})
		log.Info("incident_timeline enabled", "gitops", gp != nil, "cloud", cloudProvider != nil, "kube", kubeReader != nil)
	}
	// workload_ownership (G4) walks a failing pod's ownerReferences and surfaces drift.
	if ow, ok := kubeReader.(providers.OwnerWalker); ok {
		var insp providers.GitOpsInspector
		if gp != nil {
			insp, _ = gp.(providers.GitOpsInspector)
		}
		tools = append(tools, investigate.WorkloadOwnershipTool{Kube: ow, Inspector: insp})
		log.Info("workload_ownership enabled", "inspector", insp != nil)
	}

	var signals signalscope.Scope
	if t.Entry.Name != "" {
		signals = signalscope.Scope{
			Cluster:     t.Entry.Name,
			Environment: t.Entry.Environment,
			Metrics:     t.Entry.MetricsScope(),
			Logs:        t.Entry.LogsScope(),
		}
	}

	return investigate.ClusterScope{
		Name:        t.Entry.Name,
		Environment: t.Entry.Environment,
		Tools:       tools,
		Culprit:     culprit,
		KindScope:   kindScoperFromTools(tools),
		Signals:     signals,
	}, gp
}

// appendNetworkTool wires the optional network_drops provider (Hubble, AWS VPC Flow
// Logs, or GCP Firewall Logs).
func appendNetworkTool(ctx context.Context, cfg *config.Config, tools []investigate.Tool, log *slog.Logger) []investigate.Tool {
	switch cfg.Network.Provider {
	case config.NetworkHubble:
		if cfg.Network.Hubble.URL != "" {
			tools = append(tools, investigate.NetworkDropsTool{Network: hubble.New(cfg.Network.Hubble.URL, cfg.Network.Hubble.TLS)})
			log.Info("network provider enabled", "provider", config.NetworkHubble, "url", cfg.Network.Hubble.URL, "tls", cfg.Network.Hubble.TLS)
		}
	case config.NetworkAWSVPCFlowLogs:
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
	return tools
}

// buildResourceSpecReaderFromRest builds the discovery-backed spec/list reader from a
// pre-built rest.Config, or nil when dynamic or discovery clients cannot be created.
func buildResourceSpecReaderFromRest(restCfg *rest.Config, log *slog.Logger) providers.ResourceReader {
	dc, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		log.Warn("dynamic client unavailable; resource_spec and list_resources disabled", "err", err)
		return nil
	}
	disco, err := discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		log.Warn("discovery client unavailable; resource_spec and list_resources disabled", "err", err)
		return nil
	}
	return cluster.NewSpecReader(dc, memory.NewMemCacheClient(disco))
}

// mergeLegacyToolOrder combines shared and cluster-scoped tools in the exact legacy
// registration order BuildModelAndTools produced before the shared/scope split:
// gitops -> kb/metrics/logs -> network/k8s/cloud -> source_diff -> timeline/ownership -> mcp.
func mergeLegacyToolOrder(shared, scoped []investigate.Tool) []investigate.Tool {
	var gitopsTools, midCluster, tailCluster []investigate.Tool
	for _, t := range scoped {
		switch t.Name() {
		case "what_changed", "gitops_resource_status", "gitops_tree":
			gitopsTools = append(gitopsTools, t)
		case "incident_timeline", "workload_ownership":
			tailCluster = append(tailCluster, t)
		default:
			midCluster = append(midCluster, t)
		}
	}
	var headShared, sourceDiff, mcpTools []investigate.Tool
	for _, t := range shared {
		switch {
		case t.Name() == "source_diff":
			sourceDiff = append(sourceDiff, t)
		case strings.Contains(t.Name(), "__"):
			mcpTools = append(mcpTools, t)
		default:
			headShared = append(headShared, t)
		}
	}
	out := make([]investigate.Tool, 0, len(shared)+len(scoped))
	out = append(out, gitopsTools...)
	out = append(out, headShared...)
	out = append(out, midCluster...)
	out = append(out, sourceDiff...)
	out = append(out, tailCluster...)
	out = append(out, mcpTools...)
	return out
}
