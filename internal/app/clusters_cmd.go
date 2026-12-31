// SPDX-License-Identifier: Apache-2.0

package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"k8s.io/client-go/kubernetes"

	"github.com/Smana/runlore/internal/clusters"
	"github.com/Smana/runlore/internal/config"
)

const clusterProbeTimeout = 10 * time.Second

// ErrClustersUnhealthy is returned by RunClusters when --exit-code is set and
// at least one registered cluster is unreachable or missing required permissions.
var ErrClustersUnhealthy = errors.New("one or more clusters are unreachable or missing required permissions")

func clusterUserAgent() string {
	return "runlore"
}

// resolveCLICluster resolves a --cluster flag against cfg.Clusters.Registry and
// rejects combining --cluster with --kube-context.
func resolveCLICluster(cfg *config.Config, name, kubeContext string) (config.ClusterEntry, error) {
	if name != "" && kubeContext != "" {
		return config.ClusterEntry{}, errors.New("--cluster and --kube-context cannot be combined")
	}
	if cfg == nil || !cfg.Clusters.Enabled() {
		return config.ClusterEntry{}, errors.New("--cluster needs a clusters.registry in the config")
	}
	if entry, ok := cfg.Clusters.Entry(name); ok {
		return entry, nil
	}
	names := make([]string, len(cfg.Clusters.Registry))
	for i, e := range cfg.Clusters.Registry {
		names[i] = e.Name
	}
	return config.ClusterEntry{}, fmt.Errorf("cluster %q is not in clusters.registry (registered: %s)", name, strings.Join(names, ", "))
}

// newRoleCacheIfNeeded loads the default AWS SDK config and returns a shared
// RoleCache only when at least one cluster entry needs AWS role assumption for
// EKS authentication or cloud-provider access.
func newRoleCacheIfNeeded(ctx context.Context, entries []config.ClusterEntry, topCloud config.Cloud) (*clusters.RoleCache, error) {
	return buildRoleCacheIfNeeded(ctx, entries, topCloud, true)
}

// newAuthRoleCacheIfNeeded loads the default AWS SDK config and returns a shared
// RoleCache only when at least one cluster entry uses EKS authentication.
func newAuthRoleCacheIfNeeded(ctx context.Context, entries []config.ClusterEntry) (*clusters.RoleCache, error) {
	return buildRoleCacheIfNeeded(ctx, entries, config.Cloud{}, false)
}

func buildRoleCacheIfNeeded(ctx context.Context, entries []config.ClusterEntry, topCloud config.Cloud, includeCloud bool) (*clusters.RoleCache, error) {
	needed := false
	for _, e := range entries {
		if e.Auth.Type == config.ClusterAuthEKS {
			needed = true
			break
		}
		if includeCloud {
			if c := e.CloudFor(topCloud); c != nil && c.RoleARN != "" {
				needed = true
				break
			}
		}
	}
	if !needed {
		return nil, nil
	}
	// Never pass httpx.SecureClient here: blocking 169.254.0.0/16 breaks
	// EKS Pod Identity (169.254.170.23).
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS default config: %w", err)
	}
	return clusters.NewRoleCache(awsCfg, clusters.SessionName(PodName()), nil), nil
}

func clusterProbeLogNamespaces(cfg *config.Config, entry config.ClusterEntry, engine string) []string {
	var global []string
	if cfg != nil {
		global = cfg.Investigation.PodLogNamespaces
	}
	ns := entry.PodLogNamespacesFor(global)
	if ns != nil && len(ns) == 0 {
		return nil
	}
	if len(ns) > 0 {
		return ns
	}
	if effectiveEngine(engine) == "argocd" {
		return []string{"argocd"}
	}
	return []string{"flux-system"}
}

// RunClusters probes every cluster registered in clusters.registry concurrently
// for reachability and required RBAC permissions and prints a table or JSON report.
func RunClusters(args []string) error {
	return runClustersWith(args, clusters.Sources{UserAgent: clusterUserAgent()}, os.Stdout)
}

