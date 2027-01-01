---
title: Upgrade & Uninstall
weight: 30
---

How to upgrade RunLore in place, what survives a restart, and how to remove it cleanly.

## Changes in 0.26.0

### From v0.26.0-rc.3

- **EKS spoke authentication stability (no config changes).** Fixes a periodic 5-minute
  `Unauthorized` outage every 20 minutes on EKS spokes using `auth.type: eks` with a per-cluster
  `cloud.role_arn`: `RoleCache` now requests 1-hour STS sessions (with a 1-minute credential cache
  expiry window), `EKSTokenSource` bounds cached bearer tokens to their signing credentials' expiry
  and refreshes credentials before presigning whenever less than the token TTL remains, and the EKS
  transport drops the cached token and credentials immediately on HTTP `401`.

### From v0.26.0-rc.2

- **Per-cluster `pod_log_namespaces` overrides.** Each entry in `clusters.registry[]` can now set
  its own `pod_log_namespaces`:
  - **Omitted or `null`** keeps the `v0.26.0-rc.2` behavior and inherits
    `investigation.pod_log_namespaces`.
  - **A non-nil list** sets a strict per-spoke allowlist for `pod_logs` — match it to that spoke's
    `runlore-reader` chart `podLogNamespaces`.
  - **`[]`** disables `pod_logs` on that spoke completely.
  - `lore clusters` now probes each cluster against its own `pod_log_namespaces` list only.

```yaml
clusters:
  registry:
    - name: platform
      environment: platform
      auth:
        type: in_cluster
    - name: prod-a
      environment: production
      server: https://prod-a-api.example.net:6443
      ca_file: /etc/runlore/clusters/prod-a.crt
      auth:
        type: bearer_token_file
        token_file: /etc/runlore/clusters/prod-a.token
      pod_log_namespaces: [flux-system, payments]
    - name: staging-a
      environment: staging
      server: https://staging-a-api.example.net:6443
      ca_file: /etc/runlore/clusters/staging-a.crt
      auth:
        type: bearer_token_file
        token_file: /etc/runlore/clusters/staging-a.token
      pod_log_namespaces: []
```

- **Append custom RBAC kinds without copying the default list.** Both charts now accept
  `rbac.extraResourceSpecRules` (`runlore`) and `extraResourceSpecRules` (`runlore-reader`), which
  append to the shipped `resourceSpecRules` defaults (verbs are schema-checked to
  `get`/`list`/`watch` only; `*` and `secrets` are rejected). If you previously copied the default
  `rbac.resourceSpecRules` (or `resourceSpecRules` on `runlore-reader`) to add CRDs, drop the
  copied defaults and move only your custom rules:

  Before:

  <!-- docsguard:ignore Helm chart values, not a runlore.yaml -->
  ```yaml
  rbac:
    resourceSpecRules:
      # … hand-copied defaults from the chart's values.yaml …
      - apiGroups: ["cloud.example.com"]
        resources: ["xsqlinstances", "sqlinstances"]
        verbs: ["get", "list"]
  ```

  After:

  <!-- docsguard:ignore Helm chart values, not a runlore.yaml -->
  ```yaml
  rbac:
    extraResourceSpecRules:
      - apiGroups: ["cloud.example.com"]
        resources: ["xsqlinstances", "sqlinstances"]
        verbs: ["get", "list"]
  ```

  (On `runlore-reader`, use the top-level `extraResourceSpecRules` key instead of `resourceSpecRules`.)

## Changes in 0.25.0

**A security and reliability release: upgrade soon.** No setting is added or removed.

**Check before you upgrade**

- **Your knowledge base repository must not track a file RunLore writes**, such as the outcome ledger
  or the audit log. RunLore now refuses to sync a revision that does, and
  [says so]({{< relref "/docs/operations/troubleshooting.md#the-catalog-repository-is-refused" >}}).
- **A GitHub App that lacks a permission** now gets a warning at first use. RunLore asks for a token
  with only what each use needs, see
  [what each token may do]({{< relref "/docs/integrations/forge/github.md#what-each-token-may-do" >}}).
