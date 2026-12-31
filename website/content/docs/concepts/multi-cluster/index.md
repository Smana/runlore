---
title: Multi-Cluster Architecture
weight: 25
description: "Hub-and-spoke multi-cluster architecture for RunLore — zero spoke agents, fail-closed routing, per-cluster isolation, scoped signals, and cross-cluster learning."
---

One central `lore serve` deployment investigates incidents across an entire fleet of Kubernetes
clusters without installing any agent pods on the spokes. Every inbound alert is resolved
fail-closed to a registered cluster, isolated inside that cluster's `ClusterScope` during the
ReAct loop, and fed back into one shared, environment-scoped knowledge base so a failure
diagnosed on `prod-eu` answers the same failure on `prod-us` in seconds.

> This page explains the **architecture and isolation model**. For full YAML configuration,
> EKS IAM setup, NetworkPolicy egress examples, and CLI probes, see
> [Multi-Cluster Configuration]({{< relref "/docs/configuration/multi-cluster.md" >}}). For the
> core single-cluster React → Investigate → Learn loop, see
> [Architecture]({{< relref "/docs/concepts/architecture/index.md" >}}).

![RunLore multi-cluster architecture — hub-and-spoke control plane, zero spoke agents, per-cluster isolation, and shared learning](runlore-multi-cluster.svg)

## Hub-and-spoke topology

RunLore splits responsibilities cleanly between a **hub control plane** and **agentless spokes**:

- **Hub (management cluster):** runs a single `lore serve` installation (single replica or
  leader-elected HA). It owns alert ingress, cluster routing, the serialized investigation queue,
  model calls, per-cluster GitOps watches, periodic cluster health probes, the shared OKF
  knowledge catalog, and chat/webhook delivery.
- **Spokes (workload clusters):** run **zero RunLore pods**. Each remote cluster installs only the
  read-only `runlore-reader` Helm chart — RBAC manifests granting the exact same read-only surface
  as the main chart (Flux/Argo CRDs, events, pod status/metadata, nodes, controller ownership, and
  `resourceSpecRules`), **zero `secrets`**, **zero `configmaps`**, **zero write verbs**, and
  namespaced `pods/log` access limited strictly to `podLogNamespaces` (default: `[flux-system]`).

When `clusters.registry` is unset, RunLore runs in single-cluster mode with identical behaviour to
a standalone install. Internally, both modes execute the same code path: single-cluster mode is a
degenerate `ClusterScopes` map containing one entry keyed under `""`.

## Registry identity and in-process authentication

Once `clusters.registry` is configured, **only listed entries are ever read** — including the hub
cluster itself, which participates only if you register an `in_cluster` entry (at most one is
allowed).

Because RunLore ships as a distroless static Go binary with no shell and no `kubectl`/cloud CLI
binaries, every remote cluster authenticates **in-process** without `exec` plugins:

| `auth.type` | Credential mechanism | Typical use |
|---|---|---|
| `in_cluster` | Pod ServiceAccount token (`rest.InClusterConfig`) | Local management (`hub`) cluster |
| `eks` | In-process presigned AWS STS token (`k8s-aws-v1.…`, 10 min cache) backed by a per-`(role_arn, region)` `RoleCache` (`AssumeRole` + `TagSession`, session name `runlore-<pod>`) | Cross-account / cross-region EKS spokes (maps to `Group: runlore-reader` via EKS Access Entry) |
| `bearer_token_file` | Mounted token file re-read automatically on rotation (`BearerTokenFile`) | Non-EKS spokes or short-lived externally synced tokens |
| `kubeconfig` | Static token or client certificate from `{path, context}` (`exec`, `auth-provider`, and `insecure-skip-tls-verify` refused) | Existing static cluster credentials |

Every remote transport enforces an explicit CA (`ca_file` or inline `ca_data`, no `insecure`
escape hatch), optional `proxy_url` (`http`, `https`, `socks5`) and `tls_server_name` for private
endpoints behind egress proxies, and a `noRedirectWrapper` that refuses HTTP 3xx redirects so a
compromised endpoint cannot steer API calls toward cloud metadata or link-local services.

## Fail-closed routing and key isolation

Alert routing runs **before** the trigger policy, deduplication, and coalescing:

```mermaid
flowchart TD
    A["Inbound alert webhook<br/>(Alertmanager · Grafana · Custom)"] --> R{"First non-empty key in<br/>clusters.cluster_labels"}
    R -- "none present" --> U1["Unroutable (no_label)"]
    R -- "value v" --> E{"Exact match in<br/>clusters.registry[]?"}
    E -- "no" --> U2["Unroutable (not_configured)"]
    E -- "yes" --> S["Stamp Request.Cluster = v<br/>Override Environment = entry.environment<br/>Re-key TriggerKey (cluster) &amp; KnowledgeKey (env)"]
    S --> P["Trigger policy · per-cluster dedup<br/>per-cluster coalescer &amp; queue · optional hourly cap"]
    U1 --> M{"Would trigger policy<br/>investigate alert?"}
    U2 --> M
    M -- "yes" --> N["Deliver 'Not investigated'<br/>(rate-limited) + metric"]
    M -- "no" --> D["Drop silently + metric"]
```

Three invariants hold across the entire ingress path:

1. **No silent fallback:** an alert missing its cluster label or naming an unregistered cluster
   never falls back to `in_cluster` or another spoke. It increments
   `runlore_alerts_unrouted_total{reason,reported}` and either reports "Not investigated" (when the
   trigger policy would have admitted it) or drops silently. PagerDuty incidents carry no alert
   labels and are therefore unroutable in multi-cluster mode.
2. **Registry `environment` is authoritative:** the matched entry's `environment` overwrites
   `Request.Environment` before the trigger policy evaluates the alert, preventing a noisy or
   mislabelled alert from promoting a staging incident into production or suppressing a production
   one. The alert's original label remains in `Labels` for model context.
3. **Strict per-cluster isolation, per-environment learning:** operational keys (`TriggerKey`,
   dedup, coalescer grouping, queue deduplication, silences, recurrence, and optional
   `max_investigations_per_hour`) are qualified by **cluster**, so alerts from `prod-eu` and
   `prod-us` never coalesce or merge in the queue. By contrast, `KnowledgeKey` is qualified by
   **environment**, so the same failure across `prod-eu` and `prod-us` deduplicates into a single
   KB pull request while `staging` never suppresses `production`.

Per-cluster GitOps failure watches (`Flux` / `Argo CD`) bypass label lookup entirely — each
watcher is wired to its registry entry and stamps `Cluster` and `Environment` directly before
entering per-cluster debounce and deduplication.

## Per-cluster isolation (`ClusterScope` and `signalscope`)

At startup, RunLore constructs one `ClusterScope` per registered entry (clients are built eagerly,
while discovery stays lazy so startup never blocks on unreachable spokes). When the worker pops a
request from the queue, `LoopInvestigator` looks up `ClusterScopes[Request.Cluster]` and merges
only that cluster's tools with the shared tools for the duration of the investigation:

| Scope | Bound per cluster (`ClusterScope`) | Shared across the hub |
|---|---|---|
| **Kubernetes & GitOps** | `what_changed`, `gitops_resource_status`, `gitops_tree`, `pod_status`, `kube_events`, `pod_logs`, `controller_logs`, `resource_spec`, `list_resources`, `workload_ownership`, `incident_timeline` (fuses GitOps, Kubernetes events, and optional cloud), recall `CulpritChecker`, `KindScope` | — |
| **Cloud** | `cloud_what_changed`, `cloud_resource_health` (from the entry's `cloud:` block; `in_cluster` inherits top-level `cloud:`, spokes without `cloud:` have no cloud tools) | — |
| **Network** | `network_drops` (`in_cluster` entry only) | — |
| **Observability & Git** | `signalscope.Scope` propagated via `context.Context` (defaults to `{cluster: <name>}`) | `query_metrics`, `query_metrics_range`, `discover_metrics`, `alert_rule`, `query_logs`, `logs_error_summary`, `discover_log_fields`, `source_diff`, `kb_search`, MCP tools |

Central metrics and logs backends normally aggregate every cluster in one store. `signalscope`
prevents cross-cluster bleed in three layers:

1. **Trusted prompt hint (always on):** injects a scope line outside the untrusted alert block
   telling the model the exact cluster, environment, and selector filters.
2. **Mixed-result warning flag (always on):** inspects returned series/log fields and appends an
   explicit warning whenever results include another cluster's value.
3. **Backend enforcement (opt-in `scope: enforce`):** injects the cluster's scope labels directly
   into backend requests (`extra_label` for VictoriaMetrics, `extra_filters` for VictoriaLogs,
   stream matchers for Loki, `bool.filter` `term` clauses for Elasticsearch/OpenSearch; refused at
   config validation on Prometheus, which silently ignores unknown parameters).

## HA leadership, isolated watches, and fault containment

A multi-cluster deployment must never let one unreachable spoke degrade the hub or stall healthy
clusters:

- **Leader election and standby proxying:** in multi-replica HA, only the elected leader runs the
  investigation queue, periodic probes, and per-cluster GitOps informers. Follower pods stay ready
  (`/readyz` checks process and catalog health, never leadership or remote clusters) and proxy
  inbound webhooks to the leader. `MarkWatchesActive()` and `MarkWatchesInactive()` toggle watch
  reporting on leadership transitions so standbys never emit false-zero
  `runlore_cluster_watch_up` series.
- **Trimmed per-cluster informers:** each watched entry gets its own dynamic informer factory and
  reflector backoff — supporting mixed Flux and Argo CD fleets via per-entry `gitops.engine` and
  `gitops.watch` (omitted / `null` inherits `sources.gitops.enabled`). `SetTransform` strips `metadata.managedFields`,
  `kubectl.kubernetes.io/last-applied-configuration`, and `spec.values` before objects enter the
  cache to keep hub memory bounded across large fleets.
- **Independent probes and transport circuit breakers:** the leader probes every registered
  cluster at startup and every 5 minutes (`/version` + `SelfSubjectAccessReview` for every
  required permission), exporting `runlore_cluster_up{cluster}` and `runlore_cluster_watch_up{cluster}`.
  Each entry's investigation-tool `rest.Config` copy is wrapped in a per-cluster circuit breaker
  (probes, watches, and executor bypass it): 3 consecutive transport errors open the breaker for
  30 seconds before allowing a half-open trial, and a healthy probe resets it immediately. Failed
  cluster reads degrade cleanly into investigation gaps while central metrics, logs, Git, and KB
  tools still complete the diagnosis.

## Shared knowledge and cross-cluster learning

All clusters share one Git-backed OKF knowledge catalog, indexed into bleve BM25 on the hub, so
operational memory compounds across the fleet without leaking across environments:

- **Automatic environment scoping:** in multi-cluster mode, the curator stamps
  `environments: [<incident environment>]` on every drafted KB entry. It never writes `clusters:`
  automatically — human reviewers add `clusters:` during PR review only when a lesson is genuinely
  specific to one cluster (for example a single cluster's legacy proxy or node pool).
- **Fail-closed recall, open search:** instant recall and near-miss matching fire only when the
  incident's environment (and cluster, if `clusters:` is set) matches the entry's lists; a scoped
  entry never fires when the environment is unknown. `kb_search` still surfaces out-of-scope
  entries labelled as cross-environment evidence (`does not match`), so a failure already seen in
  `staging` informs a `production` investigation without short-circuiting it.
- **Pooled trust with per-cluster attribution:** the outcome ledger records both `cluster` and
  `environment` on every episode; Bayesian decay pools trust across clusters sharing an entry
  while exposing per-cluster breakdowns in the KB UI and `lore kb`.

## Safety and trust boundaries

Multi-cluster mode preserves RunLore's read-only-first posture across every boundary:

- **Zero write RBAC on spokes:** `runlore-reader` grants no write verbs anywhere, and CI
  (`internal/docsguard`) pins its `ClusterRole` rules to match the main chart with zero `secrets`,
  `configmaps`, or wildcards.
- **Hub-only cluster mutations:** `actions.enabled: true` is rejected at config load on any entry
  other than `in_cluster`. `LoopInvestigator` stamps `Action.Cluster` server-side from
  `Request.Cluster` (never from model output), the executor guard refuses any other cluster, and
  findings for remote spokes automatically downgrade their effective action mode to `suggest` (no
  Approve button). `revert_pr` remains available for any cluster because it opens a human-reviewed
  Git pull request rather than mutating a live API server.
- **Explicit network egress:** in permissive NetworkPolicy mode, the Helm chart derives egress
  ports from every `clusters.registry[].server` and `proxy_url`; in strict mode (and for
  port-mapping in-cluster proxies), operators declare explicit `extraEgress` rules alongside HTTPS
  egress for AWS STS when using `auth.type: eks`.

## Next steps

- **[Multi-Cluster Configuration]({{< relref "/docs/configuration/multi-cluster.md" >}})** — full
  `clusters:` schema, `runlore-reader` Helm install, EKS Access Entry + IAM policies, NetworkPolicy
  egress, and `lore clusters` / `--cluster` CLI usage.
- **[Security Model]({{< relref "/docs/security/security-model.md" >}})** — read-only boundary,
  redaction, and the server-authoritative action gate.
- **[Observability]({{< relref "/docs/operations/observability.md" >}})** — Prometheus metrics and
  alerts for `runlore_cluster_up`, `runlore_cluster_watch_up`, and `runlore_alerts_unrouted_total`.
