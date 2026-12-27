---
title: Data Sources
weight: 40
---

RunLore correlates signals from **pluggable** backends. Every source is an interface
(`internal/providers/providers.go`), so the investigation loop and the knowledge catalog are
written against engine-agnostic types — never against a specific vendor. You **choose** which
sources to wire; an unset source simply disables its tool (no source is required, none is
assumed).

| Signal | Tool(s) | Interface | Providers (v1) | Config key |
|---|---|---|---|---|
| GitOps "what changed" | `what_changed`, `gitops_*` | `GitOpsProvider` | Flux, ArgoCD | `gitops.engine` |
| Metrics | `query_metrics`, `query_metrics_range`, `alert_rule` | `MetricsProvider` (+ optional `AlertRuleReader`) | VictoriaMetrics, Prometheus (PromQL) | `metrics.url` |
| Logs | `query_logs`, `logs_error_summary`, `discover_log_fields` | `LogsProvider` | VictoriaLogs (LogsQL) · Grafana Loki (LogQL) · Elasticsearch/OpenSearch (`_search` DSL) | `logs.url` (+ optional `logs.provider`) |
| Network flows | `network_drops` | `NetworkProvider` | Cilium Hubble · AWS VPC Flow Logs · GCP Firewall Logs | `network.provider` |
| Cloud control plane | `cloud_*` | `CloudProvider` | AWS (CloudTrail + EC2/ASG/EKS) · GCP ([Cloud Audit Logs + GKE/MIG/Compute]({{< relref "/docs/integrations/data-sources/gcp-cloud.md" >}}) — starts on live GKE; lens responses unobserved) | `cloud.provider` |
| Kubernetes | `pod_status`, `kube_events`, `controller_logs`, `pod_logs`, `resource_spec` | `KubeReader`/`LogReader`/`ResourceSpecReader` | client-go | (in-cluster) |
| Knowledge | `kb_search` | catalog index | bleve BM25 | `catalog.*` |
| Source repos | `source_diff` | built-in (go-git) | any git host over HTTPS (GitHub App auth) | `source_repos.allow` |

**Which commit a diff is from.** `what_changed` prints the commits the diff really covers. When the
deployed revision did not touch the app's path (common when several apps share one repository), it
says so, and shows and dates the last commit that did. Links in the finding use those commits.
`revert_pr` is offered only for a commit whose own diff was shown: never for the end of a range, a
merge commit, or a reference naming two commits.

**Flux objects that only look healthy.** `gitops_resource_status` says when an object is suspended,
or when its latest generation has not been observed yet. An object found in another namespace than
the one asked for (usually `flux-system`) is reported, with its events and source, from there.
`gitops_tree` marks suspended objects too. Events or lookups that were refused or failed are said, and
listed as data gaps. A source that is not Git (OCI, Bucket) is named as not read.

**What Argo CD reports as changed.** The deployed revision is the one in `status.history`. A newer
revision that is not synced is reported as *pending, not deployed*, and is never dated as deployed or
offered for revert. Every Git source of a multi-source `Application` is examined; Helm repository and
OCI sources are named as not examined.

> **This page explains the model; it is not the setup guide.** Each backend has its own page under
> [Integrations]({{< relref "/docs/integrations/_index.md" >}}) with the minimal config, how to
> verify it locally, and the gotchas — and
> [Configuration]({{< relref "/docs/configuration/configuration.md" >}}) is the exhaustive key
> reference. The per-provider sections below link straight to them.

## Network flows are CNI-agnostic

The `network_drops` tool surfaces **denied / dropped** flows (NetworkPolicy denials,
security-group/NACL rejects, firewall denials) — a strong "is this a connectivity block?" signal.
It is **pluggable and does not assume any particular CNI**. Pick the provider that matches your
environment via `network.provider`; no provider is enabled by default.

### `hubble` — Cilium Hubble

eBPF flow visibility with rich drop reasons. Requires the **Cilium** CNI + Hubble Relay.
```yaml
network:
  provider: hubble
  hubble: { url: hubble-relay.kube-system:80 }   # Relay gRPC host:port
```

**Wire it:** [Cilium Hubble]({{< relref "/docs/integrations/data-sources/hubble.md" >}})

### `aws-vpc-flow-logs` — AWS VPC Flow Logs

Works on **any AWS VPC**, including EKS clusters running the AWS VPC CNI (where Cilium is absent).
Reads `REJECT` records from the CloudWatch Logs group that receives your VPC Flow Logs. Read-only;
auth is in-cluster identity (EKS Pod Identity / IRSA) — no static keys. Requires
`logs:FilterLogEvents` on the target log group.
```yaml
network:
  provider: aws-vpc-flow-logs
  aws: { region: eu-west-3, log_group: /aws/vpc/flowlogs }
```

