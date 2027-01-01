// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/transport"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/httpx"
)

const defaultUserAgent = "runlore"

// Sources holds the external dependencies RestConfig uses to assemble a
// Kubernetes client configuration for a cluster registry entry.
type Sources struct {
	InCluster func() (*rest.Config, error) // defaults to rest.InClusterConfig when nil
	Roles     *RoleCache                   // required for eks entries
	UserAgent string                       // e.g. "runlore/<version>" (default "runlore" when empty)
	Presign   func(aws.Config) Presigner   // defaults to NewSTSPresigner when nil
	Breaker   *Breaker                     // optional outermost transport circuit breaker
}

// RestConfig builds a Kubernetes *rest.Config for the cluster registry entry e
// according to its configured authentication mode. Remote transports refuse
// HTTP redirects so a compromised endpoint cannot steer API calls to metadata
// or link-local services.
func RestConfig(e config.ClusterEntry, s Sources) (*rest.Config, error) {
	var (
		cfg *rest.Config
		err error
	)

	switch e.Auth.Type {
	case config.ClusterAuthInCluster:
		cfg, err = restConfigInCluster(e, s)
	case config.ClusterAuthKubeconfig:
		cfg, err = restConfigFromKubeconfig(e)
		if err == nil {
			cfg.Wrap(noRedirectWrapper(e.Name))
		}
	case config.ClusterAuthEKS:
		cfg, err = restConfigEKS(e, s)
	case config.ClusterAuthBearerTokenFile:
		cfg, err = restConfigBearerTokenFile(e)
	default:
		return nil, fmt.Errorf("cluster %q: unsupported auth type %q", e.Name, e.Auth.Type)
	}
	if err != nil {
		return nil, err
	}

	if e.ProxyURL != "" {
		u, err := url.Parse(e.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("cluster %q: parse proxy_url: %w", e.Name, err)
		}
		if u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("cluster %q: invalid proxy_url %q: scheme and host are required", e.Name, e.ProxyURL)
		}
		cfg.Proxy = http.ProxyURL(u)
	}

	baseUA := strings.TrimSpace(s.UserAgent)
	if baseUA == "" {
		baseUA = defaultUserAgent
	}
	cfg.UserAgent = fmt.Sprintf("%s (cluster %s)", baseUA, e.Name)

	if s.Breaker != nil {
		cfg.Wrap(s.Breaker.Wrap)
	}

	return cfg, nil
}

func restConfigInCluster(e config.ClusterEntry, s Sources) (*rest.Config, error) {
	inCluster := s.InCluster
	if inCluster == nil {
		inCluster = rest.InClusterConfig
	}
	rawCfg, err := inCluster()
	if err != nil {
		return nil, fmt.Errorf("cluster %q: load in-cluster config: %w", e.Name, err)
	}
	if rawCfg == nil {
		return nil, fmt.Errorf("cluster %q: in-cluster config provider returned nil", e.Name)
	}
	return rest.CopyConfig(rawCfg), nil
}

func restConfigFromKubeconfig(e config.ClusterEntry) (*rest.Config, error) {
	path := e.Auth.Kubeconfig.Path
	if path == "" {
		return nil, fmt.Errorf("cluster %q: kubeconfig path is required", e.Name)
	}

	raw, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("cluster %q: load kubeconfig %q: %w", e.Name, path, err)
	}

	ctxName := e.Auth.Kubeconfig.Context
	if ctxName == "" {
		ctxName = raw.CurrentContext
	}
	if ctxName == "" {
		return nil, fmt.Errorf("cluster %q: kubeconfig %q has no current-context and no context configured", e.Name, path)
	}

	ctxObj, ok := raw.Contexts[ctxName]
	if !ok || ctxObj == nil {
		return nil, fmt.Errorf("cluster %q: kubeconfig context %q not found", e.Name, ctxName)
	}

	authInfo, ok := raw.AuthInfos[ctxObj.AuthInfo]
	if !ok || authInfo == nil {
		return nil, fmt.Errorf("cluster %q: kubeconfig context %q references missing user %q", e.Name, ctxName, ctxObj.AuthInfo)
	}
	if authInfo.Exec != nil {
		return nil, fmt.Errorf("cluster %q: kubeconfig context %q uses exec plugin, which is refused", e.Name, ctxName)
	}
	if authInfo.AuthProvider != nil {
		return nil, fmt.Errorf("cluster %q: kubeconfig context %q uses auth-provider, which is refused", e.Name, ctxName)
	}

	clusterObj, ok := raw.Clusters[ctxObj.Cluster]
	if !ok || clusterObj == nil {
		return nil, fmt.Errorf("cluster %q: kubeconfig context %q references missing cluster %q", e.Name, ctxName, ctxObj.Cluster)
	}
	if clusterObj.InsecureSkipTLSVerify {
		return nil, fmt.Errorf("cluster %q: kubeconfig context %q (cluster %q) sets insecure-skip-tls-verify, which is refused", e.Name, ctxName, ctxObj.Cluster)
	}
	if err := validateKubeconfigServerURL(e.Name, ctxName, ctxObj.Cluster, clusterObj.Server); err != nil {
		return nil, err
	}

	cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, ctxName, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("cluster %q: build client config for context %q: %w", e.Name, ctxName, err)
	}
	return cfg, nil
}