- **`git://` URLs are refused**, in `catalog.git.url` and in GitOps objects. Use `https://`.
- **A Git download stops at 2 GiB.** Past that, RunLore reports a data gap, or keeps the last revision
  of your knowledge base.

**Investigations**

- **A very long tool result is read at its start and its end only**, past four times
  `investigation.max_tool_output_bytes`. One that names a Kubernetes Secret is read whole up to 1 MiB,
  and withheld past that.
- **Part of a private key is masked too**, such as the last lines of one in a log. So are two or more
  consecutive lines of random-looking base64.
- **Known answers are scored better.** The review judges the cause that applies now, not every cause
  the entry lists. When it lowers a score, the message says why.

**Messages and drafts**

- **Slack shows no link preview** under RunLore's messages.
- **Images and HTML quoted from alerts or logs stay plain text** in pull requests, issues and entries.

**Git and reverts**

- **`revert_pr` checks a pull request that is already open** like a new one. One that somebody has
  amended, or that targets another branch, is refused and named.
- **A file edited by hand in a pinned clone** of the knowledge base is now reported. It used to be
  replaced.

## Changes in 0.24.0

**Safety limits that hold: secrets and addresses stay where they belong, and no action runs without
a record.** **Settings are checked early, and the chart works as written.** Check these before you
upgrade:

- **`revert_pr` enabled and its forge cannot be built** (an empty or bad key or token) now stops the
  start. Until now RunLore started, and every approval failed.
- **Wrong values are refused**, first by Helm, then when RunLore starts. Until now many of them
  loaded without a message. Check a config before you upgrade with `lore config check`, see
  [Wrong values are refused]({{< relref "/docs/configuration/configuration.md#wrong-values-are-refused" >}}).
  Refused now, among others: a negative duration or count (only `max_tool_output_bytes` and
  `max_tokens_per_investigation` take `-1`), a `metrics.flavor` other than `prometheus` or
  `victoriametrics`, a `forge.kb_repo` that is not `owner/name` on GitHub, and an unknown name under
  `config.network`, which used to be ignored.
- **A new start-up warning** says when Slack buttons are on and the signing secret is empty.
- **`model.provider`** must be `openai`, `anthropic`, `gemini` or `mistral`. For any other
  OpenAI-compatible server, write `openai` and keep its `base_url`.
- **Three settings are removed** and are now errors: `actions.require_approval` (`actions.mode:
  approve` is what asks for approval), `github_app.private_key_ref` (use `private_key_env`) and
  `telemetry.otlp_endpoint` (metrics are scraped from `/metrics`).
- **The curation CronJob is gone.** `curate.cronjob.enabled: true` is refused. RunLore runs these
  sweeps itself: set `config.curate.sweeps.mode`.
- **Switching a Deployment to a StatefulSet?** Upgrade to 0.24.0 first, then switch. The volume is
  protected only once this chart has annotated it.

**Models**

- **`provider: mistral` is built in.** It is reported as `mistral` in metrics (it was `openai`), so
  check dashboards that filter on the provider. `effort` with it is refused at start.
- **RunLore asks for a tool and never forces it**, so current Claude models and GLM 4.6 work. A model
  that does not answer is asked once more: a thread reply can cost two calls, and an investigation can
  pass its spending limit by one request. The new metric `runlore_model_answers_total` shows how your
  model answers.
- **`model.thinking` now also applies to reviews and to matching known answers.** Both use output
  tokens for it, so check `model.verify.max_tokens`. Thread replies think only if
  `model.chat.thinking` is set.
- **A model confidence above 1 is ignored.** It used to be read as 100%.
- **On OpenAI's own API** the output limit is sent as `max_completion_tokens`.

**Paused Crossplane objects**

- **They need a read rule of your own**, or a known answer shows their state as not checked. See
  [Kubernetes]({{< relref "/docs/integrations/data-sources/kubernetes.md" >}}).

**The chart**

- **The network rule opens more ports:** those of the addresses under `config`, such as
  `metrics.url` and `logs.url`, to any destination. Review this if you relied on only 443 and 6443,
  and use `networkPolicy.strict: true` to open nothing by itself. It applies to the pod's port, which
  can differ from the Service's (Hubble Relay: 80 and 4245).
