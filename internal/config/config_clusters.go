// SPDX-License-Identifier: Apache-2.0

package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Cluster authentication modes for config.clusters.registry[].auth.type.
const (
	// ClusterAuthInCluster authenticates with the pod's ServiceAccount token.
	ClusterAuthInCluster = "in_cluster"
	// ClusterAuthEKS authenticates with an in-process presigned STS EKS token.
	ClusterAuthEKS = "eks"
	// ClusterAuthBearerTokenFile authenticates with a mounted bearer token file.
	ClusterAuthBearerTokenFile = "bearer_token_file"
	// ClusterAuthKubeconfig authenticates from a mounted kubeconfig file without exec plugins.
	ClusterAuthKubeconfig = "kubeconfig"
)

// clusterNameRE is the exact pattern an entry name must match (DNS/label safe, 1–63 chars).
var clusterNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// Clusters configures multi-cluster investigation routing and per-cluster access.
// An empty Registry keeps single-cluster mode unchanged.
type Clusters struct {
	ClusterLabels            []string       `yaml:"cluster_labels"`
	MaxInvestigationsPerHour int            `yaml:"max_investigations_per_hour"`
	Registry                 []ClusterEntry `yaml:"registry"`
}

// Enabled reports whether multi-cluster mode is active (at least one entry is registered).
func (c Clusters) Enabled() bool { return len(c.Registry) > 0 }

// Labels returns the ordered list of alert label names consulted to identify the cluster,
// defaulting to ["cluster"] when ClusterLabels is empty.
func (c Clusters) Labels() []string {
	if len(c.ClusterLabels) == 0 {
		return []string{"cluster"}
	}
	return slices.Clone(c.ClusterLabels)
}

// Entry looks up a registered cluster by exact name.
func (c Clusters) Entry(name string) (ClusterEntry, bool) {
	for _, e := range c.Registry {
		if e.Name == name {
			return e, true
		}
	}
	return ClusterEntry{}, false
}

// ClusterEntry describes one Kubernetes cluster RunLore can investigate.
type ClusterEntry struct {
	Name          string             `yaml:"name"`
	Environment   string             `yaml:"environment"`
	Server        string             `yaml:"server"`
	TLSServerName string             `yaml:"tls_server_name"`
	CAFile        string             `yaml:"ca_file"`
	CAData        string             `yaml:"ca_data"`
	ProxyURL      string             `yaml:"proxy_url"`
	Auth          ClusterAuth        `yaml:"auth"`
	Cloud         *Cloud             `yaml:"cloud"`
	GitOps        ClusterGitOps      `yaml:"gitops"`
	Scope         ClusterScopeLabels `yaml:"scope"`
	Actions       ClusterActions     `yaml:"actions"`
	// PodLogNamespaces overrides investigation.pod_log_namespaces for this cluster:
	//   - nil / omitted / YAML null: inherit investigation.pod_log_namespaces.
	//   - non-nil list (e.g. [payments, flux-system]): strictly those namespaces
	//     for this cluster (the incident namespace is NOT implicitly added).
	//   - [] (non-nil empty): disable pod_logs completely on this cluster.
	PodLogNamespaces         []string `yaml:"pod_log_namespaces"`
	MaxInvestigationsPerHour int      `yaml:"max_investigations_per_hour"`
}

// ClusterAuth configures how RunLore authenticates to a cluster's Kubernetes API.
type ClusterAuth struct {
	Type       string            `yaml:"type"`
	TokenFile  string            `yaml:"token_file"`
	Kubeconfig ClusterKubeconfig `yaml:"kubeconfig"`
}

// ClusterKubeconfig locates a mounted kubeconfig file and optional context name.
type ClusterKubeconfig struct {
	Path    string `yaml:"path"`
	Context string `yaml:"context"`
}

// ClusterGitOps overrides GitOps settings for a single cluster entry.
type ClusterGitOps struct {
	Engine string `yaml:"engine"`
	Watch  *bool  `yaml:"watch"`
}

// ClusterScopeLabels maps metrics and logs selector labels used to scope queries to a cluster.
type ClusterScopeLabels struct {
	Metrics map[string]string `yaml:"metrics"`
	Logs    map[string]string `yaml:"logs"`
}

// ClusterActions controls whether cluster-mutating actions may target a cluster entry.
type ClusterActions struct {
	Enabled bool `yaml:"enabled"`
}