func validateKubeconfigServerURL(cluster, ctxName, kcCluster, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("cluster %q: kubeconfig context %q (cluster %q) has invalid server URL: %w", cluster, ctxName, kcCluster, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("cluster %q: kubeconfig context %q (cluster %q) server scheme must be https, got %q", cluster, ctxName, kcCluster, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("cluster %q: kubeconfig context %q (cluster %q) server host must not be empty", cluster, ctxName, kcCluster)
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return fmt.Errorf("cluster %q: kubeconfig context %q (cluster %q) server host %q must be ASCII", cluster, ctxName, kcCluster, host)
		}
	}
	return nil
}

func restConfigEKS(e config.ClusterEntry, s Sources) (*rest.Config, error) {
	if s.Roles == nil {
		return nil, fmt.Errorf("cluster %q: eks auth requires a RoleCache", e.Name)
	}
	if e.Cloud == nil {
		return nil, fmt.Errorf("cluster %q: eks auth requires cloud configuration", e.Name)
	}
	if e.Cloud.RoleARN == "" || e.Cloud.Region == "" || e.Cloud.ClusterName == "" {
		return nil, fmt.Errorf("cluster %q: eks auth requires cloud.role_arn, cloud.region, and cloud.cluster_name", e.Name)
	}

	cfg, err := baseRemoteRestConfig(e)
	if err != nil {
		return nil, err
	}

	presign := s.Presign
	if presign == nil {
		presign = NewSTSPresigner
	}
	awsCfg := s.Roles.Config(e.Cloud.RoleARN, e.Cloud.Region)
	tokSrc := NewEKSTokenSource(presign(awsCfg), e.Cloud.ClusterName, time.Now)

	cfg.Wrap(noRedirectWrapper(e.Name))
	cfg.Wrap(transport.ResettableTokenSourceWrapTransport(tokSrc))
	return cfg, nil
}

func restConfigBearerTokenFile(e config.ClusterEntry) (*rest.Config, error) {
	if e.Auth.TokenFile == "" {
		return nil, fmt.Errorf("cluster %q: bearer_token_file auth requires token_file", e.Name)
	}

	cfg, err := baseRemoteRestConfig(e)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(e.Auth.TokenFile) //nolint:gosec // G304: operator-configured bearer token file path
	if err != nil {
		return nil, fmt.Errorf("cluster %q: open bearer token file %q: %w", e.Name, e.Auth.TokenFile, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("cluster %q: close bearer token file %q: %w", e.Name, e.Auth.TokenFile, err)
	}

	cfg.BearerTokenFile = e.Auth.TokenFile
	cfg.Wrap(noRedirectWrapper(e.Name))
	return cfg, nil
}

func baseRemoteRestConfig(e config.ClusterEntry) (*rest.Config, error) {
	if e.Server == "" {
		return nil, fmt.Errorf("cluster %q: server is required", e.Name)
	}
	if e.CAFile != "" && e.CAData != "" {
		return nil, fmt.Errorf("cluster %q: ca_file and ca_data are mutually exclusive", e.Name)
	}
	if e.CAFile == "" && e.CAData == "" {
		return nil, fmt.Errorf("cluster %q: one of ca_file or ca_data is required", e.Name)
	}

	tlsCfg := rest.TLSClientConfig{
		ServerName: e.TLSServerName,
	}

	if e.CAFile != "" {
		pemBytes, err := os.ReadFile(e.CAFile) //nolint:gosec // G304: operator-configured cluster CA file path
		if err != nil {
			return nil, fmt.Errorf("cluster %q: read ca_file %q: %w", e.Name, e.CAFile, err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("cluster %q: ca_file %q contains no valid PEM certificates", e.Name, e.CAFile)
		}
		tlsCfg.CAFile = e.CAFile
	}

	if e.CAData != "" {
		pemBytes := []byte(e.CAData)
		if !x509.NewCertPool().AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("cluster %q: ca_data contains no valid PEM certificates", e.Name)
		}
		tlsCfg.CAData = pemBytes
	}

	return &rest.Config{
		Host:            e.Server,
		TLSClientConfig: tlsCfg,
	}, nil
}

type noRedirectTransport struct {
	cluster string
	base    http.RoundTripper
}

func noRedirectWrapper(cluster string) transport.WrapperFunc {
	return func(rt http.RoundTripper) http.RoundTripper {
		return &noRedirectTransport{
			cluster: cluster,
			base:    rt,
		}
	}
}

func (t *noRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, httpx.SanitizeURLError(err)
	}
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest && resp.Header.Get("Location") != "" {
		loc := sanitizeRedirectLocation(resp.Header.Get("Location"))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("cluster %q: refusing HTTP %d redirect to %s", t.cluster, resp.StatusCode, loc)
	}
	return resp, nil
}

func (t *noRedirectTransport) WrappedRoundTripper() http.RoundTripper {
	return t.base
}

func sanitizeRedirectLocation(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.Scheme != "" && u.Host != "" {
		return httpx.SanitizeHeader(u.Scheme + "://" + u.Host)
	}
	return "<redacted>"
}
