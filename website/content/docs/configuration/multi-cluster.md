---
title: Multi-Cluster
weight: 30
description: "Run one RunLore install across many Kubernetes clusters — alert routing, in-process auth, network egress, signal and knowledge scoping, and observability."
---

One `lore serve` install can investigate incidents across many Kubernetes clusters when
`clusters:` is configured. The alert's labels name the target cluster, and `clusters.registry`
says how to reach it. When `clusters:` is unset, nothing changes — RunLore stays in single-cluster
mode with identical behaviour, keys, and defaults. Once `clusters.registry` is set, only listed
clusters are ever read (including the local cluster if you register an `in_cluster` entry), and an
alert for any other cluster is reported as unroutable rather than falling back to the local one.

> For the hub-and-spoke architecture diagram, isolation model (`ClusterScope` and `signalscope`),
> and HA/trust boundaries, see
> [Multi-Cluster Architecture]({{< relref "/docs/concepts/multi-cluster/index.md" >}}).

## Routing

In multi-cluster mode, RunLore resolves the target cluster from `Request.Labels` before the
trigger policy runs:

1. **`cluster_labels` rule** — RunLore checks the ordered list in `clusters.cluster_labels`
   (default: `[cluster]`). The first label present with a non-empty value wins, and its value must
   equal a registered entry's `name` exactly (case-sensitive).
2. **Environment override** — Once matched, the registry entry's `environment` overwrites
   `Request.Environment` before the trigger policy evaluates the alert. An alert label can neither
   promote a non-production alert into production nor demote a production alert out. The alert's
   original `environment`/`env` label remains in `Labels` for the model to read; any disagreement
   is logged at debug level.
3. **Fail-closed unroutable handling** — If routing fails, RunLore evaluates the trigger policy
   using the alert's own environment label. If the alert would have been investigated, RunLore
   delivers a "Not investigated" message (subject to the existing hourly limiter) with one of two
   reasons; otherwise it drops the alert silently:
   - `the alert carries none of the cluster labels (<labels>)` — none of `cluster_labels` was
     present on the alert.
   - `cluster "<name>" is not configured` — the matched label value does not match any entry in
     `clusters.registry`.

Routing applies uniformly across sources: Alertmanager, Grafana, and custom webhooks route via
their labels; PagerDuty incidents carry no labels and are unroutable in multi-cluster mode; GitOps
watch failures automatically take the entry whose watch produced them.

## Decisions

Every design choice has a default and follows an established convention where one exists:

| Decision | Default | Convention followed |
|---|---|---|
| `clusters:` registry is opt-in; when set, only listed clusters are read, the local one included | no registry | — |
| Target cluster comes from an ordered label list; first present wins; exact match on entry `name` | `cluster_labels: [cluster]` | Alertmanager label routing |
| Each entry holds connection, auth, `environment`, and its own `cloud:` block; one AWS identity serves both the Kubernetes token and AWS reads | — | kubeconfig field names, snake_case |
| Cluster resolves before trigger policy; registry `environment` wins; unroutable alerts report only when they would have been investigated | report | — |
| One isolated, trimmed informer set per cluster on the leader | `gitops.watch: null` (inherits `sources.gitops.enabled`) | client-go per-cluster informers |
| Cluster mutations only on the `in_cluster` entry; cluster stamped server-side on every action; `revert_pr` works for any cluster | `actions.enabled: false` everywhere | GitOps: the agent advises, a human merges |
| Scope line in the seed prompt and flag on mixed results; opt-in enforcement where the backend supports it | `scope: hint` | VictoriaMetrics `extra_label`, VictoriaLogs `extra_filters` |
| KB entries take optional `environments:` and `clusters:`; absent means everywhere | unscoped | Kubernetes: an empty selector matches all |
| Alerts are keyed per cluster, lessons per environment | — | Alertmanager silences matching `cluster` |
| Never coalesce or queue-merge across clusters; optional per-cluster hourly cap | no cap | per-tenant budget |
| Bad config is fatal; an unreachable cluster never is; its reads become gaps | — | controllers: fatal on config, tolerant on network |
| Remote-side RBAC ships as a second Helm chart, `runlore-reader` | — | Helm |
| Main chart passes `config.clusters` through; egress ports derived in permissive mode, `extraEgress` covers strict mode | — | — |
| `lore investigate` and `lore status` take `--cluster <name>`; `lore clusters` lists every entry's probe | — | `argocd cluster list` |
| Eval cases carry `labels:` and a `cluster:` stub | — | — |
| Global `network:` provider binds to the `in_cluster` entry only | — | — |