func runClustersWith(args []string, sourcesBase clusters.Sources, out io.Writer) error {
	fs := flag.NewFlagSet("clusters", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config file")
	jsonOut := fs.Bool("json", false, "emit cluster probe results as JSON on stdout")
	exitCode := fs.Bool("exit-code", false, "exit non-zero if any registered cluster is unreachable or missing permissions")

	restArgs, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(restArgs) > 0 {
		return fmt.Errorf("clusters takes no positional arguments, got %q", strings.Join(restArgs, " "))
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if !cfg.Clusters.Enabled() {
		if *jsonOut {
			return renderClusters(out, nil, nil, true)
		}
		_, err = fmt.Fprintln(out, "No clusters registered (clusters.registry is empty; single-cluster mode).")
		return err
	}

	ctx := context.Background()
	entries := cfg.Clusters.Registry
	sources := sourcesBase
	if sources.Roles == nil {
		roles, err := newAuthRoleCacheIfNeeded(ctx, entries)
		if err != nil {
			return err
		}
		sources.Roles = roles
	}
	if sources.UserAgent == "" {
		sources.UserAgent = clusterUserAgent()
	}

	rows := make([]clusters.ProbeResult, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Add(1)
		go func(idx int, entry config.ClusterEntry) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
			defer cancel()

			restCfg, err := clusters.RestConfig(entry, sources)
			if err != nil {
				rows[idx] = clusters.ProbeResult{Cluster: entry.Name, Reachable: false, Err: err}
				return
			}
			if restCfg.Timeout == 0 {
				restCfg.Timeout = clusterProbeTimeout
			}
			cs, err := kubernetes.NewForConfig(restCfg)
			if err != nil {
				rows[idx] = clusters.ProbeResult{Cluster: entry.Name, Reachable: false, Err: err}
				return
			}
			engine := effectiveEngine(entry.Engine(cfg.GitOps))
			need := clusters.RequiredPermissions(engine, clusterProbeLogNamespaces(cfg, entry, engine))
			rows[idx] = clusters.Probe(pctx, cs, entry.Name, need)
		}(i, e)
	}
	wg.Wait()

	if err := renderClusters(out, rows, entries, *jsonOut); err != nil {
		return err
	}
	return clustersExitError(rows, *exitCode)
}

func clustersExitError(rows []clusters.ProbeResult, exitCode bool) error {
	if !exitCode {
		return nil
	}
	for _, r := range rows {
		if !r.Reachable || len(r.Missing) > 0 {
			return ErrClustersUnhealthy
		}
	}
	return nil
}

type clusterProbeRowJSON struct {
	Cluster     string   `json:"cluster"`
	Environment string   `json:"environment"`
	Auth        string   `json:"auth"`
	Reachable   bool     `json:"reachable"`
	Version     string   `json:"version"`
	Missing     []string `json:"missing"`
	Error       string   `json:"error,omitempty"`
}

func renderClusters(w io.Writer, rows []clusters.ProbeResult, entries []config.ClusterEntry, jsonOut bool) error {
	entryByName := make(map[string]config.ClusterEntry, len(entries))
	for _, e := range entries {
		entryByName[e.Name] = e
	}

	if jsonOut {
		out := make([]clusterProbeRowJSON, 0, len(rows))
		for i, r := range rows {
			entry, ok := entryByName[r.Cluster]
			if !ok && i < len(entries) {
				entry = entries[i]
			}
			missing := make([]string, len(r.Missing))
			for j, p := range r.Missing {
				missing[j] = p.String()
			}
			var errStr string
			if r.Err != nil {
				errStr = r.Err.Error()
			}
			out = append(out, clusterProbeRowJSON{
				Cluster:     cmp.Or(r.Cluster, entry.Name),
				Environment: entry.Environment,
				Auth:        entry.Auth.Type,
				Reachable:   r.Reachable,
				Version:     r.Version,
				Missing:     missing,
				Error:       errStr,
			})
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fmt.Errorf("encode clusters JSON: %w", err)
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "CLUSTER\tENVIRONMENT\tAUTH\tREACHABLE\tMISSING"); err != nil {
		return err
	}
	for i, r := range rows {
		entry, ok := entryByName[r.Cluster]
		if !ok && i < len(entries) {
			entry = entries[i]
		}
		reachable := "no"
		switch {
		case r.Reachable:
			reachable = "yes"
		case r.Err != nil:
			reachable = fmt.Sprintf("no (%s)", strings.Join(strings.Fields(r.Err.Error()), " "))
		}
		missing := "-"
		if len(r.Missing) > 0 {
			parts := make([]string, len(r.Missing))
			for j, p := range r.Missing {
				parts[j] = p.String()
			}
			missing = strings.Join(parts, ", ")
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			cmp.Or(r.Cluster, entry.Name),
			entry.Environment,
			entry.Auth.Type,
			reachable,
			missing,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}