// MetricsScope returns a copy of the metrics scope labels for this cluster,
// defaulting to {"cluster": e.Name} when unset.
func (e ClusterEntry) MetricsScope() map[string]string {
	if len(e.Scope.Metrics) == 0 {
		return map[string]string{"cluster": e.Name}
	}
	return maps.Clone(e.Scope.Metrics)
}

// LogsScope returns a copy of the logs scope labels for this cluster,
// defaulting to {"cluster": e.Name} when unset.
func (e ClusterEntry) LogsScope() map[string]string {
	if len(e.Scope.Logs) == 0 {
		return map[string]string{"cluster": e.Name}
	}
	return maps.Clone(e.Scope.Logs)
}

// CloudFor returns the effective cloud configuration for this cluster entry:
// a copy of e.Cloud when explicitly set with a non-empty Provider (nil if
// e.Cloud is set with an empty Provider, explicitly disabling cloud tools),
// or a copy of top for an in_cluster entry when top.Provider is non-empty.
// Returns nil when cloud tools are disabled for the entry.
func (e ClusterEntry) CloudFor(top Cloud) *Cloud {
	if e.Cloud != nil {
		if e.Cloud.Provider == "" {
			return nil
		}
		cp := *e.Cloud
		cp.CloudTrail.ExcludeEventNames = slices.Clone(cp.CloudTrail.ExcludeEventNames)
		cp.CloudTrail.ExcludePrincipals = slices.Clone(cp.CloudTrail.ExcludePrincipals)
		return &cp
	}
	if e.Auth.Type == ClusterAuthInCluster && top.Provider != "" {
		cp := top
		cp.CloudTrail.ExcludeEventNames = slices.Clone(cp.CloudTrail.ExcludeEventNames)
		cp.CloudTrail.ExcludePrincipals = slices.Clone(cp.CloudTrail.ExcludePrincipals)
		return &cp
	}
	return nil
}

// Engine returns the GitOps engine for this cluster, falling back to top.Engine.
func (e ClusterEntry) Engine(top GitOps) string {
	return cmp.Or(e.GitOps.Engine, top.Engine)
}

// Cap returns the per-hour investigation cap for this cluster, falling back
// to the registry default c.MaxInvestigationsPerHour.
func (e ClusterEntry) Cap(c Clusters) int {
	return cmp.Or(e.MaxInvestigationsPerHour, c.MaxInvestigationsPerHour)
}

// PodLogNamespacesFor returns the effective pod_logs namespace allowlist for
// this cluster entry:
//   - when e.PodLogNamespaces is non-nil, a defensive non-nil clone of it
//     (preserving an explicit empty []string{} that disables pod_logs on this
//     cluster);
//   - otherwise when global is non-nil, a defensive non-nil clone of global
//     (preserving an explicit empty []string{});
//   - otherwise nil (fall back to the incident's own namespace only).
func (e ClusterEntry) PodLogNamespacesFor(global []string) []string {
	if e.PodLogNamespaces != nil {
		return slices.Clone(e.PodLogNamespaces)
	}
	if global != nil {
		return slices.Clone(global)
	}
	return nil
}

// validateClusters checks every invariant of the clusters registry block.
// Enum values (auth.type, cloud.provider, gitops.engine) and non-negative caps
// are enforced by Rules(); this method does not duplicate those checks so
// Config.Validate's refused-path deduplication cannot swallow joined errors.
func (c *Config) validateClusters() error {
	var errs []error
	for i, lbl := range c.Clusters.ClusterLabels {
		if strings.TrimSpace(lbl) == "" {
			errs = append(errs, fmt.Errorf("clusters.cluster_labels[%d]: label name must not be empty", i))
		}
	}
	if len(c.Clusters.Registry) == 0 {
		return errors.Join(errs...)
	}

	seenNames := make(map[string]bool, len(c.Clusters.Registry))
	inClusterCount := 0
	for i, e := range c.Clusters.Registry {
		prefix := fmt.Sprintf("clusters.registry[%d]", i)
		errs = append(errs, validateClusterEntry(prefix, e, seenNames, &inClusterCount)...)
	}
	return errors.Join(errs...)
}