## Full configuration example

No field under `clusters:` holds a secret. The Helm chart renders `config:` into a ConfigMap
verbatim, so bearer tokens, kubeconfigs, and CA files are mounted via `extraVolumes` (public CA
certificates may also be supplied inline with `ca_data`, which is mutually exclusive with
`ca_file`; there is no `insecure` flag).

```yaml
metrics:
  url: http://vmselect.monitoring.svc.cluster.local:8481/select/0/prometheus
  flavor: victoriametrics
  scope: enforce
logs:
  provider: victorialogs
  url: http://victorialogs.monitoring.svc.cluster.local:9428
  scope: enforce
clusters:
  cluster_labels: [target_cluster, cluster]
  max_investigations_per_hour: 20
  registry:
    - name: platform
      environment: platform
      auth:
        type: in_cluster
      actions:
        enabled: false
    - name: prod-a
      environment: production
      server: https://prod-a-api.egress.svc.cluster.local:443
      tls_server_name: prod-a-api.example.net
      ca_file: /etc/runlore/clusters/prod-a.crt
      proxy_url: http://egress-proxy.platform.svc.cluster.local:3128
      auth:
        type: eks
      cloud:
        provider: aws
        region: eu-central-1
        cluster_name: prod-a-eks
        role_arn: arn:aws:iam::111122223333:role/runlore-reader
      pod_log_namespaces: [flux-system, payments]
      scope:
        metrics:
          cluster: prod-a
        logs:
          cluster: prod-a
    - name: staging-a
      environment: staging
      server: https://staging-a-api.example.net:6443
      ca_file: /etc/runlore/clusters/staging-a.crt
      auth:
        type: bearer_token_file
        token_file: /etc/runlore/clusters/staging-a.token
      pod_log_namespaces: []
```

Configuration invariants are enforced at load time and fail closed:

- Every `name` must be unique and match `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`; `environment` is
  required.
- At most one `in_cluster` entry is allowed; it must not set `server`, `ca_file`, `ca_data`,
  `tls_server_name`, or `proxy_url`.
- `actions.enabled: true` is permitted only on the `in_cluster` entry.
- `proxy_url` accepts `http`, `https`, or `socks5` schemes.
- An entry without `cloud:` has no cloud tools, except the `in_cluster` entry, which inherits the
  top-level `cloud:` block.
- `clusters.registry[].pod_log_namespaces` controls which namespaces `pod_logs` may read on that
  cluster: omitted or `null` inherits `investigation.pod_log_namespaces`, a non-nil list restricts
  `pod_logs` strictly to those namespaces for that cluster, and `[]` disables `pod_logs` on that
  cluster. An entry's `pod_log_namespaces` should match that spoke's `runlore-reader` chart
  `podLogNamespaces`; `lore clusters` probes each cluster against its own list only.

## Remote authentication and RBAC

RunLore ships as a distroless static binary and authenticates in-process without `exec` plugins:

| `auth.type` | Mechanism | Required fields |
|---|---|---|
| `in_cluster` | Pod ServiceAccount token (`rest.InClusterConfig`) | none |
| `eks` | In-process presigned STS EKS token (`k8s-aws-v1.…`), cached 10 min | `server`, CA, `cloud.{provider: aws, region, cluster_name, role_arn}` |
| `bearer_token_file` | Mounted token file, re-read on change (`BearerTokenFile`) | `server`, CA, `auth.token_file` |
| `kubeconfig` | Static token or client cert from `{path, context}` (`exec` and `auth-provider` refused) | `auth.kubeconfig.path` |