- **The volume is kept** by `helm uninstall` and by a switch to a StatefulSet. The StatefulSet starts on
  a new, empty volume: see [how to copy the old one](#moving-from-a-deployment-to-a-statefulset).
- **`podSecurityContext.fsGroup: 65532`** is now the default, so RunLore can write to a block
  storage volume. The files on the volume get that group at the next start. On OpenShift, set
  `podSecurityContext.fsGroup: null`.

**New setting**

| Key | Default | Meaning |
|---|---|---|
| `investigation.log_namespaces` | unset: no limit | when set, every log database search is limited to these namespaces and the incident's own |

**Secrets, addresses and logs**

- **`what_changed` and `source_diff`** show the key names of a Secret, never its values. A file that
  looks like a Secret and cannot be parsed is withheld.
- **The forge token is not sent over `http`**, unless your own forge URL is `http`.
- **People's email addresses become `[email]`** in everything RunLore writes to Git. Chat still
  shows them. Text already in Git is not rewritten.
- **`query_logs` no longer refuses a namespace** outside `pod_log_namespaces`, which now limits
  `pod_logs` only. Set `log_namespaces` to limit the log database.

**The action log** (`actions.mode: approve` or `auto`)

- **A damaged log no longer stops the start.** RunLore investigates, refuses every action and says so
  in the chat once. Knowledge base upkeep in the server is off too, until you fix the log and restart.
- **Each action writes an `attempting` record first.** There are also new `interrupted` and `note`
  records.
- **The volume must support file locks.**
- **New:** `lore audit archive`, and the metrics `runlore_audit_healthy` and
  `runlore_audit_write_failures_total`.

**Approvals**

- **The approval card shows the real operation and target**, built by RunLore, before the model's
  words.
- **An action that would be refused has no button**, and says why.
- **A refused click answers only the person who clicked.**
- **A failed action can be approved again** until it expires, 30 minutes after it was proposed. The
  reason is posted in the channel.
- **The action log also records rejections and refused clicks**, with the person.
- **Webhook, template and Matrix messages have a new layout:** actions that name an operation come
  before the causes, and `approve: POST …` has its own line. In `GET /actions`, RunLore's warnings
  moved from `Description` to `ServerNote`. Check anything that parses them.

**Reverts** (`revert_pr`)

- **Refused more often:** a commit that is not on the default branch, a repository that is not on
  your forge's host, any later change to a file the commit touched (mode included), a submodule, a
  file and a directory that changed places, or more than 50 changed files (a rename counts as two).
- **Exact:** files get their old content and mode back. On GitLab, a revert that would need to
  create a symbolic link is refused, because the API cannot.
- **A branch left by a failed attempt is reused** only when it holds exactly that revert. Otherwise
  RunLore leaves it and says so: delete it to try again.

**Several replicas**

- **During a leader change**, a request that reaches a replica which is not the leader gets `503`
  with `Retry-After` instead of `421`, so Alertmanager sends it again.

## Changes in 0.23.0

**Evidence you can trust: tools say what they could not read, and a score computed from facts is
logged next to the model's.** Nothing to do before you upgrade: the delivered confidence stays the
model's.

**New setting**

| Key | Default | Other value |
|---|---|---|
| `investigation.confidence` | `model` | `rules`: deliver the [score computed from facts]({{< relref "/docs/concepts/design.md#the-score" >}}) |

**What changes for you, whatever the setting**

- **A failed review is tried once more.** The second call is billed to the investigation. After a
  second failure the finding says `not reviewed` instead of a percentage, and nothing runs on it. The
  webhook payload then has `not_reviewed: true` and `confidence: 0`.
- **A cause the review did not mention** is marked `not reviewed` and no longer leads the finding.
- **`actions.mode: auto`** uses the lower of the model's score and the computed one, so it can act
  less often than before, never more. Read `msg=confidence` in the logs to see both.
- **The review asks three more questions**, and `lore eval`'s judge now reads as much of the tool
  transcript as the review does, so judging costs more tokens.

- **Findings list what could not be checked**, as `not checked: …` lines under Data gaps and in the
  webhook payload's `unchecked`. A namespace `pod_logs` may not read appears there too.
- **"(reversible)" is decided by code.** A suggestion that can lose data says `⚠️ may lose data, check
  first`. With `actions.allow.reversible_only`, such a suggestion is withheld.
- **`revert_pr` is offered less often**: only for a commit whose own diff was shown, so never when a
  failing app is several commits behind.
- **`kube_events` groups similar events**, `pod_logs`, `controller_logs` and `incident_timeline` keep
  the newest lines, and a Flux owner that is not Ready is no longer reported as drift.

**Before you set `rules`**, run `lore eval --confidence-report -n 5` with your model: it replays the
recorded incidents and prints both scores side by side.

## Changes in 0.22.0

**RunLore now tries not to lose an incident, and says so when it gives up on one.** Check one thing
before you upgrade: an unknown key under `sources.alertmanager` now stops the start. Only `url`,
`receiver` and `enabled` are accepted, and `url` must be an `http(s)` URL with a host.

| | Up to 0.21.0 | From 0.22.0 |
|---|---|---|
| RunLore gives up on an alert | a log line and a metric | also one short "Not investigated" message on Slack and Matrix |
| An investigation fails | retried with no limit | 4 tries: at once, then after 1, 5 and 15 more minutes. A permanent error is not retried |
| The hourly limit is reached | dropped almost at once | waits for a slot, critical first, for up to `investigation.rate_limit.max_wait` |
| A waiting alert resolves | the rest of its group could be lost | the rest of its group is looked at again, and the alert is new if it returns |
| Delivery fails in a way that can pass | one attempt | tried again for `notify.retry_for` |
| RunLore restarts | waiting alerts wait for Alertmanager to repeat them | it can ask Alertmanager what is firing |
| The outcome ledger cannot be read | `serve` does not start | the file is renamed, RunLore starts with an empty one and says so |
| A trigger is not seen for a long time | kept | forgotten after `outcome.forget_after` |

**New settings.** All are optional.

| Key | Default | `0` means |
|---|---|---|
| `investigation.rate_limit.max_wait` | `1h` | give up at once when no slot is free |
| `notify.retry_for` | `1h` | one attempt |
| `outcome.forget_after` | `4320h` (six months) | keep everything |
| `sources.alertmanager.url` | empty: `factory.verify.alertmanager_url` | |
| `sources.alertmanager.receiver` | empty: every receiver | |

**What changes for you**

- **The message.** Alerts given up within the same minute share one message: five by name, then "and
  N more". An alert is reported at most once per hour. The generic webhook and templated notifiers do
  not get it.
- **`rate_limit.max_requeues`** is still accepted. It has no effect and logs a warning.
- **`runlore_investigations_throttled_total`** now counts each waiting request once. Review any
  threshold set on it.
- **Old triggers.** At the first start, triggers not seen for six months lose their count, votes,
  silence and open incidents. What was counted for a catalog entry stays. Set
  `outcome.forget_after: 0` before the upgrade to keep everything.
- **A ledger that cannot be read** becomes `<ledger_path>.unreadable-<UTC time>`. The three newest
  such files are kept. See
  [Troubleshooting]({{< relref "troubleshooting.md#runlore-says-it-could-not-read-its-memory" >}}).
- **Pick up at start.** It needs `sources.alertmanager.url` (or `factory.verify.alertmanager_url`).
  With the Helm chart it also needs a `networkPolicy.extraEgress` rule for Alertmanager's port, since
  the policy opens 443 and 6443 only. See
  [Alertmanager]({{< relref "/docs/integrations/triggers/alertmanager.md#pick-up-after-a-restart" >}}).
- **Shutdown** can take a few seconds longer, up to 33 s. The chart's
  `terminationGracePeriodSeconds: 40` covers it.
- **Waiting alerts and undelivered messages** live in memory. A restart loses them, unless
  Alertmanager still reports the alert as firing and the pick-up is set.

**Going back to 0.21**

- Remove the new keys first: 0.21 refuses to start on a key it does not know.
- 0.21 cannot read a ledger with a line over 1 MiB. Set such a file aside by hand.

## Breaking changes in 0.21.0

**RunLore now compares causes, not wording, before it proposes a knowledge base entry.** This applies
when a model is configured and `forge.dedup_backend` is not set. Your configuration stays valid, but
RunLore behaves differently:

| | Up to 0.20.0 | From 0.21.0 |
|---|---|---|
| A finding is already known when | its wording scores above `forge.dup_score` | the model says its **cause** is the same, with a confidence of at least `forge.dedup_skip_above` (`0.85`) |
| `forge.dup_score` | used | **not used**; a tuned value logs one warning at startup |
| A draft you close without a label | never proposed again | proposed again after 90 days (`curate.rejection_window`). Add `not-kb-worthy` to make it permanent |
| Duplicate drafts | opened, then closed by the curate sweep | not opened |
| A fault that healed by itself | drafted | drafted only if it comes back within 30 days |
| A non-critical alert whose cause is known | investigated again after `investigation.recurrence_cooldown` | the wait doubles each time, up to `investigation.recurrence_cooldown_max` (`12h`) |

Each finding costs up to two more small model calls, or three when the fault healed by itself.

**What you have to do**

- **To keep the previous behaviour**, set `forge.dedup_backend: bm25`.
- **If you set `forge.dedup_skip_above` or `forge.dedup_annotate_above` without a backend**, they were
  ignored and are now used. Startup fails if the first is not greater than the second.
- **Drafts opened by an older version** carry no cause to compare with, so they do not stop a new draft
  for the same cause. Merge or close them after the upgrade.

Whatever the backend, entry pull requests no longer edit `index.md` and `log.md`, so merging one no
longer conflicts with the others. On GitHub, the shared upkeep pull request rebuilds both files, but
only between marker lines. Run [`lore kb index --init`]({{< relref "/docs/concepts/reviewing-knowledge.md#indexmd-and-logmd" >}})
once in your knowledge base to add them.

How it works: [Reviewing knowledge]({{< relref "/docs/concepts/reviewing-knowledge.md" >}}) and
[`forge`]({{< relref "/docs/configuration/configuration.md#forge--the-git-host-for-curation" >}}).

## Breaking changes in 0.16.0

**Nothing to do on upgrade.** `notify.silence.windows` may now list more than five presets while
`notify.slack.silence_button` is off; the bound is only relaxed, so every config that validated
still does. If you later turn `silence_button` on with a longer list, startup fails with an error
naming both keys: trim the list to between two and five entries, or leave the button off.

No release from 0.17.0 to 0.20.0 carries a breaking change.

## Breaking changes in 0.15.0

RunLore is **pre-1.0**, and a breaking change bumps the **minor** version — so a `0.x` upgrade can
still require migration. Read this section before upgrading onto `0.15.0`.

### `investigation.max_tokens_per_investigation` is now a whole-run budget, and its default is raised

The key used to bound the estimated size of the **next request**. It is now a **cumulative** ceiling
on one investigation's model tokens (provider-reported input + output, loop **and** verify), so
twenty steps of 99k each — which previously passed cleanly against a `100000` "budget" — now stop
after the fourth. Read as a run budget that old value funds only four or five steps, so **the default
is raised from `100000` to `400000`** to suit the new meaning. It is *not* unchanged.

A quarter of it (**100 000** at the default) additionally bounds the estimated size of any single
request, and mid-loop compaction triggers at 70 % of that quarter (**70 000**). Those are exactly the
values in force before the ceiling became cumulative, so what one request may cost changes for nobody.

**What you have to do**

- **If you never set the key** — nothing. The raised default is applied for you, and investigations
  that a `100000` run budget would have cut short with `result="budget_exceeded"` now run to
  completion.
- **If you set it explicitly** — your value is **left untouched** and is now read as a whole-run
  budget: a config pinned to `100000` still says `100000`, and now funds roughly four steps rather
  than twenty. Set it to the total you are willing to pay per incident (summed across all turns, not
  the size of one), or `-1` for the previous unbounded behaviour.
- **`0` does not disable it.** `0` applies the bounded default and `-1` is the opt-out, so a config
  written to remove the cap with `0` gets the default instead — the opposite of what it asked for.

Budget for the ceiling **plus one request**: the check compares the *projected* total — already spent
plus the request about to be sent — so a run stops on the first request that would cross, but that
request is still sent: the nudge exists to give the model one turn to conclude. That conceded
request is itself capped at the quarter, so budget **≈1.25×** the number you set. Measured at the
shipped defaults: **≈467 000 tokens delivered against a 400 000 ceiling** (≈1.17×).

Runs stopped by the running total report `reason="tokens_total"`; runs stopped by the per-request
bound report `reason="tokens_request"`, and are fixed by lowering `max_tool_output_bytes` or enabling
`compaction`, not by raising the run budget. Watch
`runlore_investigation_budget_trips_total{reason,stage}` after upgrading. Full reference:
[Configuration → `investigation`]({{< relref "/docs/configuration/configuration.md#investigation--loop-bounds--noise-control" >}}).

### GitHub Enterprise with subdomain isolation must set `forge.git_host`

A GitHub Enterprise install whose `forge.github_api_url` is an **`api.` subdomain** (subdomain
isolation: the API on `api.HOSTNAME`, git and web on `HOSTNAME`) must now set **`forge.git_host`** to
the bare hostname serving its git remotes. `serve` **refuses to start** until it does, rather than
guessing and silently withholding the forge credential from every GitOps repository.

```yaml
forge:
  github_api_url: https://api.ghe.example.com
  git_host: ghe.example.com   # the host your git remotes use — no scheme, path or port
```

The credential is confined to that host because a GitOps `spec.source.repoURL` is cluster state:
whoever can create an Argo CD `Application` or a Flux `GitRepository` chooses where an unconfined
token would be sent. Guessing wrong fails either loudly (the token goes to a host it is not valid
for) or **silently** — withholding it from your own GitOps repo empties `what_changed` on every
investigation, surfacing only as a data-gaps line at the foot of a finding. Loud once at startup
beats quiet forever.

**Every other configuration is untouched and needs no new key**: `github.com`, GitHub Enterprise
serving its API at `HOSTNAME/api/v3`, and GitLab (whose `base_url` is already the instance root that
git, web and API share).

## Upgrading

RunLore is a Helm release — upgrade like any other chart (the chart is an OCI artifact on GHCR;
from a clone of this repo, use the `deploy/helm/runlore` path instead):

```bash
helm upgrade runlore oci://ghcr.io/smana/charts/runlore -n runlore -f values.yaml
```

Your `values.yaml` is the source of truth; the entire agent config under `values.config` is rendered
verbatim into the ConfigMap. Re-apply the same file (with your changes) on every upgrade.

> [!WARNING]
> **Expect ~20s of downtime during the agent's own upgrade (default strategy)**
>
> The Deployment ships with **`strategy.type: Recreate`**: old pods are terminated **before** new
> ones start, so the agent is briefly unavailable while the new version boots and wins the leader
> lease. Set `updateStrategy: RollingUpdate` for near-zero-downtime upgrades (see below).

### `Recreate` vs `RollingUpdate`

Historically `Recreate` was **forced** by a readiness deadlock: `/readyz` was gated on leadership, a
new pod couldn't go `Ready` while the old leader held the `Lease`, and the rolling update stalled
(it also meant standbys were never `Ready`, so `helm upgrade --wait` / Flux kstatus timed out with
`replicaCount > 1`).

That deadlock is gone: readiness now reflects **catalog warmth only** — every warm replica is
`Ready`, and a non-leader replica proxies incoming work to the leader. `RollingUpdate` therefore
works: the new pod warms up, goes `Ready`, the old leader terminates (draining, then releasing the
`Lease`), and a surviving pod acquires it.

`Recreate` remains the shipped default for one reason: it never lets two agent **versions** overlap
mid-rollout (briefly co-serving webhooks and contending for the same lease across versions). The
cost is a short gap **only during the upgrade itself** — crash-failover HA is unaffected: if the
leader dies unexpectedly, the hot standby takes over within the lease window (15s lease / 10s renew
/ 2s retry), no upgrade involved. Prefer zero-downtime upgrades? Set `updateStrategy: RollingUpdate`
after validating it in your environment.

`terminationGracePeriodSeconds: 40` gives the draining leader time to finish (the internal drain is
up to 33s): on shutdown it logs `msg="shutdown: stopping intake; draining in-flight investigation"`,
stops accepting new work, and lets the in-flight investigation complete (25s). It then sends a waiting
"Not investigated" message (3s) and gives waiting deliveries one last attempt (5s).

### Multi-cluster upgrades

Nothing changes on upgrade when `clusters:` is unset — single-cluster installs stay byte-identical.

The `runlore-reader` chart (`oci://ghcr.io/smana/charts/runlore-reader`) is optional and only needed
on remote clusters when `clusters.registry` is configured. Its chart version moves with the main
`runlore` chart; upgrade `runlore-reader` on each remote cluster alongside `runlore` when you use
multi-cluster routing so remote RBAC rules stay in sync.

## What persists across upgrades, restarts, and failover

Alerts that wait to be investigated and messages that wait to be delivered live in memory only. After
a restart, RunLore can [ask Alertmanager what is firing]({{< relref "/docs/integrations/triggers/alertmanager.md#pick-up-after-a-restart" >}}).

> [!IMPORTANT]
> **State is ephemeral by default**
>
> `persistence.enabled` defaults to **`false`**, which backs the data directory with an `emptyDir` —
> wiped on every pod restart, upgrade, and failover. For anything you want to survive, enable the PVC.

When `persistence.enabled: true`, the chart creates one PVC, `<release>-data`, mounted at
**`/var/lib/runlore/catalog`** (`catalog.mountPath`). Because both replicas (leader + standby) must
mount the same data, the PVC defaults to `accessModes: [ReadWriteMany]` — back it with an RWX class
(EFS on EKS, Filestore on GKE, etc.), default size `1Gi`.

Four things live on that volume; point the first three config keys inside the mount path (the chart
auto-defaults the mirror cache for you):

| What | Config key | Notes |
|---|---|---|
| **Catalog git-sync mirror** | `catalog.dir` (= the mount path) | the local clone of your KB repo, re-synced on an interval |
| **Outcome ledger** | `outcome.ledger_path` (e.g. `/var/lib/runlore/catalog/outcomes.jsonl`) | append-only JSONL written by `serve` |
| **Audit log** | `actions.audit_log_path` | hash-chained, required for both `actions.mode=approve` and `actions.mode=auto` (all executing rungs must be audited) |
| **GitOps clone mirrors** | `gitops.mirror.dir` (auto-defaulted to `<catalog.mountPath>/.mirrors` when `catalog.configMap` is unset) | bare `refs/heads/*` + `refs/tags/*` mirrors for `what_changed` and `source_diff`; set `config.gitops.mirror.dir: ""` to opt out to `/tmp` `emptyDir`, and size `persistence.size` above the `1Gi` default for large or multiple GitOps repos |

The ledger, audit log, and `.mirrors` cache sit inside the clone of your KB repository. The
repository must not track them: RunLore refuses to sync a revision that does, and
[says so]({{< relref "/docs/operations/troubleshooting.md#the-catalog-repository-is-refused" >}}).

The **bleve search index is *not* persisted** — it is built in memory (`NewMemOnly`) and rebuilt from
the catalog mirror at startup, so a restart simply re-indexes. Instant-recall quality is unaffected by
losing the index; it depends on the catalog content, which lives in your Git repo.

> [!NOTE]
> **If you run with `persistence.enabled: false`**
>
> The outcome ledger and audit log are lost on every restart, and the catalog re-clones from scratch
> on boot. That's fine for a quick trial, but for the **learning loop** to compound (outcome-weighted
> recall decay) the outcome ledger must persist — enable the PVC for any real deployment.