func validateClusterEntry(prefix string, e ClusterEntry, seenNames map[string]bool, inClusterCount *int) []error {
	var errs []error

	switch {
	case !clusterNameRE.MatchString(e.Name):
		errs = append(errs, fmt.Errorf("%s.name %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$", prefix, e.Name))
	case seenNames[e.Name]:
		errs = append(errs, fmt.Errorf("%s.name: duplicate cluster name %q", prefix, e.Name))
	default:
		seenNames[e.Name] = true
	}

	if strings.TrimSpace(e.Environment) == "" {
		errs = append(errs, fmt.Errorf("%s.environment is required", prefix))
	}

	hasCAFile := strings.TrimSpace(e.CAFile) != ""
	hasCAData := strings.TrimSpace(e.CAData) != ""
	if hasCAFile && hasCAData {
		errs = append(errs, fmt.Errorf("%s: ca_file and ca_data are mutually exclusive", prefix))
	}

	errs = append(errs, validateClusterAuth(prefix, e, hasCAFile, hasCAData, inClusterCount)...)

	if e.Auth.Type != ClusterAuthInCluster && strings.TrimSpace(e.ProxyURL) != "" {
		if err := validateClusterProxyURL(prefix+".proxy_url", e.ProxyURL); err != nil {
			errs = append(errs, err)
		}
	}

	if e.Actions.Enabled && e.Auth.Type != ClusterAuthInCluster {
		errs = append(errs, fmt.Errorf("%s.actions.enabled is only allowed on an in_cluster entry", prefix))
	}

	if e.Cloud != nil {
		if err := validateCloudAt(prefix+".", *e.Cloud); err != nil {
			errs = append(errs, err)
		}
	}

	errs = append(errs, validateScopeLabels(prefix+".scope.metrics", e.Scope.Metrics)...)
	errs = append(errs, validateScopeLabels(prefix+".scope.logs", e.Scope.Logs)...)

	if err := validatePodLogNamespaces(prefix+".pod_log_namespaces", e.PodLogNamespaces); err != nil {
		errs = append(errs, err)
	}

	return errs
}