**Wire it:** [AWS VPC Flow Logs]({{< relref "/docs/integrations/data-sources/aws-vpc-flow-logs.md" >}})
> Note: VPC Flow Logs are IP-based, so v1 returns recent VPC-wide `REJECT`s rather than
> pod-scoped flows (the namespace/pod selector is not mapped to IPs).

### `gcp-firewall-logs` — GCP Firewall Rules Logging

Works on **any GCP VPC**, including GKE. Reads `DENIED` connections from Cloud Logging
(`compute.googleapis.com/firewall`). Requires **Firewall Rules Logging** enabled on the relevant
rules. Read-only; auth is Workload Identity / ADC. Needs `logging.logEntries.list` (e.g. the
`roles/logging.viewer` role).
```yaml
network:
  provider: gcp-firewall-logs
  gcp: { project: my-gcp-project }
```

**Wire it:** [GCP Firewall Logs]({{< relref "/docs/integrations/data-sources/gcp-firewall-logs.md" >}})
> Same IP-based caveat as AWS: v1 returns recent subnet/VPC-wide `DENIED` connections.

### Adding another provider
Implement `providers.NetworkProvider` (a single `Drops(ctx, sel, window)` method), then add a
`case` in `BuildModelAndTools` keyed off `network.provider`. Candidates: Azure NSG Flow Logs, or
CNI-agnostic eBPF (Microsoft **Retina** exposes a Hubble-compatible flow API, so it can reuse the
`hubble` provider directly).

> Compatibility: the legacy `network: { url: ... }` shape (Hubble-only) is still accepted and
> mapped to `provider: hubble` with a deprecation warning. Prefer the explicit `provider` form.

## Logs backends

The logs signal is pluggable behind `LogsProvider`: **VictoriaLogs** (LogsQL), **Grafana
Loki** (LogQL), and **Elasticsearch/OpenSearch** (the classic `_search` DSL, identical on both
distributions). All three log tools — `query_logs`, `logs_error_summary`,
`discover_log_fields` — work on all of them; the model is told the right query language
automatically.

The provider is **auto-detected** at startup (Loki answers `/loki/api/v1/status/buildinfo`;
Elasticsearch/OpenSearch answer `GET /` with a version document, `distribution: opensearch`
identifying OpenSearch specifically; VictoriaLogs answers neither) and **fails safe to
VictoriaLogs**, so existing configs are untouched. Pin it with `provider:` when the backend is
unreachable at startup or sits behind a proxy that confuses the probe.

### `victorialogs` — VictoriaLogs (default)

```yaml
logs:
  url: http://victorialogs.observability.svc:9428
```

**Wire it:** [VictoriaLogs]({{< relref "/docs/integrations/data-sources/victorialogs.md" >}})

### `loki` — Grafana Loki

```yaml
logs:
  url: http://loki-gateway.observability.svc:80
  provider: loki          # optional — auto-detected when omitted
  # token_env: LOKI_TOKEN                 # bearer token, by env-var indirection
  # headers: { X-Scope-OrgID: my-tenant } # multi-tenant Loki
```

**Wire it:** [Grafana Loki]({{< relref "/docs/integrations/data-sources/loki.md" >}})

### `elasticsearch` / `opensearch` — Elasticsearch and OpenSearch
```yaml
logs:
  url: https://elasticsearch.observability.svc:9200
  provider: elasticsearch      # or opensearch — optional, auto-detected when omitted
  index: logs-*                # index pattern
  # token_env: ES_TOKEN                 # bearer / API key, by env-var indirection
```
Both distributions speak the identical classic `_search` DSL, so one client serves both.

**Wire it:** [Elasticsearch]({{< relref "/docs/integrations/data-sources/elasticsearch.md" >}}) · [OpenSearch]({{< relref "/docs/integrations/data-sources/opensearch.md" >}})

Field-convention defaults differ per provider; override any of them via `logs.fields`:

| `logs.fields` key | VictoriaLogs default | Loki default | Elasticsearch/OpenSearch default (ECS) |
|---|---|---|---|
| `container_field` | `kubernetes.container_name` | `container` | `kubernetes.container.name` |
| `namespace_field` | `kubernetes.pod_namespace` | `namespace` | `kubernetes.namespace` |
| `pod_field` | `kubernetes.pod_name` | `pod` | `kubernetes.pod.name` |
| `level_field` | `log.level` | `detected_level` | `log.level` |
| `unpack_pipe` | `unpack_json` | *(none — `detected_level` is structured metadata)* | *(not applicable)* |
| `timestamp_field` | *(not applicable)* | *(not applicable)* | `@timestamp` |
| `message_field` | *(not applicable)* | *(not applicable)* | `message` |

> Loki parity notes: `logs_error_summary`'s histogram uses a LogQL metric query
> (`sum by (detected_level) (count_over_time(…))`); its *top messages* are aggregated
> client-side over the (capped, newest-first) query sample, so counts are per-sample rather
> than corpus-wide. `discover_log_fields` merges stream labels (`/loki/api/v1/labels`) with
> detected body fields (`/loki/api/v1/detected_fields`, Loki ≥ 3.0; older Loki degrades to
> labels only). On Loki 2.x there is no `detected_level` — set
> `logs: { fields: { level_field: level, unpack_pipe: logfmt } }` (or `json`) to match your
> collector.