## Uninstalling

```bash
helm uninstall runlore -n runlore
```

This removes the Deployment, Service, ConfigMap, ServiceAccount, RBAC (ClusterRole/Roles + bindings),
and PodDisruptionBudget. It does **not** remove three things, which you must clean up by hand:

1. **The volume.** The PVC `<release>-data` carries `helm.sh/resource-policy: keep`, so your catalog
   mirror, outcome ledger and audit log survive. A StatefulSet's own claims
   (`catalog-<release>-<n>`) are never deleted by Helm either. To remove them:

   ```bash
   kubectl delete pvc <release>-data -n runlore
   # then delete the backing PV / cloud volume if your StorageClass doesn't reclaim it
   ```

   **Installing again** with the same release name in the same namespace takes the kept PVC back,
   with its data. Use the same `persistence` values: the install fails if they ask to change what a
   PVC cannot change (storage class, access modes, a smaller size). Another release name makes a new,
   empty volume and leaves the old one.

2. **The credentials `Secret`.** The chart never creates it — it only references an existing Secret
   via `envFrom`/`env`. Delete whatever Secret you created for the GitHub App key, LLM API key, and
   notifier tokens:
   ```bash
   kubectl delete secret <your-runlore-secret> -n runlore
   ```
3. **The GitHub App.** It lives in GitHub, not the cluster — RunLore only holds its installation token
   at runtime. If you're done, delete (or uninstall) the App from your GitHub org/account settings so
   its installation and private key are revoked.