func validateClusterAuth(prefix string, e ClusterEntry, hasCAFile, hasCAData bool, inClusterCount *int) []error {
	var errs []error
	hasServer := strings.TrimSpace(e.Server) != ""

	switch e.Auth.Type {
	case "":
		errs = append(errs, fmt.Errorf("%s.auth.type is required", prefix))
		if hasServer {
			if err := validateClusterServerURL(prefix+".server", e.Server); err != nil {
				errs = append(errs, err)
			}
		}
	case ClusterAuthInCluster:
		*inClusterCount++
		if *inClusterCount > 1 {
			errs = append(errs, fmt.Errorf("%s: at most one in_cluster entry is allowed", prefix))
		}
		if hasServer {
			errs = append(errs, fmt.Errorf("%s.server must not be set for in_cluster auth", prefix))
		}
		if hasCAFile {
			errs = append(errs, fmt.Errorf("%s.ca_file must not be set for in_cluster auth", prefix))
		}
		if hasCAData {
			errs = append(errs, fmt.Errorf("%s.ca_data must not be set for in_cluster auth", prefix))
		}
		if strings.TrimSpace(e.TLSServerName) != "" {
			errs = append(errs, fmt.Errorf("%s.tls_server_name must not be set for in_cluster auth", prefix))
		}
		if strings.TrimSpace(e.ProxyURL) != "" {
			errs = append(errs, fmt.Errorf("%s.proxy_url must not be set for in_cluster auth", prefix))
		}
	case ClusterAuthEKS:
		if !hasServer {
			errs = append(errs, fmt.Errorf("%s.server is required for eks auth", prefix))
		} else if err := validateClusterServerURL(prefix+".server", e.Server); err != nil {
			errs = append(errs, err)
		}
		if !hasCAFile && !hasCAData {
			errs = append(errs, fmt.Errorf("%s: one of ca_file or ca_data is required for eks auth", prefix))
		}
		var cl Cloud
		if e.Cloud != nil {
			cl = *e.Cloud
		}
		// Only report empty or known non-AWS providers; unknown values are already refused by Rules().
		if cl.Provider == "" || cl.Provider == CloudGCP {
			errs = append(errs, fmt.Errorf("%s.cloud.provider must be %q for eks auth", prefix, CloudAWS))
		}
		if strings.TrimSpace(cl.Region) == "" {
			errs = append(errs, fmt.Errorf("%s.cloud.region is required for eks auth", prefix))
		}
		if strings.TrimSpace(cl.ClusterName) == "" {
			errs = append(errs, fmt.Errorf("%s.cloud.cluster_name is required for eks auth", prefix))
		}
		if strings.TrimSpace(cl.RoleARN) == "" {
			errs = append(errs, fmt.Errorf("%s.cloud.role_arn is required for eks auth", prefix))
		}
	case ClusterAuthBearerTokenFile:
		if !hasServer {
			errs = append(errs, fmt.Errorf("%s.server is required for bearer_token_file auth", prefix))
		} else if err := validateClusterServerURL(prefix+".server", e.Server); err != nil {
			errs = append(errs, err)
		}
		if !hasCAFile && !hasCAData {
			errs = append(errs, fmt.Errorf("%s: one of ca_file or ca_data is required for bearer_token_file auth", prefix))
		}
		if strings.TrimSpace(e.Auth.TokenFile) == "" {
			errs = append(errs, fmt.Errorf("%s.auth.token_file is required for bearer_token_file auth", prefix))
		}
	case ClusterAuthKubeconfig:
		if strings.TrimSpace(e.Auth.Kubeconfig.Path) == "" {
			errs = append(errs, fmt.Errorf("%s.auth.kubeconfig.path is required for kubeconfig auth", prefix))
		}
		if hasServer {
			errs = append(errs, fmt.Errorf("%s.server must not be set for kubeconfig auth", prefix))
		}
		if hasCAFile {
			errs = append(errs, fmt.Errorf("%s.ca_file must not be set for kubeconfig auth", prefix))
		}
		if hasCAData {
			errs = append(errs, fmt.Errorf("%s.ca_data must not be set for kubeconfig auth", prefix))
		}
		if strings.TrimSpace(e.TLSServerName) != "" {
			errs = append(errs, fmt.Errorf("%s.tls_server_name must not be set for kubeconfig auth", prefix))
		}
	default:
		// Unknown non-empty auth.type is already rejected by Rules().
		if hasServer {
			if err := validateClusterServerURL(prefix+".server", e.Server); err != nil {
				errs = append(errs, err)
			}
		}
	}

	if e.Auth.Type != "" && e.Auth.Type != ClusterAuthBearerTokenFile && strings.TrimSpace(e.Auth.TokenFile) != "" {
		errs = append(errs, fmt.Errorf("%s.auth.token_file must not be set for %s auth", prefix, e.Auth.Type))
	}
	if e.Auth.Type != "" && e.Auth.Type != ClusterAuthKubeconfig {
		if strings.TrimSpace(e.Auth.Kubeconfig.Path) != "" {
			errs = append(errs, fmt.Errorf("%s.auth.kubeconfig.path must not be set for %s auth", prefix, e.Auth.Type))
		}
		if strings.TrimSpace(e.Auth.Kubeconfig.Context) != "" {
			errs = append(errs, fmt.Errorf("%s.auth.kubeconfig.context must not be set for %s auth", prefix, e.Auth.Type))
		}
	}

	return errs
}

func validateClusterServerURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: invalid URL: %w", field, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%s: scheme must be https, got %q", field, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("%s: host must not be empty", field)
	}
	if !asciiHost(host) {
		return fmt.Errorf("%s: host %q must be ASCII (use punycode if needed)", field, host)
	}
	if u.User != nil {
		return fmt.Errorf("%s: URL must not contain userinfo", field)
	}
	return nil
}

func validateClusterProxyURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: invalid URL: %w", field, err)
	}
	switch u.Scheme {
	case "http", "https", "socks5":
	default:
		return fmt.Errorf("%s: scheme must be http, https, or socks5, got %q", field, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("%s: host must not be empty", field)
	}
	if !asciiHost(host) {
		return fmt.Errorf("%s: host %q must be ASCII (use punycode if needed)", field, host)
	}
	if u.User != nil {
		return fmt.Errorf("%s: URL must not contain userinfo", field)
	}
	return nil
}

func validateScopeLabels(prefix string, labels map[string]string) []error {
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		if strings.TrimSpace(k) == "" {
			errs = append(errs, fmt.Errorf("%s: label key must not be empty", prefix))
			continue
		}
		if strings.TrimSpace(labels[k]) == "" {
			errs = append(errs, fmt.Errorf("%s.%s: label value must not be empty", prefix, k))
		}
	}
	return errs
}