> Elasticsearch/OpenSearch parity notes: `logs_error_summary`'s top messages fall back to
> **client-side aggregation** when `message_field` is a `text`-only field — the ECS default, since
> `message` ships with no `keyword` sub-field. `discover_log_fields` uses `_field_caps`, a mapping
> introspection endpoint with no query/window scope and no per-field hit count — broader but less
> precise than VictoriaLogs'/Loki's query-scoped discovery. See the integration pages linked above
> for the full detail.

## Custom webhooks — any vendor, no code

The `custom` source maps ANY vendor's alert JSON to investigations with dot-path
field extraction — config only. Each named instance gets its own endpoint
`POST /webhook/custom/<instance>` and its own optional bearer token
(`token_env`, falling back to `server.webhook_token_env`). Field paths are
dot-separated with optional `[n]` indexes (`alerts[0].labels.alertname`); a
missing path falls back to `defaults`. `severity_map` normalizes vendor
severities to yours. A payload with `items` set is a batch (path to the event
array); without it the whole body is one event. Events whose `resolved` path
equals `resolved_value` (default `"resolved"`) record a resolution for the
outcome ledger instead of triggering an investigation (requires `fingerprint`).
The per-delivery request cap and 1MiB body cap apply as for every webhook
source. A typo'd instance key, an unparseable path, or a missing `fields.title`
aborts startup — mappings never fail silently at ingest.

### Grafana Alerting

Grafana Alerting is a **first-class source**, not a hand-written `custom` mapping: `sources.grafana`
registers its own `POST /webhook/grafana` endpoint with this exact field mapping baked in as the
default (every field stays overridable). See [Grafana Alerting]({{< relref "/docs/integrations/triggers/grafana.md" >}})
for the minimal config and the full mapping table.

### Datadog (custom webhook payload)

Datadog webhooks POST a single flat JSON you define with template variables:

```json
{"title": "$EVENT_TITLE", "text": "$TEXT_ONLY_MSG", "alert_type": "$ALERT_TYPE",
 "alert_status": "$ALERT_TRANSITION", "aggreg_key": "$AGGREG_KEY"}
```

```yaml
sources:
  custom:
    instances:
      datadog:
        token_env: DATADOG_WEBHOOK_TOKEN
        fields:
          title: title
          message: text
          severity: alert_type
          fingerprint: aggreg_key
          resolved: alert_status
        resolved_value: Recovered
        severity_map: { error: critical }
```

Requests without a Kubernetes workload recall only resource-less entries (the
scopeless tier) — same as PagerDuty.

## Source repos

`what_changed` surfaces manifest-layer changes ("image `v1.2.2 → v1.2.3`"). Registering
source repos deepens that to the actual code behind such a bump — commit subjects, a
per-file diffstat, and the largest changed hunks — turning a correlation into a cause.
This powers the `source_diff` tool; **unset (default) ⇒ the tool is not registered**.

```yaml
source_repos:
  allow:
    - github.com/acme/*              # every repo directly under the org
    - gitlab.com/acme/infra-modules  # or exact host/org/repo
```

**Auth — the forge GitHub App must be granted access to each private source repo.**
`source_diff` clones over HTTPS with the **forge GitHub App installation token** (the same
App as `forge.github_app`), and that token attaches to *every* clone on the forge's host.
For each **private GitHub** repo you list, the App must be **installed on that repo with
`contents: read`** — otherwise the installation token is out of scope and the clone fails
(`404`/`repository not found`), even though the URL looks right. Grant access in the App's
settings (**Repository access → Only select repositories → add the repo**), or verify with
`gh api /installation/repositories`. Keep that installation scope as tight as the allowlist.
Public GitHub repos need no grant — an installation token can read any public repo regardless
of scope. Entries on a non-forge host (e.g. `gitlab.com/...`) clone **anonymously** (the
GitHub token is never sent off-host); private non-GitHub hosts are not supported yet.

RunLore performs **read-only clones with no working-tree checkout** — bare mirrors when the
mirror cache is enabled (the default), or a no-checkout clone per call when the cache is
disabled. Either way, no writes are made to the source repo. Mirrors reuse the
`gitops.mirror` directory (a `source/` subdir of the same root), so warm mirrors cost
nothing after the first clone.

Allowlist matching is enforced **server-side before any network call**: the model can only
make RunLore clone repos you explicitly listed. A wrong repo guess fails at ref resolution
(the tag won't exist) and the error response lists nearby tags so the model can self-correct.

Full key reference and token-cost details: [configuration.md → `source_repos`]({{< relref "/docs/configuration/configuration.md#source_repos--source-repo-allowlist-for-source_diff" >}}).