The knowledge-catalog **Git repo** is yours and is untouched by any of the above — that's the point:
your accumulated knowledge is portable and outlives the deployment.

## Moving from a Deployment to a StatefulSet

Each StatefulSet replica has a volume of its own, `catalog-<release>-0` for the first one. It starts
empty. The outcome ledger and the audit log stay on the old volume, `<release>-data`, until you copy
them. Switch with `workloadKind: StatefulSet`, then, for a release called `runlore`:

```bash
kubectl -n runlore scale statefulset/runlore --replicas=0
kubectl -n runlore wait --for=delete pod/runlore-0 --timeout=2m
kubectl -n runlore apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: runlore-copy
spec:
  restartPolicy: Never
  securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, fsGroup: 65532}
  containers:
    - name: copy
      image: busybox:1.37
      command: ["sh", "-c", "cd /old && tar -c --exclude=./lost+found . | tar -x -C /new && ls -lA /new"]
      volumeMounts:
        - {name: old, mountPath: /old, readOnly: true}
        - {name: new, mountPath: /new}
  volumes:
    - {name: old, persistentVolumeClaim: {claimName: runlore-data}}
    - {name: new, persistentVolumeClaim: {claimName: catalog-runlore-0}}
EOF
kubectl -n runlore wait --for=jsonpath='{.status.phase}'=Succeeded pod/runlore-copy --timeout=5m
kubectl -n runlore logs runlore-copy && kubectl -n runlore delete pod runlore-copy
kubectl -n runlore scale statefulset/runlore --replicas=1
```

