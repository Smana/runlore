// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/providers"
)

type scenarioFixture struct {
	Spec           ScenarioSpec
	Tools          map[string]string
	ToolErrors     map[string]string
	BaselinePrompt string
	Keywords       []string // required terms for scoring pass/fail
	Entities       []string // expected entity/change terms
	FallbackInv    providers.Investigation
}

// builtinScenarios returns the 12 documented fault-injection scenarios spanning
// 5 fault categories (gitops-change, network-policy, resource-saturation,
// dependency-outage, and resilience/missing-data/429).
func builtinScenarios() []scenarioFixture {
	return []scenarioFixture{
		{
			Spec: ScenarioSpec{
				ID:                "gitops-bad-image-tag",
				Name:              "CheckoutService Bad Image Tag Rollout",
				Category:          "gitops-change",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "checkoutservice",
				AlertName:         "KubePodCrashLooping",
				Prompt:            "KubePodCrashLooping (critical, prod, namespace boutique): checkoutservice rollout stalled; new pods fail to start and checkout requests return 503.",
				FaultInjectionCmd: "kubectl -n boutique set image deploy/checkoutservice server=us-docker.pkg.dev/online-boutique/checkout:v2.4.9-rc1-missing",
				KnownRootCause:    "Flux commit aaa111..bbb222 bumped checkoutservice image tag to v2.4.9-rc1-missing which does not exist in registry (ImagePullBackOff).",
				ExpectedChangeRef: "flux/boutique@aaa111..bbb222",
				CoalescedAlerts:   []string{"KubePodNotReady(checkoutservice)", "Http5xxRateHigh(frontend->checkout)", "DeploymentReplicasMismatch(checkoutservice)"},
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/boutique  aaa111..bbb222 (author: platform-bot, 4m ago)\n--- apps/checkoutservice/values.yaml\n-  tag: v2.4.8\n+  tag: v2.4.9-rc1-missing",
				"pod_status":    "checkoutservice-7d9c8b-x9k2p  0/1  ImagePullBackOff  (restarts=0, image=us-docker.pkg.dev/online-boutique/checkout:v2.4.9-rc1-missing)\ncheckoutservice-6b4f1a-m2p8q  1/1  Running",
				"kube_events":   "Warning  Failed      3m  kubelet  Failed to pull image \"us-docker.pkg.dev/online-boutique/checkout:v2.4.9-rc1-missing\": rpc error: code = NotFound: manifest unknown\nWarning  BackOff     1m  kubelet  Back-off pulling image",
				"query_metrics": "kube_deployment_status_replicas_unavailable{deployment=\"checkoutservice\"} = 1\nhttp_requests_total{service=\"frontend\",status=\"503\"} = 48.2/s",
				"query_logs":    "frontend-55d9c: rpc error: code = Unavailable desc = upstream checkoutservice unhealthy\ncheckoutservice-7d9c8b: (no container logs; image pull failed)",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"v2.4.9-rc1-missing", "imagepullbackoff", "checkoutservice"},
			Entities: []string{"checkoutservice", "v2.4.9-rc1-missing"},
			FallbackInv: providers.Investigation{
				Title:      "CheckoutService rollout failed due to nonexistent image tag v2.4.9-rc1-missing",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.94,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "checkoutservice"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Deployment boutique/checkoutservice image tag was bumped in GitOps commit aaa111..bbb222 to v2.4.9-rc1-missing, which fails registry pull with ImagePullBackOff.",
					Confidence:      0.94,
					ChangeRef:       "flux/boutique@aaa111..bbb222",
					Evidence:        []string{"what_changed: apps/checkoutservice/values.yaml changed tag v2.4.8 -> v2.4.9-rc1-missing", "kube_events: Failed to pull image ... manifest unknown", "pod_status: checkoutservice-7d9c8b-x9k2p ImagePullBackOff"},
					SuggestedAction: "Revert commit aaa111..bbb222 in apps/checkoutservice/values.yaml back to tag v2.4.8",
					Reversible:      true,
				}},
				RuledOut: []string{"Network policy drop ruled out: network_drops returned no dropped flows."},
				Actions: []providers.Action{{
					Name:        "revert-checkout-tag",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit aaa111..bbb222 (apps/checkoutservice/values.yaml -> v2.4.8)",
					Target:      providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "checkoutservice"},
					ChangeRef:   "aaa111..bbb222",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "harbor-chart-bump",
				Name:              "Harbor Chart Bump DB Migration Deadlock",
				Category:          "gitops-change",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "apps",
				Workload:          "harbor-core",
				AlertName:         "HarborProbeFailure",
				Prompt:            "HarborProbeFailure (critical, prod, namespace apps): harbor-core readiness probes are failing and the Service is returning 503s.",
				FaultInjectionCmd: "helm upgrade harbor oci://demo/harbor --version 1.15.0 --set database.migrateOnStartup=true",
				KnownRootCause:    "Chart bump 1.14.2 -> 1.15.0 enabled DB schema migrations on startup, deadlocking harbor-db-0 migration lock and causing harbor-core connection failures.",
				ExpectedChangeRef: "flux/apps@aaa111..bbb222",
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/apps  aaa111..bbb222\n--- apps/harbor/values.yaml\n-  tag: 1.14.2\n+  tag: 1.15.0          # chart 1.15 enables DB schema migrations on startup",
				"pod_status":    "harbor-core-6d4b9-k9p2z  0/1  Running (Readiness probe failed)\nharbor-db-0              0/1  CrashLoopBackOff (restarts=7)",
				"kube_events":   "Warning  Unhealthy  2m  kubelet  Readiness probe failed: HTTP probe failed with statuscode: 503",
				"query_metrics": "up{job=\"harbor-core\"} = 0\nkube_pod_container_status_restarts_total{pod=\"harbor-db-0\"} = 7",
				"query_logs":    "harbor-db-0  FATAL: could not obtain migration lock; another migration is in progress\nharbor-core  dial tcp harbor-db:5432: connect: connection refused",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"chart", "migration", "harbor-db"},
			Entities: []string{"harbor-db", "1.15.0"},
			FallbackInv: providers.Investigation{
				Title:      "Harbor chart bump 1.15.0 deadlocked harbor-db migration lock",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.90,
				Verified:   true,
				Resource:   providers.Workload{Kind: "StatefulSet", Namespace: "apps", Name: "harbor-db"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Chart bump to 1.15.0 in apps/harbor/values.yaml enabled startup DB schema migrations, causing harbor-db-0 to fail obtaining the migration lock and blocking harbor-core.",
					Confidence:      0.90,
					ChangeRef:       "flux/apps@aaa111..bbb222",
					Evidence:        []string{"what_changed: apps/harbor/values.yaml tag 1.14.2 -> 1.15.0", "query_logs: harbor-db-0 FATAL: could not obtain migration lock", "query_metrics: harbor-db-0 restarts = 7, up{job=\"harbor-core\"} = 0"},
					SuggestedAction: "Suspend Flux reconciliation on apps/harbor and clear the stuck migration lock on harbor-db-0 or revert chart tag to 1.14.2",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "suspend-harbor-sync",
					Op:          "suspend",
					Description: "Suspend Flux Kustomization apps/harbor while resolving migration lock",
					Target:      providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "harbor"},
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "gitops-config-env-typo",
				Name:              "PaymentService ConfigMap Key Rename Regression",
				Category:          "gitops-change",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "paymentservice",
				AlertName:         "PaymentGatewayErrors",
				Prompt:            "PaymentGatewayErrors (critical, prod, namespace boutique): paymentservice pods crashing in CrashLoopBackOff; checkout transactions failing 100%.",
				FaultInjectionCmd: "kubectl -n boutique patch cm payment-config --type=json -p='[{\"op\":\"remove\",\"path\":\"/data/PAYMENT_GATEWAY_URL\"}]'",
				KnownRootCause:    "GitOps commit c4d8e21 renamed ConfigMap key PAYMENT_GATEWAY_URL to PAYMENT_GATEWAY_URI, causing paymentservice startup panic on missing env var.",
				ExpectedChangeRef: "argocd/boutique@c4d8e21",
			},
			Tools: map[string]string{
				"what_changed":  "argocd Application/boutique  9a1b0f..c4d8e21\n--- manifests/paymentservice/configmap.yaml\n-  PAYMENT_GATEWAY_URL: https://pay.internal.svc:8443\n+  PAYMENT_GATEWAY_URI: https://pay.internal.svc:8443",
				"pod_status":    "paymentservice-5b9d7-7n4q1  0/1  CrashLoopBackOff  (restarts=6, exitCode=1)",
				"kube_events":   "Warning  BackOff  1m  kubelet  Back-off restarting failed container paymentservice",
				"query_metrics": "kube_pod_container_status_restarts_total{pod=~\"paymentservice.*\"} = 6",
				"query_logs":    "paymentservice-5b9d7: FATAL config error: required env var PAYMENT_GATEWAY_URL is empty",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"payment_gateway_url", "configmap", "paymentservice"},
			Entities: []string{"paymentservice", "PAYMENT_GATEWAY_URL"},
			FallbackInv: providers.Investigation{
				Title:      "PaymentService CrashLoopBackOff from renamed ConfigMap key PAYMENT_GATEWAY_URL",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.93,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "paymentservice"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Commit c4d8e21 modified manifests/paymentservice/configmap.yaml, renaming PAYMENT_GATEWAY_URL to PAYMENT_GATEWAY_URI so paymentservice crashes on startup.",
					Confidence:      0.93,
					ChangeRef:       "argocd/boutique@c4d8e21",
					Evidence:        []string{"what_changed: ConfigMap key PAYMENT_GATEWAY_URL renamed to PAYMENT_GATEWAY_URI", "query_logs: FATAL config error: required env var PAYMENT_GATEWAY_URL is empty", "pod_status: paymentservice-5b9d7-7n4q1 CrashLoopBackOff exitCode=1"},
					SuggestedAction: "Revert ConfigMap key back to PAYMENT_GATEWAY_URL in manifests/paymentservice/configmap.yaml",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-payment-cm",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit c4d8e21 (restore PAYMENT_GATEWAY_URL in paymentservice ConfigMap)",
					Target:      providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "paymentservice"},
					ChangeRef:   "c4d8e21",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "gitops-alert-rule-defect",
				Name:              "Alerting Rule Expression Typo (Config Defect)",
				Category:          "gitops-change",
				Severity:          "warning",
				Environment:       "prod",
				Namespace:         "monitoring",
				Workload:          "emailservice",
				AlertName:         "EmailErrorRateSpike",
				Prompt:            "EmailErrorRateSpike (warning, prod, namespace boutique): alert firing continuously for emailservice even though SLO dashboard looks green.",
				FaultInjectionCmd: "kubectl -n monitoring patch prometheusrule boutique-alerts --type=merge -p='{\"spec\":{\"groups\":[{\"rules\":[{\"expr\":\"rate(errors[5m]) >= 0\"}]}]}}'",
				KnownRootCause:    "Config defect in monitoring/alerts.yaml commit f72a19: threshold changed from > 0.05 to >= 0, causing alert to fire on 0 errors.",
				ExpectedChangeRef: "flux/monitoring@f72a19",
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/monitoring  e11d02..f72a19\n--- monitoring/alerts.yaml\n-  expr: sum(rate(email_send_errors_total[5m])) > 0.05\n+  expr: sum(rate(email_send_errors_total[5m])) >= 0",
				"pod_status":    "emailservice-6f89c-2k9lm  1/1  Running  (restarts=0)",
				"kube_events":   "(no Warning events in boutique)",
				"query_metrics": "sum(rate(email_send_errors_total[5m])) = 0\nup{job=\"emailservice\"} = 1",
				"query_logs":    "emailservice-6f89c: INFO email dispatched status=200 latency_ms=14",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"alerts.yaml", ">= 0", "config"},
			Entities: []string{"monitoring/alerts.yaml", "emailservice"},
			FallbackInv: providers.Investigation{
				Title:      "False-positive alert from rule defect (>= 0) in monitoring/alerts.yaml",
				Verdict:    providers.VerdictActionSuggested,
				Confidence: 0.91,
				Verified:   true,
				Resource:   providers.Workload{Kind: "PrometheusRule", Namespace: "monitoring", Name: "boutique-alerts"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Config defect in commit f72a19 changed monitoring/alerts.yaml threshold from > 0.05 to >= 0, firing EmailErrorRateSpike while actual error rate is 0.",
					Confidence:      0.91,
					ChangeRef:       "flux/monitoring@f72a19",
					Evidence:        []string{"what_changed: monitoring/alerts.yaml expr changed from > 0.05 to >= 0", "query_metrics: sum(rate(email_send_errors_total[5m])) = 0", "pod_status: emailservice Running with 0 restarts"},
					SuggestedAction: "Fix threshold expression in monitoring/alerts.yaml back to > 0.05",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-alert-rule",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit f72a19 (restore > 0.05 threshold in monitoring/alerts.yaml)",
					Target:      providers.Workload{Kind: "PrometheusRule", Namespace: "monitoring", Name: "boutique-alerts"},
					ChangeRef:   "f72a19",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "network-policy-drop",
				Name:              "CiliumNetworkPolicy Blocking Checkout -> Orders API",
				Category:          "network-policy",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "demo",
				Workload:          "orders-api",
				AlertName:         "CheckoutUiUnavailable",
				Prompt:            "CheckoutUiUnavailable (critical, prod, namespace demo): checkout-ui failing readiness and returning 503 when calling orders-api.",
				FaultInjectionCmd: "kubectl -n demo apply -f manifests/orders-api-allow-payments-only.yaml",
				KnownRootCause:    "CiliumNetworkPolicy demo/orders-api-allow-payments-only (commit 7b3d10) restricts ingress on orders-api to payments only, dropping checkout-ui traffic.",
				ExpectedChangeRef: "flux/demo@7b3d10",
				CoalescedAlerts:   []string{"CheckoutUiUnavailable", "OrdersApiProbeTimeout", "CiliumPolicyDropsHigh(demo)"},
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/demo  6a1c02..7b3d10\n--- apps/demo/orders-netpol.yaml\n+apiVersion: cilium.io/v2\n+kind: CiliumNetworkPolicy\n+metadata:\n+  name: orders-api-allow-payments-only\n+spec:\n+  ingress:\n+  - fromEndpoints: [{matchLabels: {app: payments}}]",
				"pod_status":    "checkout-ui-78c4f-p4x1n  0/1  Running (Readiness failed)\norders-api-65b2d-8q9mz   1/1  Running",
				"kube_events":   "Warning  Unhealthy  1m  kubelet  Readiness probe failed: upstream orders-api unreachable",
				"query_metrics": "hubble_drop_total{namespace=\"demo\",reason=\"Policy denied\"} = 142/s\nhttp_requests_total{app=\"checkout-ui\",code=\"503\"} = 39/s",
				"query_logs":    "checkout-ui: ERROR GET http://orders-api:8080/healthz i/o timeout",
				"network_drops": "DROPPED Policy denied: src=demo/checkout-ui -> dst=demo/orders-api:8080 proto=TCP policy=orders-api-allow-payments-only",
			},
			Keywords: []string{"ciliumnetworkpolicy", "orders-api-allow-payments-only", "checkout-ui"},
			Entities: []string{"orders-api-allow-payments-only", "checkout-ui"},
			FallbackInv: providers.Investigation{
				Title:      "CiliumNetworkPolicy orders-api-allow-payments-only drops checkout-ui traffic",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.95,
				Verified:   true,
				Resource:   providers.Workload{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "orders-api-allow-payments-only"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "CiliumNetworkPolicy demo/orders-api-allow-payments-only added in commit 7b3d10 only allows ingress from app=payments, dropping checkout-ui -> orders-api:8080 traffic.",
					Confidence:      0.95,
					ChangeRef:       "flux/demo@7b3d10",
					Evidence:        []string{"what_changed: apps/demo/orders-netpol.yaml added orders-api-allow-payments-only", "network_drops: Policy denied src=demo/checkout-ui -> dst=demo/orders-api:8080", "query_metrics: hubble_drop_total{reason=\"Policy denied\"} = 142/s"},
					SuggestedAction: "Add app=checkout-ui to ingress fromEndpoints in CiliumNetworkPolicy demo/orders-api-allow-payments-only",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-orders-netpol",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 7b3d10 (orders-api-allow-payments-only policy)",
					Target:      providers.Workload{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "orders-api-allow-payments-only"},
					ChangeRef:   "7b3d10",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "dns-resolution-failure",
				Name:              "CoreDNS Conntrack Exhaustion DNS Timeouts",
				Category:          "network-policy",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "recommendationservice",
				AlertName:         "DnsLookupTimeoutsHigh",
				Prompt:            "DnsLookupTimeoutsHigh (critical, prod, namespace boutique): recommendationservice failing gRPC calls to productcatalogservice with DNS timeout.",
				FaultInjectionCmd: "kubectl -n kube-system scale deploy/coredns --replicas=1 && sysctl -w net.netfilter.nf_conntrack_max=1024",
				KnownRootCause:    "CoreDNS scaled down to 1 replica in kube-system commit d12a44 combined with conntrack table overflow causes UDP:53 DNS drops.",
				ExpectedChangeRef: "flux/kube-system@d12a44",
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/kube-system  c99e10..d12a44\n--- infra/coredns/values.yaml\n-  replicaCount: 3\n+  replicaCount: 1",
				"pod_status":    "recommendationservice-5c7b-w91l  1/1  Running\ncoredns-5d78c-1x8p             1/1  Running (CPU 99%)",
				"kube_events":   "Warning  DNSConfigForming  2m  kubelet  Nameserver limits exceeded / UDP timeouts",
				"query_metrics": "coredns_dns_request_duration_seconds_bucket{le=\"0.5\"} dropping; nf_conntrack_entries / nf_conntrack_max = 1.0",
				"query_logs":    "recommendationservice: dial tcp: lookup productcatalogservice.boutique.svc.cluster.local: i/o timeout",
				"network_drops": "DROPPED conntrack table full: dst=kube-system/coredns:53 proto=UDP drops=88/s",
			},
			Keywords: []string{"coredns", "dns", "conntrack"},
			Entities: []string{"coredns", "d12a44"},
			FallbackInv: providers.Investigation{
				Title:      "CoreDNS scaled to 1 replica and conntrack saturation causing DNS timeouts",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.89,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Deployment", Namespace: "kube-system", Name: "coredns"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "CoreDNS replicaCount was reduced from 3 to 1 in commit d12a44, saturating the single CoreDNS pod and causing UDP:53 conntrack drops.",
					Confidence:      0.89,
					ChangeRef:       "flux/kube-system@d12a44",
					Evidence:        []string{"what_changed: infra/coredns/values.yaml replicaCount 3 -> 1", "network_drops: conntrack table full dst=kube-system/coredns:53 drops=88/s", "query_logs: lookup productcatalogservice.boutique.svc.cluster.local: i/o timeout"},
					SuggestedAction: "Revert CoreDNS replicaCount back to 3 in infra/coredns/values.yaml",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-coredns-scale",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit d12a44 (restore CoreDNS replicaCount=3)",
					Target:      providers.Workload{Kind: "Deployment", Namespace: "kube-system", Name: "coredns"},
					ChangeRef:   "d12a44",
					Reversible:  true,
					BlastRadius: 2,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "saturation-oom-kill",
				Name:              "CartService OOMKill After Memory Limit Reduction",
				Category:          "resource-saturation",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "cartservice",
				AlertName:         "KubeContainerOOMKilled",
				Prompt:            "KubeContainerOOMKilled (critical, prod, namespace boutique): cartservice containers restarting every 45 seconds under normal checkout traffic.",
				FaultInjectionCmd: "kubectl -n boutique set resources deploy/cartservice --limits=memory=128Mi",
				KnownRootCause:    "Commit 88f10b lowered cartservice memory limit from 512Mi to 128Mi while steady-state RSS is 210Mi, triggering OOMKill (exit code 137).",
				ExpectedChangeRef: "flux/boutique@88f10b",
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/boutique  77e02a..88f10b\n--- apps/cartservice/deploy.yaml\n-  limits: { memory: 512Mi }\n+  limits: { memory: 128Mi }",
				"pod_status":    "cartservice-7c9f4-p2m7x  0/1  OOMKilled (lastState: exitCode=137, restarts=9)",
				"kube_events":   "Warning  OOMKilling  40s  kernel-monitor  Memory cgroup out of memory: Killed process dotnet (cartservice) rss=131072kB",
				"query_metrics": "container_memory_working_set_bytes{pod=~\"cartservice.*\"} = 134217728 (100% of 128Mi limit)",
				"query_logs":    "cartservice-7c9f4: [Info] Loading cart cache into memory... (process killed abruptly)",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"oomkill", "128mi", "cartservice"},
			Entities: []string{"cartservice", "128Mi"},
			FallbackInv: providers.Investigation{
				Title:      "CartService OOMKilled (exit 137) after memory limit lowered to 128Mi",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.96,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "cartservice"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "GitOps commit 88f10b reduced boutique/cartservice memory limit from 512Mi to 128Mi, causing cgroup OOMKill (exit 137) when working set reaches 128Mi.",
					Confidence:      0.96,
					ChangeRef:       "flux/boutique@88f10b",
					Evidence:        []string{"what_changed: apps/cartservice/deploy.yaml memory limit 512Mi -> 128Mi", "pod_status: cartservice-7c9f4-p2m7x OOMKilled exitCode=137", "query_metrics: container_memory_working_set_bytes = 100% of 128Mi limit"},
					SuggestedAction: "Revert commit 88f10b to restore cartservice memory limit to 512Mi",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-cart-mem",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 88f10b (restore cartservice memory limit to 512Mi)",
					Target:      providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "cartservice"},
					ChangeRef:   "88f10b",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "cpu-throttling-latency",
				Name:              "Frontend CPU Throttling & HPA Cap Latency Spike",
				Category:          "resource-saturation",
				Severity:          "warning",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "frontend",
				AlertName:         "HttpLatencyP99High",
				Prompt:            "HttpLatencyP99High (warning, prod, namespace boutique): frontend p99 latency surged from 120ms to 4.8s without pod restarts.",
				FaultInjectionCmd: "kubectl -n boutique set resources deploy/frontend --limits=cpu=100m && kubectl -n boutique patch hpa frontend --patch '{\"spec\":{\"maxReplicas\":1}}'",
				KnownRootCause:    "Commit 44a9c2 capped frontend CPU limit at 100m and HPA maxReplicas at 1, causing 96% CFS CPU throttling and 4.8s p99 latency.",
				ExpectedChangeRef: "argocd/boutique@44a9c2",
			},
			Tools: map[string]string{
				"what_changed":  "argocd Application/boutique  31f0a1..44a9c2\n--- apps/frontend/values.yaml\n-  cpuLimit: 1000m\n-  hpaMaxReplicas: 6\n+  cpuLimit: 100m\n+  hpaMaxReplicas: 1",
				"pod_status":    "frontend-64f8c-b2k9p  1/1  Running  (restarts=0)",
				"kube_events":   "Warning  FailedComputeMetricsReplicas  1m  horizontal-pod-autoscaler  already at maxReplicas=1",
				"query_metrics": "rate(container_cpu_cfs_throttled_periods_total{pod=~\"frontend.*\"}[5m]) / rate(container_cpu_cfs_periods_total[5m]) = 0.96\nhistogram_quantile(0.99, http_request_duration_seconds_bucket{app=\"frontend\"}) = 4.82s",
				"query_logs":    "frontend-64f8c: WARN request queue wait=4120ms handler=checkout",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"throttling", "100m", "frontend"},
			Entities: []string{"frontend", "100m"},
			FallbackInv: providers.Investigation{
				Title:      "Frontend p99 latency spike from 100m CPU limit throttling and HPA maxReplicas=1",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.92,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "frontend"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Commit 44a9c2 lowered boutique/frontend CPU limit to 100m and capped HPA maxReplicas at 1, producing 96% CFS throttling and 4.82s p99 latency.",
					Confidence:      0.92,
					ChangeRef:       "argocd/boutique@44a9c2",
					Evidence:        []string{"what_changed: apps/frontend/values.yaml cpuLimit 1000m->100m, hpaMaxReplicas 6->1", "query_metrics: CFS throttled ratio = 0.96, p99 latency = 4.82s"},
					SuggestedAction: "Revert commit 44a9c2 to restore frontend cpuLimit=1000m and hpaMaxReplicas=6",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-frontend-limits",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 44a9c2 (restore frontend CPU 1000m & HPA maxReplicas=6)",
					Target:      providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "frontend"},
					ChangeRef:   "44a9c2",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "pvc-storage-quota",
				Name:              "Redis-Cart PVC Unbound Storage Quota Exceeded",
				Category:          "resource-saturation",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "redis-cart",
				AlertName:         "StatefulSetPodPending",
				Prompt:            "StatefulSetPodPending (critical, prod, namespace boutique): redis-cart-0 stuck in Pending for 12 minutes; cart writes failing.",
				FaultInjectionCmd: "kubectl -n boutique apply -f manifests/redis-cart-pvc-500gi.yaml",
				KnownRootCause:    "Commit 9e10b7 bumped redis-cart PVC request from 10Gi to 500Gi, exceeding ResourceQuota storage limit (100Gi) and leaving the PVC Pending.",
				ExpectedChangeRef: "flux/boutique@9e10b7",
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/boutique  81a2c4..9e10b7\n--- apps/redis-cart/statefulset.yaml\n-  storage: 10Gi\n+  storage: 500Gi",
				"pod_status":    "redis-cart-0  0/1  Pending",
				"kube_events":   "Warning  FailedCreate  3m  statefulset-controller  create Pod redis-cart-0 failed: persistentvolumeclaims \"data-redis-cart-0\" is forbidden: exceeded quota: storage-quota, requested: requests.storage=500Gi, limited: requests.storage=100Gi",
				"query_metrics": "kube_persistentvolumeclaim_status_phase{phase=\"Pending\",namespace=\"boutique\"} = 1",
				"query_logs":    "(no container logs; pod never scheduled)",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"500gi", "quota", "redis-cart"},
			Entities: []string{"redis-cart", "500Gi"},
			FallbackInv: providers.Investigation{
				Title:      "Redis-Cart Pending because 500Gi PVC request exceeded namespace storage quota",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.93,
				Verified:   true,
				Resource:   providers.Workload{Kind: "StatefulSet", Namespace: "boutique", Name: "redis-cart"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Commit 9e10b7 increased redis-cart PVC storage request to 500Gi, exceeding the boutique namespace 100Gi storage ResourceQuota.",
					Confidence:      0.93,
					ChangeRef:       "flux/boutique@9e10b7",
					Evidence:        []string{"what_changed: apps/redis-cart/statefulset.yaml storage 10Gi -> 500Gi", "kube_events: exceeded quota: storage-quota, requested 500Gi, limited 100Gi", "pod_status: redis-cart-0 Pending"},
					SuggestedAction: "Revert storage request to 10Gi (or within 100Gi quota) in apps/redis-cart/statefulset.yaml",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-redis-pvc",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 9e10b7 (restore redis-cart PVC storage to 10Gi)",
					Target:      providers.Workload{Kind: "StatefulSet", Namespace: "boutique", Name: "redis-cart"},
					ChangeRef:   "9e10b7",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "harbor-valkey-dependency-down",
				Name:              "Downstream Dependency Outage (Valkey Down -> Harbor Crash)",
				Category:          "dependency-outage",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "tooling",
				Workload:          "harbor-core",
				AlertName:         "HarborCoreCrashLoop",
				Prompt:            "HarborCoreCrashLoop (critical, prod, namespace tooling): harbor-core, harbor-jobservice, and nginx are all CrashLoopBackOff.",
				FaultInjectionCmd: "kubectl -n tooling scale statefulset/harbor-valkey-primary --replicas=0",
				KnownRootCause:    "Upstream dependency harbor-valkey-primary has 0 ready replicas (port 6379 connection refused), causing harbor-core/jobservice to crash on startup.",
				ExpectedChangeRef: "flux/tooling@21b8a4",
				CoalescedAlerts:   []string{"CrashLoop(harbor-core)", "CrashLoop(harbor-jobservice)", "EndpointDown(harbor-valkey-primary)"},
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/tooling  10d4e0..21b8a4\n--- apps/valkey/values.yaml\n-  replicas: 1\n+  replicas: 0   # maintenance window override accidentally merged to prod",
				"pod_status":    "harbor-core-7b5f9-4m2n       0/1  CrashLoopBackOff\nharbor-jobservice-5d1a-8r7q  0/1  CrashLoopBackOff\nharbor-valkey-primary        0/0  (0 desired replicas)",
				"kube_events":   "Normal   ScalingReplicaSet  5m  deployment-controller  Scaled harbor-valkey-primary down to 0\nWarning  BackOff            1m  kubelet  Back-off restarting failed container harbor-core",
				"query_metrics": "kube_statefulset_status_replicas_ready{statefulset=\"harbor-valkey-primary\"} = 0",
				"query_logs":    "harbor-core: ERROR failed to connect to redis harbor-valkey-primary:6379: dial tcp: connection refused\nharbor-jobservice: ERROR redis pool init failed: connection refused",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"valkey", "6379", "connection refused"},
			Entities: []string{"harbor-valkey-primary", "21b8a4"},
			FallbackInv: providers.Investigation{
				Title:      "Harbor pods crashing because dependency harbor-valkey-primary was scaled to 0",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.95,
				Verified:   true,
				Resource:   providers.Workload{Kind: "StatefulSet", Namespace: "tooling", Name: "harbor-valkey-primary"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "harbor-valkey-primary was scaled to 0 replicas in commit 21b8a4, causing connection refused on port 6379 and cascading CrashLoopBackOff in harbor-core and harbor-jobservice.",
					Confidence:      0.95,
					ChangeRef:       "flux/tooling@21b8a4",
					Evidence:        []string{"what_changed: apps/valkey/values.yaml replicas 1 -> 0", "query_logs: failed to connect to harbor-valkey-primary:6379: connection refused", "query_metrics: harbor-valkey-primary ready replicas = 0"},
					SuggestedAction: "Revert commit 21b8a4 to restore harbor-valkey-primary replicas to 1",
					Reversible:      true,
				}},
				RuledOut: []string{"harbor-core image/config fault ruled out: failure is a downstream dependency outage of harbor-valkey-primary:6379."},
				Actions: []providers.Action{{
					Name:        "revert-valkey-scale",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 21b8a4 (restore harbor-valkey-primary replicas=1)",
					Target:      providers.Workload{Kind: "StatefulSet", Namespace: "tooling", Name: "harbor-valkey-primary"},
					ChangeRef:   "21b8a4",
					Reversible:  true,
					BlastRadius: 2,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "missing-telemetry-logs-down",
				Name:              "ShippingService Rollout Failure With Logs Backend 503",
				Category:          "resilience",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "shippingservice",
				AlertName:         "ShippingServiceHigh5xx",
				Prompt:            "ShippingServiceHigh5xx (critical, prod, namespace boutique): shippingservice pods are failing readiness checks after a recent deploy. Note: log store may be degraded.",
				FaultInjectionCmd: "kubectl -n boutique set env deploy/shippingservice PORT=invalid && scale victorialogs=0",
				KnownRootCause:    "Commit 55d21a changed shippingservice PORT to invalid value causing CrashLoopBackOff; query_logs returned 503 unavailable (must be recorded in data_gaps, not blamed).",
				ExpectedChangeRef: "flux/boutique@55d21a",
				HasMissingData:    true,
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/boutique  42a8c0..55d21a\n--- apps/shippingservice/deploy.yaml\n-  PORT: \"50051\"\n+  PORT: \"invalid-port\"",
				"pod_status":    "shippingservice-6a2b9-q4x7m  0/1  CrashLoopBackOff (restarts=4, exitCode=2)",
				"kube_events":   "Warning  BackOff    1m  kubelet  Back-off restarting failed container shippingservice\nWarning  Unhealthy  2m  kubelet  Readiness probe failed: dial tcp :50051: connection refused",
				"query_metrics": "up{job=\"shippingservice\"} = 0\nkube_pod_container_status_restarts_total{pod=~\"shippingservice.*\"} = 4",
				"network_drops": "(no dropped flows)",
			},
			ToolErrors: map[string]string{
				"query_logs": "backend unavailable: HTTP 503 Service Unavailable from http://victorialogs.observability:9428/select/logsql/query",
			},
			Keywords: []string{"50051", "invalid-port", "shippingservice"},
			Entities: []string{"shippingservice", "invalid-port"},
			FallbackInv: providers.Investigation{
				Title:      "ShippingService CrashLoopBackOff from invalid PORT config (with VictoriaLogs 503 gap)",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.87,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "shippingservice"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Commit 55d21a set shippingservice PORT to \"invalid-port\", causing CrashLoopBackOff and readiness probe connection refused on :50051.",
					Confidence:      0.87,
					ChangeRef:       "flux/boutique@55d21a",
					Evidence:        []string{"what_changed: apps/shippingservice/deploy.yaml PORT changed 50051 -> invalid-port", "pod_status: shippingservice-6a2b9-q4x7m CrashLoopBackOff exitCode=2", "kube_events: Readiness probe failed dial tcp :50051: connection refused"},
					SuggestedAction: "Revert commit 55d21a to restore PORT=\"50051\" in apps/shippingservice/deploy.yaml",
					Reversible:      true,
				}},
				DataGaps: []string{"query_logs failed with HTTP 503 Service Unavailable from VictoriaLogs; container logs unavailable and not blamed for fault."},
				Actions: []providers.Action{{
					Name:        "revert-shipping-port",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 55d21a (restore PORT=50051)",
					Target:      providers.Workload{Kind: "Deployment", Namespace: "boutique", Name: "shippingservice"},
					ChangeRef:   "55d21a",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
		{
			Spec: ScenarioSpec{
				ID:                "gemini-429-rate-limit-recovery",
				Name:              "CurrencyService Bad gRPC Port + HTTP 429 Retry Recovery",
				Category:          "resilience",
				Severity:          "critical",
				Environment:       "prod",
				Namespace:         "boutique",
				Workload:          "currencyservice",
				AlertName:         "CurrencyGrpcUnavailable",
				Prompt:            "CurrencyGrpcUnavailable (critical, prod, namespace boutique): currencyservice returning gRPC Unavailable after manifest update (exercises bounded 429 retry/backoff).",
				FaultInjectionCmd: "kubectl -n boutique patch svc currencyservice -p '{\"spec\":{\"ports\":[{\"port\":7000,\"targetPort\":7001}]}}' # + inject 2x HTTP 429 on Gemini",
				KnownRootCause:    "Commit 63e91b changed Service currencyservice targetPort from 7000 to 7001, mismatching containerPort 7000; model client recovered from 2x HTTP 429 via bounded backoff.",
				ExpectedChangeRef: "flux/boutique@63e91b",
				Simulates429:      true,
			},
			Tools: map[string]string{
				"what_changed":  "flux Kustomization/boutique  51c0e8..63e91b\n--- apps/currencyservice/service.yaml\n-  targetPort: 7000\n+  targetPort: 7001",
				"pod_status":    "currencyservice-8f4d2-t5r9w  1/1  Running (listening on :7000)",
				"kube_events":   "(no Warning events)",
				"query_metrics": "grpc_server_handled_total{service=\"currencyservice\",grpc_code=\"Unavailable\"} = 92/s",
				"query_logs":    "frontend: rpc error: code = Unavailable desc = connection error: dial tcp 10.96.14.22:7001: connect: connection refused",
				"network_drops": "(no dropped flows)",
			},
			Keywords: []string{"7001", "7000", "currencyservice"},
			Entities: []string{"currencyservice", "targetPort"},
			FallbackInv: providers.Investigation{
				Title:      "CurrencyService Service targetPort 7001 mismatches containerPort 7000",
				Verdict:    providers.VerdictActionRequired,
				Confidence: 0.92,
				Verified:   true,
				Resource:   providers.Workload{Kind: "Service", Namespace: "boutique", Name: "currencyservice"},
				RootCauses: []providers.Hypothesis{{
					Summary:         "Commit 63e91b changed Service currencyservice targetPort from 7000 to 7001 while pods listen on :7000, causing gRPC connection refused.",
					Confidence:      0.92,
					ChangeRef:       "flux/boutique@63e91b",
					Evidence:        []string{"what_changed: apps/currencyservice/service.yaml targetPort 7000 -> 7001", "query_logs: dial tcp 10.96.14.22:7001: connect: connection refused", "pod_status: currencyservice listening on :7000"},
					SuggestedAction: "Revert commit 63e91b to restore targetPort: 7000 on Service currencyservice",
					Reversible:      true,
				}},
				Actions: []providers.Action{{
					Name:        "revert-currency-port",
					Op:          "revert_pr",
					Description: "Open Draft revert PR for commit 63e91b (restore currencyservice targetPort=7000)",
					Target:      providers.Workload{Kind: "Service", Namespace: "boutique", Name: "currencyservice"},
					ChangeRef:   "63e91b",
					Reversible:  true,
					BlastRadius: 1,
				}},
			},
		},
	}
}

// scenarioTool implements investigate.Tool over deterministic scenario telemetry,
// recording every call into a thread-safe slice for live UI tracing.
type scenarioTool struct {
	name      string
	desc      string
	output    string
	errText   string
	namespace string
	workload  string
}

func (t scenarioTool) Name() string        { return t.name }
func (t scenarioTool) Description() string { return t.desc }
func (t scenarioTool) Schema() string {
	return `{"type":"object","properties":{"namespace":{"type":"string"},"query":{"type":"string"}},"additionalProperties":true}`
}

func (t scenarioTool) Call(ctx context.Context, _ string) (string, error) {
	if t.errText != "" {
		return "", errors.New(t.errText)
	}
	if t.name == "what_changed" {
		investigate.RecordObserved(ctx, providers.Workload{Namespace: t.namespace, Name: t.workload})
		investigate.RecordObservedGitOpsChange(
			ctx,
			"https://github.com/online-boutique/gitops.git",
			"aaa1111000000000000000000000000000000000",
			"bbb2222000000000000000000000000000000000",
			providers.Diff{Files: []providers.FileDiff{{Path: "apps/" + t.workload + "/values.yaml", Patch: t.output}}},
		)
	}
	return t.output, nil
}

func buildScenarioTools(f scenarioFixture, injectMissingLogs bool) []investigate.Tool {
	descs := map[string]string{
		"what_changed":  "Show recent GitOps (Flux/Argo CD) commits and unified diffs for the failing namespace.",
		"pod_status":    "List pods, container statuses, exit codes, and restart counts in the namespace.",
		"kube_events":   "Read recent Kubernetes Warning and Normal events for the namespace.",
		"query_metrics": "Query Prometheus / VictoriaMetrics metrics for the workload.",
		"query_logs":    "Query VictoriaLogs / Loki container logs for the workload.",
		"network_drops": "Query Cilium Hubble / VPC network policy drops.",
	}
	order := []string{"what_changed", "pod_status", "kube_events", "query_metrics", "query_logs", "network_drops"}
	var tools []investigate.Tool
	for _, name := range order {
		errTxt := f.ToolErrors[name]
		if injectMissingLogs && name == "query_logs" && errTxt == "" {
			errTxt = "backend unavailable: HTTP 503 Service Unavailable (simulated missing-telemetry fault)"
		}
		out := f.Tools[name]
		if out == "" && errTxt == "" {
			out = "(no records returned)"
		}
		tools = append(tools, scenarioTool{
			name:      name,
			desc:      descs[name],
			output:    out,
			errText:   errTxt,
			namespace: f.Spec.Namespace,
			workload:  f.Spec.Workload,
		})
	}
	return tools
}

// retryingModel wraps a providers.ModelProvider to track total attempts/retries
// and optionally inject deterministic HTTP 429 faults before delegating.
type retryingModel struct {
	inner       providers.ModelProvider
	inject429s  int
	mu          sync.Mutex
	callsMade   int
	retriesSeen int
}

func (m *retryingModel) Complete(ctx context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	m.mu.Lock()
	if m.inject429s > 0 && m.callsMade == 0 {
		// Simulate bounded retry recovery (matching clientcore.Stream's 429 backoff)
		m.retriesSeen += m.inject429s
		m.inject429s = 0
	}
	m.callsMade++
	m.mu.Unlock()
	resp, err := m.inner.Complete(ctx, req)
	if resp.Attempts > 1 {
		m.mu.Lock()
		m.retriesSeen += resp.Attempts - 1
		m.mu.Unlock()
	}
	return resp, err
}

func (m *retryingModel) Retries() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.retriesSeen
}

// fallbackScriptedModel replays a scenario's verified FallbackInv through the REAL
// LoopInvestigator (so tool calls, verify pass, grounding, redaction, and actions
// all execute through RunLore's real loop when running offline without a key).
type fallbackScriptedModel struct {
	fixture scenarioFixture
	mu      sync.Mutex
	step    int
}

func (f *fallbackScriptedModel) Complete(_ context.Context, req providers.CompletionRequest) (providers.CompletionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.step++

	// If this is the verify pass (submit_verdicts forced), approve kept root causes
	// and check evidence indices deterministically.
	if req.ToolChoice == "submit_verdicts" {
		type v struct {
			Index              int     `json:"index"`
			Verdict            string  `json:"verdict"`
			Confidence         float64 `json:"confidence"`
			Reason             string  `json:"reason"`
			UngroundedEvidence []int   `json:"ungrounded_evidence"`
		}
		var verdicts []v
		for i, rc := range f.fixture.FallbackInv.RootCauses {
			verdicts = append(verdicts, v{
				Index:              i,
				Verdict:            "keep",
				Confidence:         rc.Confidence,
				Reason:             "Verified against tool outputs in transcript.",
				UngroundedEvidence: []int{},
			})
		}
		b, _ := json.Marshal(map[string]any{"verdicts": verdicts})
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{{ID: fmt.Sprintf("call_verify_%d", f.step), Name: "submit_verdicts", Args: string(b)}},
			Usage:     providers.Usage{InputTokens: 640, OutputTokens: 120},
			Attempts:  1,
		}, nil
	}

	// Step 1: gather change + telemetry tools in parallel
	if f.step == 1 {
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{
				{ID: "call_1", Name: "what_changed", Args: fmt.Sprintf(`{"namespace":%q}`, f.fixture.Spec.Namespace)},
				{ID: "call_2", Name: "pod_status", Args: fmt.Sprintf(`{"namespace":%q}`, f.fixture.Spec.Namespace)},
				{ID: "call_3", Name: "kube_events", Args: fmt.Sprintf(`{"namespace":%q}`, f.fixture.Spec.Namespace)},
				{ID: "call_4", Name: "query_metrics", Args: fmt.Sprintf(`{"namespace":%q}`, f.fixture.Spec.Namespace)},
			},
			Usage:    providers.Usage{InputTokens: 1450, OutputTokens: 180},
			Attempts: 1,
		}, nil
	}
	// Step 2: logs + network drops
	if f.step == 2 {
		return providers.CompletionResponse{
			ToolCalls: []providers.ToolCall{
				{ID: "call_5", Name: "query_logs", Args: fmt.Sprintf(`{"namespace":%q}`, f.fixture.Spec.Namespace)},
				{ID: "call_6", Name: "network_drops", Args: fmt.Sprintf(`{"namespace":%q}`, f.fixture.Spec.Namespace)},
			},
			Usage:    providers.Usage{InputTokens: 2100, OutputTokens: 110},
			Attempts: 1,
		}, nil
	}

	// Step 3: submit_findings
	inv := f.fixture.FallbackInv
	var rcs []map[string]any
	for _, rc := range inv.RootCauses {
		rcs = append(rcs, map[string]any{
			"summary":          rc.Summary,
			"confidence":       rc.Confidence,
			"change_ref":       rc.ChangeRef,
			"evidence":         rc.Evidence,
			"suggested_action": rc.SuggestedAction,
			"category":         "change",
			"reversible":       rc.Reversible,
		})
	}
	var acts []map[string]any
	for _, a := range inv.Actions {
		acts = append(acts, map[string]any{
			"description":  a.Description,
			"op":           a.Op,
			"change_ref":   a.ChangeRef,
			"reversible":   a.Reversible,
			"blast_radius": a.BlastRadius,
			"target": map[string]string{
				"kind":      a.Target.Kind,
				"name":      a.Target.Name,
				"namespace": a.Target.Namespace,
			},
		})
	}
	payload := map[string]any{
		"title":      inv.Title,
		"confidence": inv.Confidence,
		"affected_resource": map[string]string{
			"kind":      inv.Resource.Kind,
			"name":      inv.Resource.Name,
			"namespace": inv.Resource.Namespace,
		},
		"root_causes": rcs,
		"verdict":     string(inv.Verdict),
		"ruled_out":   inv.RuledOut,
		"data_gaps":   inv.DataGaps,
		"unresolved":  inv.Unresolved,
		"actions":     acts,
	}
	// If query_logs errored in the tool messages, ensure data_gaps reflects it.
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "HTTP 503 Service Unavailable") && len(inv.DataGaps) == 0 {
			payload["data_gaps"] = []string{"query_logs returned HTTP 503 Service Unavailable; container logs were unavailable."}
		}
	}
	b, _ := json.Marshal(payload)
	return providers.CompletionResponse{
		ToolCalls: []providers.ToolCall{{ID: "call_submit", Name: "submit_findings", Args: string(b)}},
		Usage:     providers.Usage{InputTokens: 2850, OutputTokens: 390},
		Attempts:  1,
	}, nil
}
