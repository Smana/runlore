# Multi-cluster `lore serve` — design

| | |
|---|---|
| **Status** | Agreed 2026-12-30 (Q1–Q11 grilled; Q12–Q16 decided by default, see [§17](#17-decided-without-grilling)) |
| **Baseline** | v0.25.0 (`bc6e0b9`) |
| **Plans** | [`docs/superpowers/plans/2026-12-30-multi-cluster-*.md`](../plans/) — five, merged in order |

One `lore serve` install investigates incidents in many Kubernetes clusters. The alert's labels name
the cluster; a registry says how to reach it. Without a registry nothing changes. With one, only
listed clusters are ever read, and an alert for any other cluster says so instead of reading the
local one.

## 1. Decisions

Every decision has a default, and the convention it follows where one exists. Both go into the user
docs.

| # | Decision | Default | Convention followed |
|---|---|---|---|
| 1 | The `clusters:` registry is opt-in. Without it, today's behaviour byte for byte. With it, only listed clusters are read, the local one included | no registry | — |
| 2 | The cluster comes from an ordered list of label names; the first one present wins; its value must equal an entry `name` exactly | `cluster_labels: [cluster]` | Alertmanager label routing |
| 3 | An entry holds connection, auth, environment and its own `cloud:` block. One AWS identity per entry serves the Kubernetes token and the AWS reads | — | kubeconfig field names, snake_case |
| 4 | The cluster resolves before the trigger policy; the registry `environment` wins; an unroutable alert is reported only when it would have been investigated | report | — |
| 5 | One isolated, trimmed informer set per cluster on the leader | `watch: true` | client-go per-cluster informers |
| 6 | Cluster mutations only on the `in_cluster` entry; the cluster is stamped server-side on every action; `revert_pr` works for any cluster | `actions.enabled: false` everywhere | GitOps: the agent advises, a human merges |
| 7 | A scope line in the seed prompt and a flag on mixed results; opt-in enforcement where the backend supports it | `scope: hint` | VictoriaMetrics `extra_label`, VictoriaLogs `extra_filters` |
| 8 | KB entries take optional `environments:` and `clusters:`; absent means everywhere | unscoped | Kubernetes: an empty selector matches all |
| 9 | Alerts are keyed per cluster, lessons per environment | — | Alertmanager silences matching `cluster` |
| 10 | Never coalesce or queue-merge across clusters; an optional per-cluster hourly cap | no cap | per-tenant budget |
| 11 | Bad config is fatal; an unreachable cluster never is; its reads become gaps | — | controllers: fatal on config, tolerant on network |
| 12* | Remote-side RBAC ships as a second chart, `runlore-reader` | — | Helm |
| 13* | The chart passes `config.clusters` through; egress ports are derived in permissive mode, `extraEgress` covers strict mode | — | — |
| 14* | `lore investigate` and `lore status` take `--cluster <name>`; `lore clusters` lists every entry's probe | — | `argocd cluster list` |
| 15* | Eval cases carry `labels:` and a `cluster:` stub | — | — |
| 16* | The global `network:` provider binds to the `in_cluster` entry only | — | — |

\* Decided without grilling, see [§17](#17-decided-without-grilling).

## 2. Use case

Kept generic: the repo is public.

- One read-only install on a central platform EKS cluster, using EKS Pod Identity.
- About 20 EKS clusters across about 7 AWS accounts and 2 regions. Their API endpoints are private
  and reached through an egress proxy. The proxy's TLS certificate is for its own hostname and chains
  to a public CA, not to the EKS cluster CA.
- Metrics and logs are central (VictoriaMetrics, VictoriaLogs), labelled by `cluster`.
- A central Alertmanager sends the alerts. `cluster` names where an alert was evaluated; an alert
  evaluated centrally about another cluster names that cluster in a second label.
- Production clusters are registered first, while Alertmanager keeps sending alerts for all of them.

## 3. What v0.25.0 does, verified on `bc6e0b9`

| Claim | Holds? | Detail |
|---|---|---|
| Kube clients come from in-cluster config, then `$KUBECONFIG` | Yes | `internal/app/kube.go:69-78` |
| One shared client set | **No — three** | `serve.go:106-120` builds one for the watch, executor and leader election; `BuildModelAndTools` resolves the config twice more for the tools (`internal/app/investigate.go:281,304`) |
| The `cluster` label feeds only dedup and the Slack card | **No — wider** | It also reaches the model (seed prompt "Alert labels:", `loop.go:1905-1911`), the TriggerKey (silences, votes, recurrence, KB dedup), Matrix, the webhook JSON and the factory |
| Tools read one cluster | Yes | Every tool is built once at startup; `Tool.Call` gets no request (`internal/investigate/tools.go:34-39`) |
| A `describe` tool | **No such tool** | `resource_spec` and `list_resources` are the equivalent |
| GitOps watch uses a workqueue | **No** | Shared dynamic informers plus a channel (`flux/dynamic.go:327-357`) |
| The image cannot run an exec plugin | Yes | `gcr.io/distroless/static:nonroot`, one binary (`Dockerfile.goreleaser:8-15`) |
| One account, one region, no assume-role | Yes | `internal/config/config_sources.go:230-236`; CloudTrail reads the whole account and region and ignores `cluster_name` |
| KB entries keyed on namespace/name | **No** | An entry is its path, `<type>s/<slug>-<fp8>.md` (`internal/forge/github/github.go:628-642`); recall matches `resource` fields; no environment or cluster field exists |
| The chart covers only the local cluster | Yes | `deploy/helm/runlore/templates/{rbac,networkpolicy}.yaml` |

Bugs a naive multi-cluster switch would hit:

- the coalescer folds alerts from two clusters into one batch investigated under the first one's
  cluster (`internal/app/serve.go:693-716`);
- the queue collapses the same alert on two clusters (`internal/investigate/queue.go:17-26`);
- two centrally evaluated alerts about different clusters share `cluster=<central>`, so they share
  a TriggerKey and silence each other;
- an approved action from a remote investigation patches the local object of the same name.

## 4. Modes

| | Single-cluster (no `clusters:`) | Multi-cluster (`clusters.registry` set) |
|---|---|---|
| Clusters read | the local one, as today | only listed entries |
| Routing | none; every alert goes to the one cluster | `cluster_labels`, fail closed |
| `Request.Cluster` | `""` | the resolved entry name |
| `Investigation.Cluster` | `Labels["cluster"]`, as today | the resolved entry name |
| Keys (TriggerKey, dedup, ledger) | byte-identical to today | cluster-qualified, see [§12](#12-keys) |
| Curator writes `environments:` | no | yes |

Internally both modes are one code path: single-cluster mode is a registry of one, named `""`, that
every alert resolves to.

## 5. Registry config

```yaml
clusters:
  cluster_labels: [target_cluster, cluster]   # default [cluster]; first label present wins
  max_investigations_per_hour: 0              # default cap per entry; 0 = none
  registry:
    - name: prod-a                            # = the label value; [A-Za-z0-9][A-Za-z0-9._-]{0,62}
      environment: production                 # required
      server: https://prod-a-api.egress.svc.cluster.local:443   # the URL dialled
      tls_server_name: prod-a-api.example.net # optional; a proxy whose cert is not for `server`
      ca_file: /etc/runlore/clusters/prod-a.crt                 # or ca_data (PEM); one of the two
      proxy_url: ""                           # optional http, https or socks5 proxy
      auth:
        type: eks                             # in_cluster | eks | bearer_token_file | kubeconfig
      cloud:                                  # today's top-level cloud keys, plus role_arn
        provider: aws
        region: eu-central-1
        cluster_name: prod-a-eks
        role_arn: arn:aws:iam::111122223333:role/runlore-reader
      gitops: {engine: "", watch: null}       # default: gitops.engine, sources.gitops enablement
      scope:
        metrics: {cluster: prod-a}            # default {cluster: <name>}
        logs: {cluster: prod-a}               # default {cluster: <name>}
      actions: {enabled: false}               # true only on the in_cluster entry
      max_investigations_per_hour: 0          # overrides the default above
metrics: {scope: hint}                        # hint | enforce (enforce needs flavor: victoriametrics)
logs:    {scope: hint}                        # hint | enforce
```

No field holds a secret. The chart renders `config:` into a ConfigMap verbatim, so tokens and
kubeconfigs are mounted files.

Validation, all fatal at load:

| Rule | Error names |
|---|---|
| `name` matches the pattern and is unique | the entry index |
| `environment` is set | the entry |
| `auth.type` is one of the four | the entry |
| At most one `in_cluster` entry; it sets no `server`, CA, `tls_server_name` or `proxy_url` | the entry |
| `eks`: `server`, one CA, `cloud.provider: aws`, `cloud.region`, `cloud.cluster_name` and `cloud.role_arn` | the missing key |
| `bearer_token_file`: `server`, one CA and `auth.token_file` | the missing key |
| `kubeconfig`: `auth.kubeconfig.path`; no `server`, CA or `tls_server_name` | the conflicting key |
| `ca_file` and `ca_data` are exclusive; there is no `insecure` | the entry |
| `proxy_url` scheme is `http`, `https` or `socks5` | the entry |
| `actions.enabled: true` only on the `in_cluster` entry | the entry |
| `cluster_labels` has no empty name | the index |
| `metrics.scope: enforce` needs `metrics.flavor: victoriametrics` | `metrics.scope` |

Fatal at startup, after load: an unreadable CA or token file, a kubeconfig context that is missing or
uses `exec` or `auth-provider`.

## 6. Auth without exec plugins

| `auth.type` | How a request is authenticated | Standard mechanism |
|---|---|---|
| `in_cluster` | The pod's ServiceAccount token | `rest.InClusterConfig` |
| `eks` | An in-process EKS token, below | the token `aws eks get-token` prints |
| `bearer_token_file` | The file's content, re-read when it changes | `rest.Config.BearerTokenFile` |
| `kubeconfig` | Static token or client certificate from `{path, context}` | `clientcmd`, minus `exec` and `auth-provider` |

The `eks` token:

```mermaid
sequenceDiagram
    participant T as Kubernetes tool
    participant TS as Token source (per entry)
    participant C as Credentials cache (per role ARN + region)
    participant STS as AWS STS
    participant API as Remote API (via proxy)
    T->>TS: request needs a token
    alt cached token younger than 10 min
        TS-->>T: k8s-aws-v1.<token>
    else expired
        TS->>C: credentials for cloud.role_arn
        C->>STS: AssumeRole from the pod's base credentials (only when the cached set expired)
        STS-->>C: temporary credentials
        C-->>TS: credentials
        TS->>TS: presign GetCallerIdentity, headers x-k8s-aws-id=<cluster_name>, X-Amz-Expires=60
        TS-->>T: "k8s-aws-v1." + base64url(presigned URL)
    end
    T->>API: Authorization: Bearer k8s-aws-v1.…
```

- **Base credentials** are the default chain: Pod Identity, IRSA, environment.
- **Assumed credentials** are cached per role ARN and region, so three clusters in one account share
  one `AssumeRole`. The session name is `runlore-<pod name>`, cut to 64 characters, so the remote
  API's audit log joins to CloudTrail.
- **Tokens** are cached for 10 minutes; EKS accepts them for 15.
- **Transport:** `rest.Config.WrapTransport` with client-go's `transport.TokenSourceWrapTransport`.
  TLS uses `TLSClientConfig.ServerName` and the entry's CA; the proxy uses `rest.Config.Proxy`.
- **IAM the operator grants**, documented: the base role needs `sts:AssumeRole` and `sts:TagSession`
  on each reader role, and each reader role's trust policy allows both. Pod Identity sessions carry
  tags, so `AssumeRole` without `sts:TagSession` is denied.

GKE and AKS in-process tokens are later `auth.type` values behind the same token-source seam.

## 7. Routing

```mermaid
flowchart TD
    A[Alert decoded by its source] --> R{Multi-cluster mode?}
    R -- no --> P[Trigger policy, dedup: as today]
    R -- yes --> L{First of cluster_labels present?}
    L -- none --> U1[unroutable: no cluster label]
    L -- value v --> E{Entry named v?}
    E -- no --> U2[unroutable: cluster v is not configured]
    E -- yes --> S[Set Request.Cluster = v and Environment = entry's; re-key TriggerKey]
    S --> P
    U1 --> M{Trigger policy with the alert's own env label}
    U2 --> M
    M -- would investigate --> N[Not investigated message, existing hourly limiter]
    M -- would not --> D[Drop]
    N --> K[runlore_alerts_unrouted_total]
    D --> K
```

- **One rule for every source.** Routing reads `Request.Labels`.
  - Grafana and custom sources route when their labels carry the cluster.
  - PagerDuty has no labels, so its incidents are unroutable in multi-cluster mode.
  - A GitOps failure takes the entry whose watch produced it.
- **The registry environment wins.** It overwrites `Request.Environment` before the trigger policy
  runs, so a label can neither promote an alert into production nor demote it out. The alert's own
  `environment`/`env` label stays in `Labels`, which the model still sees. A disagreement is logged at
  debug level.
- **Reasons** in the "Not investigated" message:
  - `the alert carries none of the cluster labels (target_cluster, cluster)`
  - `cluster "staging-b" is not configured`

## 8. One investigation, one cluster

```mermaid
flowchart LR
    Q[Queue] --> LI[LoopInvestigator]
    LI -->|every request| SH[Shared tools: metrics, logs, kb_search, source_diff, MCP]
    LI -->|Request.Cluster| CS{ClusterScopes}
    CS --> A[prod-a: Kubernetes tools, GitOps tools, cloud tools, culprit, kind scope]
    CS --> B[prod-b: …]
    CS --> C[platform, in_cluster: … plus network_drops and the executor]
```

Each entry builds a `ClusterScope` at startup. Clients are constructed then; nothing dials until the
first call, since discovery is lazy and memoised.

| Bound to a cluster | Shared |
|---|---|
| `what_changed`, `gitops_resource_status`, `gitops_tree` | `query_metrics`, `query_metrics_range`, `discover_metrics`, `alert_rule` |
| `controller_logs`, `pod_logs`, `pod_status`, `kube_events` | `query_logs`, `logs_error_summary`, `discover_log_fields` |
| `resource_spec`, `list_resources`, `workload_ownership` | `kb_search`, `source_diff`, MCP tools |
| `cloud_what_changed`, `cloud_resource_health`, `incident_timeline` | |
| `network_drops` (the `in_cluster` entry only, Q16) | |
| Not tools: recall's culprit check, `KindScope`, the failure debouncer's inspector, the GCP node lookup | the catalog, recall, the model |

A request whose `Cluster` has no scope cannot reach the loop, because routing failed it first.
Defensively, the loop gives it up with the "not configured" reason rather than run with only the
shared tools.

## 9. GitOps watch

- One informer factory per entry with `gitops.watch` on, all on the leader.
- Each entry's engine is `gitops.engine` or the entry's override, so a mixed Flux/Argo fleet works.
- **Isolation.** Each factory has its own reflector backoff. `SetWatchErrorHandler` drives
  `runlore_cluster_watch_up{cluster}`, so one unreachable cluster never stalls the others.
- **Memory.** `SetTransform` drops `metadata.managedFields`, the
  `kubectl.kubernetes.io/last-applied-configuration` annotation and `spec.values` before objects
  reach the cache. The failure converters read none of them.
- **Identity.** The failure event's request gets `Cluster` and the entry's `Environment`. Watcher
  dedup becomes `cluster/ns/name`, and the debouncer re-checks through that cluster's inspector.

## 10. Executor

- **Stamp.** `providers.Action` gains `Cluster`, set by the loop from `Request.Cluster`, never from
  model output. `Pending`, the audit `Record` (`cluster`, omitted when empty, so old records hash the
  same) and the approval card carry it.
- **Guard.** A guard in front of the cluster executor refuses any action whose cluster is not the
  entry with `actions.enabled: true`: `actions are not enabled for cluster "prod-a"`.
  - `revert_pr` skips the guard. It is a Git operation and already checks `allowed_repos` and the
    observed commit.
- **Remote findings.** Suggested actions on a cluster without actions render as suggestions, with no
  Approve button: the investigation's effective mode drops to `suggest`.
- A per-entry opt-in for remote mutations later needs config and RBAC only.

## 11. Cloud context per cluster

- An entry's `cloud:` block builds that entry's cloud provider:
  - AWS: the entry's region, `cluster_name` and assumed-role credentials (§6), through a new
    `aws.NewWithConfig`;
  - GCP: the existing nested block.
- An entry without `cloud:` has no cloud tools. The one exception is the `in_cluster` entry, which
  inherits the top-level `cloud:`, as today.
- CloudTrail still reads the whole account and region. That is the reader role's account, so
  "whole account" now means the cluster's account, not the central one.

## 12. Keys

| Key | Single-cluster | Multi-cluster |
|---|---|---|
| TriggerKey, alert-like sources | `IncidentKey(alertname, workload, Labels["cluster"] or instance)` | `IncidentKey(alertname, workload, <entry name>)` |
| TriggerKey, GitOps | `ns/name:reason` | `<entry name>/ns/name:reason` |
| KnowledgeKey (new; feeds `DupFingerprint`) | = TriggerKey | the TriggerKey with `<environment>` in the cluster's place |
| Pipeline dedup | AM fingerprint, else `source/env/ns/name/title` | fallback gains the cluster |
| Watcher dedup | `ns/name` | `cluster/ns/name` |
| Queue key | `{source, ns, name, title}` | + cluster |
| Coalesce key | `correlation_labels` / `groupKey` / `ns/title` | `<cluster>/` + the same |
| Silences, votes, recurrence, missed reports | TriggerKey | TriggerKey, now per cluster |
| Ledger event | — | + `cluster`, `environment` (omitted when empty) |
| Trust per entry | pooled | pooled; plus a per-cluster breakdown in the KB UI and `lore kb` |
| Audit record, approval | `kind/ns/name` | + `cluster` |

Lessons are per environment: the same incident on `prod-a` and `prod-b` folds into one KB PR, while
a staging entry never stops a production one from being drafted. Single-cluster keys stay byte for
byte, so existing silences, dedup and recurrence history keep matching.

## 13. Metrics and logs scope

- **Hint, always.** In multi-cluster mode the seed prompt gets a line outside the untrusted alert
  block, since it comes from operator config:

  ```text
  Cluster: prod-a (environment: production). Filter every metrics query on {cluster="prod-a"} and every logs query on cluster="prod-a".
  ```

- **Flag, always.** A metrics result whose series, or a logs result whose lines, carry more than one
  value of a scope key, or one other value, gets a closing line:

  ```text
  Note: these results cover cluster=prod-a, prod-b; this incident is on cluster=prod-a.
  ```

- **Enforce, opt-in.** The scope rides the context, as `logs.WithIncidentNamespace` already does.

  | Backend | `scope: enforce` adds |
  |---|---|
  | VictoriaMetrics (`flavor: victoriametrics` pinned) | one `extra_label=<k>=<v>` per scope key |
  | VictoriaLogs | one more `extra_filters` argument (the namespace limit switches from `Set` to `Add`) |
  | Loki | the scope matchers in every stream selector, beside the namespace matcher |
  | Elasticsearch, OpenSearch | a `term` per scope key in the existing `bool.filter` |
  | Prometheus | refused at config validation: it ignores unknown parameters, so enforcement would silently not apply |

## 14. Knowledge scope

- **Frontmatter.** Two optional flat lists, `environments:` and `clusters:`. Absent means
  everywhere, so every existing and seeded entry behaves as today.
- **Curator.** Writes `environments: [<incident env>]` on learned entries in multi-cluster mode only.
  It never writes `clusters:`, which reviewers add by hand.
- **Instant recall and near-miss.** A scoped entry fires only when the incident's environment, and
  its cluster when listed, are in the entry's lists. A scoped entry never fires on an incident whose
  environment is unknown.
- **`kb_search`.** Mismatched entries stay in the results, labelled
  `scope: environments=staging; this incident: production (does not match)`. A staging incident
  from the same change now rolling into production is evidence.
- **Loader and validation.** `entryMeta`, `okf.Render`, `providers.KBEntry`, the kb-steward
  `okf-format.md` reference and its two pinning tests take the fields. `kbvalidate` checks they are
  lists of non-empty strings.

## 15. Unreachable and unauthorised clusters

- **Probe.** At start and every 5 minutes, per entry: `/version`, then one
  `SelfSubjectAccessReview` per permission the entry's tools need. The result feeds
  `runlore_cluster_up{cluster}`, one log line when the state changes (naming any missing permission)
  and `lore clusters`. Pod readiness never depends on a remote cluster.
- **Breaker.** Each entry's transport opens after 3 consecutive transport errors (dial, TLS,
  timeout), fails fast for 30 s, then lets one call through. A successful probe closes it.
- **Gaps.** A failed call is already a gap. The breaker's error reads
  `cluster "prod-a" unreachable (circuit open after 3 failures: <last error>)`. A 401/403 keeps
  client-go's text, which names the verb and resource.
- **The investigation still runs.** Metrics, logs, Git and the KB are central and often enough.

## 16. Packaging, CLI, eval, docs

**Chart (`deploy/helm/runlore`):**

- `config.clusters` passes through like the rest of `config:`; `values.schema.json` is regenerated.
- CA, token and kubeconfig files mount through `extraVolumes`. `ca_data` can be inline: a CA is
  public.
- Permissive NetworkPolicy derives egress ports from each `server` and `proxy_url`
  (`runlore.addresses`).
- Strict mode, and any in-cluster proxy whose pods listen on a port other than the Service port,
  needs an `extraEgress` rule for the proxy pods. The values comments document an example.
- `networkPolicy.awsPodIdentity` is still needed for STS.

**Remote side (`deploy/helm/runlore-reader`, new):**

- A ClusterRole whose rules equal `runlore`'s GitOps, events, pods, nodes, apps and batch rules,
  with no Secrets and no ConfigMaps. A docsguard test pins the two charts to the same rules.
- A ClusterRoleBinding to `subjects`, default `[{kind: Group, name: runlore-reader}]`.
- Per-namespace `pods/log` Roles over `podLogNamespaces`, default `[flux-system]`.
- Optionally a ServiceAccount with a token Secret, for `bearer_token_file` users.

**EKS docs:**

- An access entry of type STANDARD mapping the reader role to `kubernetes_groups: [runlore-reader]`,
  with no access policy.
- The IAM in §6.

**CLI:**

- `lore investigate --cluster <name>` and `lore status --cluster <name>` build that entry's clients
  from `--config`. `--cluster` excludes `--kube-context`, and an unknown name lists the registered
  ones.
- `lore clusters` probes every entry once and prints name, environment, auth type, reachability and
  missing permissions; `--json` for scripts.

**Eval:**

- `Case` gains `labels:` and `cluster: {name, environment, scope}`.
- A replay case shows a centrally evaluated alert routed through its second label: the finding
  carries the routed cluster and the seed carries the scope line.

**Docs:**

- New page: `website/content/docs/configuration/multi-cluster.md`.
- Updated: `configuration.md` (`clusters`, `metrics.scope`, `logs.scope`), `data-sources/kubernetes.md`,
  `data-sources/aws-cloud.md`, `security/security-model.md`, `concepts/reviewing-knowledge.md`,
  `operations/observability.md` (the three metrics), `operations/upgrade-uninstall.md` and the design
  doc §9.
- docsguard: config fences load, metric names exist, the reader-chart RBAC equals the main chart's,
  and new pages are linked.

## 17. Decided without grilling

Not yet reviewed by the maintainer; review these first.

| # | Decision | Alternative not taken |
|---|---|---|
| 12 | A separate `runlore-reader` chart for the remote side | A `mode: reader` switch in the main chart: one chart, two very different installs |
| 13 | Pass-through config; derived egress in permissive mode; `extraEgress` for strict mode and port-mapping proxies | New `networkPolicy.clusterAPIs` values: a second way to say what `extraEgress` says |
| 14 | `--cluster` on `lore investigate` and `lore status`; a `lore clusters` probe listing | Registry ignored by the CLI: no way to test an entry before `serve` uses it |
| 15 | Eval cases carry labels and a cluster stub | No eval change: routing would be unit-tested only |
| 16 | `network:` binds to the `in_cluster` entry | Per-entry `network:`: Hubble relays are per cluster, deferred to an issue |

## 18. Observability

| Metric | Type | Labels |
|---|---|---|
| `runlore_cluster_up` | observable gauge, 1 or 0 | `cluster` |
| `runlore_cluster_watch_up` | observable gauge, 1 or 0 | `cluster` |
| `runlore_alerts_unrouted_total` | counter | `reason` (`no_label`, `not_configured`), `reported` (`true`, `false`) |

## 19. Out of scope, as follow-up issues

- A separate read-only GitHub App for source repos.
- Rewriting attacker-controlled log fields before the model reads them.
- Slack Socket Mode.
- GKE and AKS in-process `auth.type` values.
- Per-entry `network:` providers.
- Remote cluster mutations (per-entry `actions.enabled` beyond `in_cluster`).
- The factory's "still firing" check ignores the cluster (`internal/factory/alertmanager.go:21-30`).

## 20. Plans

| # | Plan | Delivers on its own |
|---|---|---|
| 1 | [Registry and clients](../plans/2026-12-30-multi-cluster-1-registry-and-clients.md) | `clusters:` config, the four auth types, per-cluster scopes, probes, `--cluster` on `lore investigate` and `lore status`, `lore clusters`. `serve` refuses `clusters:` until plan 3 |
| 2 | [Knowledge scope](../plans/2026-12-30-multi-cluster-2-knowledge-scope.md) | `environments:`/`clusters:` frontmatter and recall filters, useful to single-cluster installs; ledger `cluster`/`environment` and the breakdown |
| 3 | [Serve routing](../plans/2026-12-30-multi-cluster-3-serve-routing.md) | Routing, per-cluster scopes, watch, executor guard, keys, fairness, breaker; lifts the guard |
| 4 | [Signal scope](../plans/2026-12-30-multi-cluster-4-signal-scope.md) | Scope line, mixed-result flag, enforcement |
| 5 | [Packaging and docs](../plans/2026-12-30-multi-cluster-5-packaging-and-docs.md) | Chart values and egress, `runlore-reader`, eval case, docs, docsguard |

Plan 2 lands before plan 3, so no multi-cluster install ever learns entries without `environments:`.
