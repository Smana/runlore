// SPDX-License-Identifier: Apache-2.0

package config

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const validEKSClusterYAML = `clusters:
  cluster_labels: [target_cluster, cluster]
  max_investigations_per_hour: 10
  registry:
    - name: prod-a
      environment: production
      server: https://prod-a-api.egress.svc.cluster.local:443
      tls_server_name: prod-a-api.example.net
      ca_file: /etc/runlore/clusters/prod-a.crt
      auth:
        type: eks
      cloud:
        provider: aws
        region: eu-central-1
        cluster_name: prod-a-eks
        role_arn: arn:aws:iam::111122223333:role/runlore-reader
      gitops:
        engine: flux
      scope:
        metrics: {cluster: prod-a}
        logs: {cluster: prod-a}
`

func TestClustersValidate(t *testing.T) {
	rows := []struct {
		name     string
		yaml     string
		wantErrs []string // every substring must appear in err.Error(); empty means no error
	}{
		{
			name: "valid eks entry",
			yaml: validEKSClusterYAML,
		},
		{
			name: "valid eks with ca_data and https proxy",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n",
				"      ca_data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t\n      proxy_url: https://proxy.example.net:3128\n",
				1,
			),
		},
		{
			name: "valid in_cluster entry with actions enabled",
			yaml: `clusters:
  registry:
    - name: platform
      environment: production
      auth:
        type: in_cluster
      actions:
        enabled: true
      cloud:
        provider: gcp
        gcp:
          project: p1
`,
		},
		{
			name: "valid bearer_token_file entry with http proxy",
			yaml: `clusters:
  registry:
    - name: prod-b
      environment: production
      server: https://prod-b.example.net:6443
      ca_data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t
      proxy_url: http://egress-proxy.svc:8080
      auth:
        type: bearer_token_file
        token_file: /var/run/secrets/prod-b/token
`,
		},
		{
			name: "valid kubeconfig entry with socks5 proxy",
			yaml: `clusters:
  registry:
    - name: staging.1_a
      environment: staging
      proxy_url: socks5://socks.example.net:1080
      auth:
        type: kubeconfig
        kubeconfig:
          path: /etc/runlore/kubeconfigs/staging.yaml
          context: staging-readonly
`,
		},
		{
			name:     "no environment",
			yaml:     strings.Replace(validEKSClusterYAML, "environment: production", `environment: ""`, 1),
			wantErrs: []string{"clusters.registry[0].environment"},
		},
		{
			name: "duplicate cluster name",
			yaml: validEKSClusterYAML + `    - name: prod-a
      environment: staging
      auth:
        type: in_cluster
`,
			wantErrs: []string{`duplicate cluster name "prod-a"`},
		},
		{
			name:     "bad name pipe",
			yaml:     strings.Replace(validEKSClusterYAML, "name: prod-a", `name: "prod|a"`, 1),
			wantErrs: []string{"clusters.registry[0].name"},
		},
		{
			name:     "bad name leading dash",
			yaml:     strings.Replace(validEKSClusterYAML, "name: prod-a", `name: "-prod"`, 1),
			wantErrs: []string{"clusters.registry[0].name"},
		},
		{
			name:     "bad name too long",
			yaml:     strings.Replace(validEKSClusterYAML, "name: prod-a", "name: "+strings.Repeat("a", 64), 1),
			wantErrs: []string{"clusters.registry[0].name"},
		},
		{
			name:     "empty auth type",
			yaml:     strings.Replace(validEKSClusterYAML, "type: eks", `type: ""`, 1),
			wantErrs: []string{"clusters.registry[0].auth.type"},
		},
		{
			name:     "unknown auth type",
			yaml:     strings.Replace(validEKSClusterYAML, "type: eks", "type: exec", 1),
			wantErrs: []string{"clusters.registry[0].auth.type", "want"},
		},
		{
			name: "unknown auth type still reports other entry errors",
			yaml: strings.Replace(
				strings.Replace(validEKSClusterYAML, "type: eks", "type: exec", 1),
				"environment: production",
				`environment: ""`,
				1,
			),
			wantErrs: []string{"clusters.registry[0].auth.type", "clusters.registry[0].environment"},
		},
		{
			name: "two in_cluster entries",
			yaml: `clusters:
  registry:
    - name: local-a
      environment: production
      auth: {type: in_cluster}
    - name: local-b
      environment: staging
      auth: {type: in_cluster}
`,
			wantErrs: []string{"at most one in_cluster entry"},
		},
		{
			name: "in_cluster with server",
			yaml: `clusters:
  registry:
    - name: local
      environment: production
      server: https://k8s.example.net
      auth: {type: in_cluster}
`,
			wantErrs: []string{"clusters.registry[0].server"},
		},
		{
			name: "in_cluster with ca_file",
			yaml: `clusters:
  registry:
    - name: local
      environment: production
      ca_file: /etc/ca.crt
      auth: {type: in_cluster}
`,
			wantErrs: []string{"clusters.registry[0].ca_file"},
		},
		{
			name: "in_cluster with ca_data",
			yaml: `clusters:
  registry:
    - name: local
      environment: production
      ca_data: ZGF0YQ==
      auth: {type: in_cluster}
`,
			wantErrs: []string{"clusters.registry[0].ca_data"},
		},
		{
			name: "in_cluster with tls_server_name",
			yaml: `clusters:
  registry:
    - name: local
      environment: production
      tls_server_name: api.example.net
      auth: {type: in_cluster}
`,
			wantErrs: []string{"clusters.registry[0].tls_server_name"},
		},
		{
			name: "in_cluster with proxy_url",
			yaml: `clusters:
  registry:
    - name: local
      environment: production
      proxy_url: http://proxy:3128
      auth: {type: in_cluster}
`,
			wantErrs: []string{"clusters.registry[0].proxy_url"},
		},
		{
			name:     "eks without server",
			yaml:     strings.Replace(validEKSClusterYAML, "      server: https://prod-a-api.egress.svc.cluster.local:443\n", "", 1),
			wantErrs: []string{"clusters.registry[0].server"},
		},
		{
			name:     "eks with http server",
			yaml:     strings.Replace(validEKSClusterYAML, "https://prod-a-api.egress.svc.cluster.local:443", "http://prod-a-api.egress.svc.cluster.local:443", 1),
			wantErrs: []string{"clusters.registry[0].server", "https"},
		},
		{
			name:     "eks with server userinfo",
			yaml:     strings.Replace(validEKSClusterYAML, "https://prod-a-api.egress.svc.cluster.local:443", "https://user:pass@prod-a-api.example.net:443", 1),
			wantErrs: []string{"clusters.registry[0].server", "userinfo"},
		},
		{
			name:     "eks with server empty host",
			yaml:     strings.Replace(validEKSClusterYAML, "https://prod-a-api.egress.svc.cluster.local:443", "https://:443", 1),
			wantErrs: []string{"clusters.registry[0].server", "host"},
		},
		{
			name:     "eks without CA",
			yaml:     strings.Replace(validEKSClusterYAML, "      ca_file: /etc/runlore/clusters/prod-a.crt\n", "", 1),
			wantErrs: []string{"ca_file", "ca_data"},
		},
		{
			name:     "eks with both CAs",
			yaml:     strings.Replace(validEKSClusterYAML, "      ca_file: /etc/runlore/clusters/prod-a.crt\n", "      ca_file: /etc/runlore/clusters/prod-a.crt\n      ca_data: ZGF0YQ==\n", 1),
			wantErrs: []string{"ca_file and ca_data"},
		},
		{
			name:     "eks without role_arn",
			yaml:     strings.Replace(validEKSClusterYAML, "        role_arn: arn:aws:iam::111122223333:role/runlore-reader\n", "", 1),
			wantErrs: []string{"clusters.registry[0].cloud.role_arn"},
		},
		{
			name:     "eks without cloud region",
			yaml:     strings.Replace(validEKSClusterYAML, "        region: eu-central-1\n", "", 1),
			wantErrs: []string{"clusters.registry[0].cloud.region"},
		},
		{
			name:     "eks without cloud cluster_name",
			yaml:     strings.Replace(validEKSClusterYAML, "        cluster_name: prod-a-eks\n", "", 1),
			wantErrs: []string{"clusters.registry[0].cloud.cluster_name"},
		},
		{
			name:     "eks with gcp cloud provider",
			yaml:     strings.Replace(validEKSClusterYAML, "        provider: aws\n", "        provider: gcp\n", 1),
			wantErrs: []string{"clusters.registry[0].cloud.provider", "clusters.registry[0].cloud.role_arn"},
		},
		{
			name: "eks without cloud block",
			yaml: `clusters:
  registry:
    - name: prod-a
      environment: production
      server: https://prod-a.example.net
      ca_file: /etc/ca.crt
      auth: {type: eks}
`,
			wantErrs: []string{
				"clusters.registry[0].cloud.provider",
				"clusters.registry[0].cloud.region",
				"clusters.registry[0].cloud.cluster_name",
				"clusters.registry[0].cloud.role_arn",
			},
		},
		{
			name: "bearer_token_file missing server, CA, and token_file",
			yaml: `clusters:
  registry:
    - name: prod-b
      environment: production
      auth: {type: bearer_token_file}
`,
			wantErrs: []string{
				"clusters.registry[0].server",
				"ca_file",
				"clusters.registry[0].auth.token_file",
			},
		},
		{
			name: "kubeconfig without path",
			yaml: `clusters:
  registry:
    - name: prod-c
      environment: production
      auth: {type: kubeconfig}
`,
			wantErrs: []string{"clusters.registry[0].auth.kubeconfig.path"},
		},
		{
			name: "kubeconfig with server",
			yaml: `clusters:
  registry:
    - name: prod-c
      environment: production
      server: https://prod-c.example.net
      auth:
        type: kubeconfig
        kubeconfig: {path: /etc/kubeconfig}
`,
			wantErrs: []string{"clusters.registry[0].server"},
		},
		{
			name: "kubeconfig with ca_file and tls_server_name",
			yaml: `clusters:
  registry:
    - name: prod-c
      environment: production
      ca_file: /etc/ca.crt
      tls_server_name: api.example.net
      auth:
        type: kubeconfig
        kubeconfig: {path: /etc/kubeconfig}
`,
			wantErrs: []string{"clusters.registry[0].ca_file", "clusters.registry[0].tls_server_name"},
		},
		{
			name: "bad proxy scheme",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n",
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n      proxy_url: ftp://p:1\n",
				1,
			),
			wantErrs: []string{"clusters.registry[0].proxy_url"},
		},
		{
			name: "proxy with userinfo",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n",
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n      proxy_url: http://u:p@proxy.example.net:3128\n",
				1,
			),
			wantErrs: []string{"clusters.registry[0].proxy_url", "userinfo"},
		},
		{
			name: "proxy with empty host",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n",
				"      ca_file: /etc/runlore/clusters/prod-a.crt\n      proxy_url: http://:3128\n",
				1,
			),
			wantErrs: []string{"clusters.registry[0].proxy_url", "host"},
		},
		{
			name:     "remote actions enabled on eks",
			yaml:     validEKSClusterYAML + "      actions: {enabled: true}\n",
			wantErrs: []string{"actions.enabled"},
		},
		{
			name:     "empty cluster label",
			yaml:     strings.Replace(validEKSClusterYAML, "[target_cluster, cluster]", `[""]`, 1),
			wantErrs: []string{"clusters.cluster_labels[0]"},
		},
		{
			name:     "negative top-level cap",
			yaml:     strings.Replace(validEKSClusterYAML, "max_investigations_per_hour: 10", "max_investigations_per_hour: -1", 1),
			wantErrs: []string{"clusters.max_investigations_per_hour"},
		},
		{
			name:     "negative entry cap",
			yaml:     validEKSClusterYAML + "      max_investigations_per_hour: -5\n",
			wantErrs: []string{"clusters.registry[0].max_investigations_per_hour"},
		},
		{
			name:     "unknown entry gitops engine",
			yaml:     strings.Replace(validEKSClusterYAML, "engine: flux", "engine: helm", 1),
			wantErrs: []string{"clusters.registry[0].gitops.engine", "want"},
		},
		{
			name:     "unknown entry cloud provider",
			yaml:     strings.Replace(validEKSClusterYAML, "provider: aws", "provider: azure", 1),
			wantErrs: []string{"clusters.registry[0].cloud.provider", "want"},
		},
		{
			name:     "scope.metrics empty key",
			yaml:     strings.Replace(validEKSClusterYAML, "metrics: {cluster: prod-a}", `metrics: {"": prod-a}`, 1),
			wantErrs: []string{"clusters.registry[0].scope.metrics"},
		},
		{
			name:     "scope.metrics empty value",
			yaml:     strings.Replace(validEKSClusterYAML, "metrics: {cluster: prod-a}", `metrics: {cluster: ""}`, 1),
			wantErrs: []string{"clusters.registry[0].scope.metrics.cluster"},
		},
		{
			name:     "scope.logs empty key",
			yaml:     strings.Replace(validEKSClusterYAML, "logs: {cluster: prod-a}", `logs: {"": prod-a}`, 1),
			wantErrs: []string{"clusters.registry[0].scope.logs"},
		},
		{
			name:     "scope.logs empty value",
			yaml:     strings.Replace(validEKSClusterYAML, "logs: {cluster: prod-a}", `logs: {cluster: ""}`, 1),
			wantErrs: []string{"clusters.registry[0].scope.logs.cluster"},
		},
		{
			name: "entry gcp cloud with role_arn rejected",
			yaml: `clusters:
  registry:
    - name: gke-a
      environment: production
      auth: {type: in_cluster}
      cloud:
        provider: gcp
        role_arn: arn:aws:iam::111122223333:role/wrong
`,
			wantErrs: []string{"clusters.registry[0].cloud.role_arn"},
		},
		{
			name: "entry gcp cloud with cloudtrail rejected",
			yaml: `clusters:
  registry:
    - name: gke-a
      environment: production
      auth: {type: in_cluster}
      cloud:
        provider: gcp
        cloudtrail:
          exclude_event_names: [PutMetricAlarm]
`,
			wantErrs: []string{"clusters.registry[0].cloud.cloudtrail"},
		},
		{
			name: "entry aws cloud with invalid cloudtrail glob rejected",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"        role_arn: arn:aws:iam::111122223333:role/runlore-reader\n",
				"        role_arn: arn:aws:iam::111122223333:role/runlore-reader\n        cloudtrail:\n          exclude_principals: [\"[unclosed\"]\n",
				1,
			),
			wantErrs: []string{"clusters.registry[0].cloud.cloudtrail.exclude_principals[0]"},
		},
		{
			name: "entry aws cloud with valid cloudtrail accepted",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"        role_arn: arn:aws:iam::111122223333:role/runlore-reader\n",
				"        role_arn: arn:aws:iam::111122223333:role/runlore-reader\n        cloudtrail:\n          exclude_event_names: [CreateTags]\n          exclude_principals: [\"karpenter-*\"]\n",
				1,
			),
		},
		{
			name: "top-level gcp cloud with role_arn rejected",
			yaml: `cloud:
  provider: gcp
  role_arn: arn:aws:iam::111122223333:role/wrong
`,
			wantErrs: []string{"cloud.role_arn"},
		},
		{
			name: "invalid top-level cloud.provider does not swallow cluster errors",
			yaml: `cloud:
  provider: azure
clusters:
  registry:
    - name: prod-a
      environment: ""
      server: http://prod-a.example.net:6443
      auth:
        type: eks
      cloud:
        provider: gcp
`,
			wantErrs: []string{
				"cloud.provider",
				"clusters.registry[0].environment",
				"clusters.registry[0].server",
				"clusters.registry[0].cloud.provider",
				"clusters.registry[0].cloud.region",
				"clusters.registry[0].cloud.cluster_name",
				"clusters.registry[0].cloud.role_arn",
			},
		},
		{
			name: "invalid cluster cloud.provider does not swallow sibling cluster errors",
			yaml: `clusters:
  registry:
    - name: prod-a
      environment: ""
      server: http://prod-a.example.net:6443
      auth:
        type: eks
      cloud:
        provider: azure
`,
			wantErrs: []string{
				"clusters.registry[0].cloud.provider",
				"clusters.registry[0].environment",
				"clusters.registry[0].server",
				"clusters.registry[0].cloud.region",
			},
		},
		{
			name: "eks with non-ASCII server host",
			yaml: strings.Replace(validEKSClusterYAML, "https://prod-a-api.egress.svc.cluster.local:443", "https://api.münchen.example.net:443", 1),
			wantErrs: []string{
				"clusters.registry[0].server",
				"ASCII",
			},
		},
		{
			name: "eks with conflicting auth.token_file",
			yaml: strings.Replace(validEKSClusterYAML, "        type: eks\n", "        type: eks\n        token_file: /var/run/secrets/token\n", 1),
			wantErrs: []string{
				"clusters.registry[0].auth.token_file",
			},
		},
		{
			name: "eks with conflicting auth.kubeconfig",
			yaml: strings.Replace(
				validEKSClusterYAML,
				"        type: eks\n",
				"        type: eks\n        kubeconfig:\n          path: /etc/kc.yaml\n          context: ctx\n",
				1,
			),
			wantErrs: []string{
				"clusters.registry[0].auth.kubeconfig.path",
				"clusters.registry[0].auth.kubeconfig.context",
			},
		},
		{
			name: "in_cluster with conflicting auth.token_file and auth.kubeconfig",
			yaml: `clusters:
  registry:
    - name: local
      environment: production
      auth:
        type: in_cluster
        token_file: /var/run/token
        kubeconfig:
          path: /etc/kc.yaml
          context: ctx
`,
			wantErrs: []string{
				"clusters.registry[0].auth.token_file",
				"clusters.registry[0].auth.kubeconfig.path",
				"clusters.registry[0].auth.kubeconfig.context",
			},
		},
		{
			name: "bearer_token_file with conflicting auth.kubeconfig",
			yaml: `clusters:
  registry:
    - name: prod-b
      environment: production
      server: https://prod-b.example.net:6443
      ca_data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t
      auth:
        type: bearer_token_file
        token_file: /var/run/secrets/prod-b/token
        kubeconfig:
          path: /etc/kc.yaml
          context: ctx
`,
			wantErrs: []string{
				"clusters.registry[0].auth.kubeconfig.path",
				"clusters.registry[0].auth.kubeconfig.context",
			},
		},
		{
			name: "kubeconfig with conflicting auth.token_file",
			yaml: `clusters:
  registry:
    - name: prod-c
      environment: production
      auth:
        type: kubeconfig
        token_file: /var/run/token
        kubeconfig:
          path: /etc/kc.yaml
`,
			wantErrs: []string{
				"clusters.registry[0].auth.token_file",
			},
		},
		{
			name: "pod_log_namespaces valid list",
			yaml: validEKSClusterYAML + "      pod_log_namespaces: [payments, flux-system]\n",
		},
		{
			name: "pod_log_namespaces explicit empty list",
			yaml: validEKSClusterYAML + "      pod_log_namespaces: []\n",
		},
		{
			name: "pod_log_namespaces explicit null",
			yaml: validEKSClusterYAML + "      pod_log_namespaces: null\n",
		},
		{
			name:     "pod_log_namespaces empty string rejected",
			yaml:     validEKSClusterYAML + "      pod_log_namespaces: [\"\"]\n",
			wantErrs: []string{"clusters.registry[0].pod_log_namespaces[0]"},
		},
		{
			name:     "pod_log_namespaces whitespace-only rejected",
			yaml:     validEKSClusterYAML + "      pod_log_namespaces: [\"  \"]\n",
			wantErrs: []string{"clusters.registry[0].pod_log_namespaces[0]"},
		},
		{
			name:     "pod_log_namespaces surrounding whitespace rejected",
			yaml:     validEKSClusterYAML + "      pod_log_namespaces: [\" flux-system \"]\n",
			wantErrs: []string{"clusters.registry[0].pod_log_namespaces[0]", "whitespace"},
		},
		{
			name:     "pod_log_namespaces internal whitespace rejected",
			yaml:     validEKSClusterYAML + "      pod_log_namespaces: [\"flux system\"]\n",
			wantErrs: []string{"clusters.registry[0].pod_log_namespaces[0]", "whitespace"},
		},
		{
			name:     "pod_log_namespaces duplicate rejected",
			yaml:     validEKSClusterYAML + "      pod_log_namespaces: [flux-system, payments, flux-system]\n",
			wantErrs: []string{"clusters.registry[0].pod_log_namespaces[2]", "duplicate"},
		},
		{
			name:     "pod_log_namespaces trimmed duplicate rejected",
			yaml:     validEKSClusterYAML + "      pod_log_namespaces: [flux-system, \" flux-system \"]\n",
			wantErrs: []string{"clusters.registry[0].pod_log_namespaces[1]", "whitespace", "duplicate"},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			_, err := loadString(t, row.yaml)
			if len(row.wantErrs) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %v, got nil", row.wantErrs)
			}
			for _, sub := range row.wantErrs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q does not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestClustersDefaults(t *testing.T) {
	if (Clusters{}).Enabled() {
		t.Error("empty Clusters.Enabled() = true, want false")
	}

	c := Clusters{
		MaxInvestigationsPerHour: 12,
		Registry: []ClusterEntry{
			{Name: "prod-a", Environment: "production"},
		},
	}
	if !c.Enabled() {
		t.Error("non-empty Clusters.Enabled() = false, want true")
	}
	if got := c.Labels(); !slices.Equal(got, []string{"cluster"}) {
		t.Errorf("default Labels() = %v, want [cluster]", got)
	}

	cCustomLabels := Clusters{ClusterLabels: []string{"target_cluster", "cluster"}}
	gotLabels := cCustomLabels.Labels()
	if !slices.Equal(gotLabels, []string{"target_cluster", "cluster"}) {
		t.Errorf("explicit Labels() = %v, want [target_cluster cluster]", gotLabels)
	}
	gotLabels[0] = "mutated"
	if cCustomLabels.ClusterLabels[0] != "target_cluster" {
		t.Errorf("mutating Labels() mutated config: %v", cCustomLabels.ClusterLabels)
	}

	entry, ok := c.Entry("prod-a")
	if !ok || entry.Name != "prod-a" {
		t.Errorf("Entry(prod-a) = (%+v, %v), want prod-a", entry, ok)
	}
	if _, ok := c.Entry("missing"); ok {
		t.Error("Entry(missing) = true, want false")
	}

	if got := c.Registry[0].MetricsScope(); !maps.Equal(got, map[string]string{"cluster": "prod-a"}) {
		t.Errorf("default MetricsScope() = %v, want {cluster: prod-a}", got)
	}
	if got := c.Registry[0].LogsScope(); !maps.Equal(got, map[string]string{"cluster": "prod-a"}) {
		t.Errorf("default LogsScope() = %v, want {cluster: prod-a}", got)
	}

	scoped := ClusterEntry{
		Name: "prod-a",
		Scope: ClusterScopeLabels{
			Metrics: map[string]string{"env_cluster": "prod-a"},
			Logs:    map[string]string{"k8s_cluster": "prod-a"},
		},
	}
	ms := scoped.MetricsScope()
	ms["env_cluster"] = "mutated"
	if scoped.Scope.Metrics["env_cluster"] != "prod-a" {
		t.Errorf("mutating MetricsScope() mutated config: %v", scoped.Scope.Metrics)
	}
	ls := scoped.LogsScope()
	ls["k8s_cluster"] = "mutated"
	if scoped.Scope.Logs["k8s_cluster"] != "prod-a" {
		t.Errorf("mutating LogsScope() mutated config: %v", scoped.Scope.Logs)
	}

	top := Cloud{
		Provider: CloudAWS,
		Region:   "eu-west-1",
		CloudTrail: CloudTrailConfig{
			ExcludeEventNames: []string{"CreateTags"},
			ExcludePrincipals: []string{"karpenter-*"},
		},
	}
	if got := (ClusterEntry{Auth: ClusterAuth{Type: ClusterAuthEKS}}).CloudFor(top); got != nil {
		t.Errorf("eks with nil Cloud CloudFor(top) = %+v, want nil", got)
	}
	gotInCluster := (ClusterEntry{Auth: ClusterAuth{Type: ClusterAuthInCluster}}).CloudFor(top)
	if gotInCluster == nil || !reflect.DeepEqual(*gotInCluster, top) {
		t.Errorf("in_cluster CloudFor(top) = %+v, want %+v", gotInCluster, top)
	}
	gotInCluster.CloudTrail.ExcludeEventNames[0] = "MutatedEvent"
	gotInCluster.CloudTrail.ExcludePrincipals[0] = "mutated-*"
	if top.CloudTrail.ExcludeEventNames[0] != "CreateTags" {
		t.Errorf("mutating CloudFor(top) ExcludeEventNames mutated top: %v", top.CloudTrail.ExcludeEventNames)
	}
	if top.CloudTrail.ExcludePrincipals[0] != "karpenter-*" {
		t.Errorf("mutating CloudFor(top) ExcludePrincipals mutated top: %v", top.CloudTrail.ExcludePrincipals)
	}
	if got := (ClusterEntry{Auth: ClusterAuth{Type: ClusterAuthInCluster}}).CloudFor(Cloud{}); got != nil {
		t.Errorf("in_cluster CloudFor(empty) = %+v, want nil", got)
	}
	override := &Cloud{
		Provider: CloudAWS,
		Region:   "eu-central-1",
		CloudTrail: CloudTrailConfig{
			ExcludeEventNames: []string{"PutMetricAlarm"},
			ExcludePrincipals: []string{"external-dns-*"},
		},
	}
	gotOverride := (ClusterEntry{Auth: ClusterAuth{Type: ClusterAuthInCluster}, Cloud: override}).CloudFor(top)
	if gotOverride == nil || !reflect.DeepEqual(*gotOverride, *override) {
		t.Errorf("explicit Cloud CloudFor(top) = %+v, want %+v", gotOverride, override)
	}
	if gotOverride == override {
		t.Error("explicit Cloud CloudFor(top) returned pointer to original Cloud; want defensive copy")
	}
	gotOverride.Region = "mutated"
	gotOverride.CloudTrail.ExcludeEventNames[0] = "MutatedEvent"
	gotOverride.CloudTrail.ExcludePrincipals[0] = "mutated-*"
	if override.Region != "eu-central-1" {
		t.Errorf("mutating CloudFor(top) result mutated entry.Cloud: Region = %q", override.Region)
	}
	if override.CloudTrail.ExcludeEventNames[0] != "PutMetricAlarm" {
		t.Errorf("mutating CloudFor(top) ExcludeEventNames mutated entry.Cloud: %v", override.CloudTrail.ExcludeEventNames)
	}
	if override.CloudTrail.ExcludePrincipals[0] != "external-dns-*" {
		t.Errorf("mutating CloudFor(top) ExcludePrincipals mutated entry.Cloud: %v", override.CloudTrail.ExcludePrincipals)
	}
	if got := (ClusterEntry{Auth: ClusterAuth{Type: ClusterAuthInCluster}, Cloud: &Cloud{}}).CloudFor(top); got != nil {
		t.Errorf("in_cluster with empty explicit Cloud CloudFor(top) = %+v, want nil", got)
	}

	topGitOps := GitOps{Engine: "flux"}
	if got := (ClusterEntry{}).Engine(topGitOps); got != "flux" {
		t.Errorf("default Engine() = %q, want flux", got)
	}
	if got := (ClusterEntry{GitOps: ClusterGitOps{Engine: "argocd"}}).Engine(topGitOps); got != "argocd" {
		t.Errorf("override Engine() = %q, want argocd", got)
	}

	if got := c.Registry[0].Cap(c); got != 12 {
		t.Errorf("default Cap() = %d, want 12", got)
	}
	if got := (ClusterEntry{MaxInvestigationsPerHour: 3}).Cap(c); got != 3 {
		t.Errorf("override Cap() = %d, want 3", got)
	}
}

func TestClusterPodLogNamespacesYAMLRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		extra   string
		wantNil bool
		want    []string
	}{
		{
			name:    "omitted is nil",
			extra:   "",
			wantNil: true,
		},
		{
			name:    "explicit null is nil",
			extra:   "      pod_log_namespaces: null\n",
			wantNil: true,
		},
		{
			name:    "explicit empty list is non-nil empty",
			extra:   "      pod_log_namespaces: []\n",
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "populated list is preserved",
			extra:   "      pod_log_namespaces: [app-a, flux-system]\n",
			wantNil: false,
			want:    []string{"app-a", "flux-system"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadString(t, validEKSClusterYAML+tc.extra)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := cfg.Clusters.Registry[0].PodLogNamespaces
			if (got == nil) != tc.wantNil {
				t.Fatalf("PodLogNamespaces == nil is %v, want %v (got=%#v)", got == nil, tc.wantNil, got)
			}
			if !tc.wantNil && !slices.Equal(got, tc.want) {
				t.Fatalf("PodLogNamespaces = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestClusterEntryPodLogNamespacesFor(t *testing.T) {
	cases := []struct {
		name    string
		entry   []string
		global  []string
		wantNil bool
		want    []string
	}{
		{
			name:    "entry nil, global nil -> nil",
			entry:   nil,
			global:  nil,
			wantNil: true,
		},
		{
			name:    "entry nil, global empty -> non-nil empty",
			entry:   nil,
			global:  []string{},
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "entry nil, global populated -> global",
			entry:   nil,
			global:  []string{"g"},
			wantNil: false,
			want:    []string{"g"},
		},
		{
			name:    "entry empty, global nil -> non-nil empty",
			entry:   []string{},
			global:  nil,
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "entry empty, global empty -> non-nil empty",
			entry:   []string{},
			global:  []string{},
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "entry empty, global populated -> non-nil empty",
			entry:   []string{},
			global:  []string{"g"},
			wantNil: false,
			want:    []string{},
		},
		{
			name:    "entry populated, global nil -> entry",
			entry:   []string{"a"},
			global:  nil,
			wantNil: false,
			want:    []string{"a"},
		},
		{
			name:    "entry populated, global empty -> entry",
			entry:   []string{"a"},
			global:  []string{},
			wantNil: false,
			want:    []string{"a"},
		},
		{
			name:    "entry populated, global populated -> entry",
			entry:   []string{"a"},
			global:  []string{"g"},
			wantNil: false,
			want:    []string{"a"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origEntry := slices.Clone(tc.entry)
			origGlobal := slices.Clone(tc.global)
			e := ClusterEntry{PodLogNamespaces: slices.Clone(tc.entry)}
			global := slices.Clone(tc.global)

			got := e.PodLogNamespacesFor(global)
			if (got == nil) != tc.wantNil {
				t.Fatalf("PodLogNamespacesFor == nil is %v, want %v (got=%#v)", got == nil, tc.wantNil, got)
			}
			if !tc.wantNil && !slices.Equal(got, tc.want) {
				t.Fatalf("PodLogNamespacesFor = %#v, want %#v", got, tc.want)
			}

			// Verify defensive cloning: mutating returned slice must not mutate e or global.
			if len(got) > 0 {
				got[0] = "mutated"
			}
			if !slices.Equal(e.PodLogNamespaces, origEntry) || (e.PodLogNamespaces == nil) != (origEntry == nil) {
				t.Errorf("mutating result mutated entry.PodLogNamespaces: got %#v, want %#v", e.PodLogNamespaces, origEntry)
			}
			if !slices.Equal(global, origGlobal) || (global == nil) != (origGlobal == nil) {
				t.Errorf("mutating result mutated global: got %#v, want %#v", global, origGlobal)
			}
		})
	}
}