### Remote RBAC (`runlore-reader` chart)

Install the read-only RBAC on each remote cluster from the published `runlore-reader` Helm chart:

```bash
helm install runlore-reader oci://ghcr.io/smana/charts/runlore-reader \
  --namespace runlore-reader --create-namespace
```

The chart creates:

- A `ClusterRole` whose default rules match the main `runlore` chart's read-only rules — no
  `secrets` and no `configmaps`. To append custom kinds, set `rbac.extraResourceSpecRules` on the
  main chart and the matching `extraResourceSpecRules` on `runlore-reader` (or mirror
  `rbac.resourceSpecRules` / `resourceSpecRules` to replace the defaults outright). Both charts'
  schemas restrict `verbs` to `get`, `list`, or `watch` only and reject `*` or `secrets` in
  `resources`.
- A `ClusterRoleBinding` targeting `subjects` (default: `[{kind: Group, name: runlore-reader}]`).
- One namespaced `Role` per `podLogNamespaces` entry (default: `[flux-system]`) granting `get`
  and `list` on `pods` and `pods/log`.
- Optionally, a `ServiceAccount` (`serviceAccount.create: true`) and a long-lived token `Secret`
  (`tokenSecret.create: true`) when authenticating via `bearer_token_file`.

### EKS access entry and IAM

On each remote EKS cluster, create an EKS access entry that maps the reader IAM role into the
`runlore-reader` Kubernetes group:

- **Type:** `STANDARD`
- **Principal ARN:** `arn:aws:iam::111122223333:role/runlore-reader`
- **`kubernetes_groups`:** `[runlore-reader]`
- **Access policy:** none (permissions come solely from the `runlore-reader` ClusterRole)

The base role needs `sts:AssumeRole` and `sts:TagSession` on each reader role, and each reader
role's trust policy allows both.

Pod Identity sessions carry session tags, so `AssumeRole` without `sts:TagSession` is denied by
STS. Assumed credentials are cached per role ARN and region (so multiple clusters in one account
share a single `AssumeRole`), with session name `runlore-<pod name>` (truncated to 64 characters)
so remote API audit logs correlate with CloudTrail.

## Network and egress

- **Permissive mode (`networkPolicy.strict: false`, default):** the Helm chart derives egress
  ports automatically from every `clusters.registry[].server` (`https://` without an explicit port
  derives `443`; `:6443` derives `6443`) and `clusters.registry[].proxy_url` (`http`: `80`,
  `https`: `443`, `socks5`: `1080`, or the explicit port).
- **Strict mode (`networkPolicy.strict: true`) and port-mapping proxies:** nothing opens
  automatically for `clusters.registry` in strict mode. Likewise, because Kubernetes NetworkPolicy
  evaluates against the destination *pod* port after Service translation, an in-cluster proxy
  whose pods listen on a different port than its Service requires an explicit `extraEgress` rule:

<!-- docsguard:ignore Helm chart values, not a runlore.yaml -->
```yaml
networkPolicy:
  strict: true
  extraEgress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: platform
          podSelector:
            matchLabels:
              app.kubernetes.io/name: egress-proxy
      ports:
        - protocol: TCP
          port: 3128
```

- **AWS Pod Identity vs. STS:** `networkPolicy.awsPodIdentity: true` renders a
  `CiliumNetworkPolicy` allowing egress to the host entity on port `80` for the EKS Pod Identity
  agent (`169.254.170.23:80`). That policy covers only the local credential fetch; AWS STS
  (`AssumeRole`) calls are ordinary HTTPS traffic on port `443` and require their own egress rule
  when `networkPolicy.strict: true`.

## Metrics and logs scope

Central metrics and logs backends typically store telemetry from every cluster together. Each
registry entry defines its selector labels under `scope.metrics` and `scope.logs` (both default to
`{cluster: <name>}`). Top-level `metrics.scope` and `logs.scope` control how those labels are
applied:

- **`hint` (default):**
  - RunLore injects a scope line into the seed prompt outside the untrusted alert block:
    `Cluster: prod-a (environment: production). Filter every metrics query on {cluster="prod-a"} and every logs query on cluster="prod-a".`
  - Whenever a metrics or logs result spans more than one value of a scope key (or a value other
    than the incident's cluster), RunLore appends a mixed-result warning line to the tool output:
    `Note: these results cover cluster=prod-a, prod-b; this incident is on cluster=prod-a.`
- **`enforce` (opt-in):** keeps the hint and mixed-result flag, and additionally injects the
  cluster's scope labels into every backend query:

| Backend | `scope: enforce` behaviour |
|---|---|
| VictoriaMetrics (`metrics.flavor: victoriametrics` required) | Appends one `extra_label=<k>=<v>` parameter per scope key |
| VictoriaLogs | Appends one `extra_filters` argument per scope key |
| Loki | Injects scope matchers into every stream selector beside the namespace matcher |
| Elasticsearch, OpenSearch | Adds a `term` clause per scope key to `bool.filter` |
| Prometheus | Refused at config validation (Prometheus ignores unknown parameters, so enforcement would silently not apply) |

## Knowledge scoping

OKF knowledge entries accept two optional flat frontmatter lists:

- `environments:` — exact, case-sensitive list of environments (for example `[production]`).
- `clusters:` — exact, case-sensitive list of cluster names (for example `[prod-a]`).

When omitted, an entry applies everywhere, so existing and seeded entries continue to work
unchanged.

- **Curator:** in multi-cluster mode, the curator automatically stamps
  `environments: [<incident env>]` on newly learned entries. It never writes `clusters:`; human
  reviewers add `clusters:` by hand when a lesson is specific to one cluster. Lessons are keyed
  per environment so the same incident on `prod-a` and `prod-b` folds into one KB PR while a
  staging incident never suppresses a production one.
- **Instant recall and near-miss (fail-closed):** a scoped entry fires only when the incident's
  environment — and its cluster, if `clusters:` is set — appear in the entry's lists. A scoped
  entry never fires when the incident's environment is unknown.
- **`kb_search`:** mismatched entries stay visible in search results as cross-environment
  evidence, labelled `scope: environments=staging; this incident: production (does not match)`.
- **Outcome ledger:** ledger events record `cluster` and `environment` (omitted when empty). Entry
  trust remains pooled across clusters, with a per-cluster breakdown shown in the KB UI and
  `lore kb`.

## Observability and CLI

RunLore probes every registered cluster at startup and every 5 minutes (`/version`, followed by a
`SelfSubjectAccessReview` for each permission its tools require). Pod readiness never depends on a
remote cluster. Each entry's transport also has a circuit breaker that opens after 3 consecutive
transport errors, fails fast for 30 seconds, and closes on a successful probe; failed cluster
reads become investigation gaps while central signals (metrics, logs, Git, KB) still run.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `runlore_cluster_up` | observable gauge (`1` or `0`) | `cluster` | Latest `/version` and RBAC probe state for the entry |
| `runlore_cluster_watch_up` | observable gauge (`1` or `0`) | `cluster` | Whether the entry's GitOps informer watch is healthy (emitted only for watched clusters) |
| `runlore_alerts_unrouted_total` | counter | `reason` (`no_label`, `not_configured`), `reported` (`true`, `false`) | Alerts that failed cluster routing |

In multi-cluster mode, structured logs carry a `cluster` field naming the target registry entry
across cluster probes, GitOps watchers, investigation lifecycle, progress updates, and notification
delivery. In single-cluster mode the `cluster` field is omitted.

### CLI commands

Verify registry connectivity and permissions before enabling `lore serve`:

```bash
lore clusters --config runlore.yaml            # probe every entry once
lore clusters --config runlore.yaml --json     # machine-readable output
lore clusters --config runlore.yaml --exit-code # non-zero if any entry is down or missing RBAC
```

You can also target a single registered entry from the CLI with `--cluster <name>` (mutually
exclusive with `--kube-context`):

```bash
lore status --config runlore.yaml --cluster prod-a
lore investigate --config runlore.yaml --cluster prod-a payments/checkout
```