This replaces what RunLore wrote on the new volume since the switch. Under Flux, suspend the
`HelmRelease` first, or it can scale RunLore up again during the copy. The old volume is kept: delete
it yourself once you have checked the new one.

## StatefulSet upgrades from chart ≤ 0.7.0: one-time recreate

Releases installed in `workloadKind: StatefulSet` mode by chart **0.7.0 or older**
stamped the full label set (including `helm.sh/chart` and `app.kubernetes.io/version`)
into the `volumeClaimTemplates` — an **immutable** StatefulSet field. Any upgrade that
bumps the chart or app version therefore fails server-side apply
(`Forbidden: updates to statefulset spec…`) and, under Flux, loops into rollback.

Fixed in the chart (the templates now stamp version-less selector labels), but an
existing StatefulSet keeps its old immutable template. **One-time migration** before
the next upgrade — pods and PVCs are untouched (`--cascade=orphan` deletes only the
controller object; the recreated StatefulSet adopts both):

```bash
kubectl delete statefulset <release-name> -n <namespace> --cascade=orphan
# then let Flux reconcile (or: helm upgrade …) — the StatefulSet is recreated
# with the stable labels and adopts the running pods + volumes.
```

Deployments are unaffected (no immutable template fields beyond the selector, which
was always version-less).
