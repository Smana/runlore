---
title: Security Model
weight: 10
---

What RunLore is allowed to do, how that's enforced, and the honest limitations. This is the **runtime**
security model — how the agent behaves in your cluster. For the LLM-specific trust story — prompt
injection, redaction boundaries, untrusted-output handling, network guards — see the
[LLM security architecture]({{< relref "security-architecture.md" >}}). For reporting a vulnerability, see
[`SECURITY.md`](https://github.com/Smana/runlore/blob/main/SECURITY.md). For the deeper design rationale, see [Design §9]({{< relref "design.md" >}}).

The guiding principle: **safety is enforced in code, not promised in prose.** The agent's own claims
(and the LLM's output) are never trusted for an authorization decision.

## Read-only by default

RunLore reads your cluster, metrics, logs, and network — its only writes are **markdown to Git via
reviewed PRs**. Two independent layers keep it that way:

1. **RBAC grants no write verbs by default.** The ServiceAccount gets `get/list/watch` cluster-wide
   and nothing else (see RBAC below).
2. **The action policy defaults to `off`** (`actions.mode`). No cluster-mutating tool is wired to the
   LLM; the model can only *propose* an action, never dispatch one.

The Curator is cluster-read-only — its "writes" are PRs and issues against your knowledge-base repo,
never the cluster.

## The action gate (climbing the autonomy ladder)

When you enable `actions` (the `suggest → approve → auto` ladder), every executable action passes a
**server-authoritative gate** (`internal/action`) that **re-derives** its safety from a canonical op
registry and **discards the model's own metadata**:

- Reversibility and blast radius come from the registry (only `suspend` / `resume` / `reconcile` are
  executable, all reversible, blast-radius 1) — an unknown op is treated as irreversible and refused.
- The policy envelope enforces `reversible_only`, `max_blast_radius`, an allowed-`kinds` list, and a
  namespace allowlist. **`flux-system` and `kube-system` are always denied** as targets, regardless of
  config; an empty `allow.namespaces` permits nothing.
- The gate is re-validated at **every** execution boundary (approval handling *and* auto), so a stale
  or tampered decision can't slip through (defense in depth).
- The target **name** is corroborated against the resources the investigation actually observed
  server-side (the triggering workload + everything the GitOps read tools returned). An unobserved
  target **never auto-executes** (the action is downgraded to a suggestion); under `approve` it stays
  in the queue but carries an explicit possible-injection warning for the human approver.
- The approver sees what will run in RunLore's own words (operation and target), before the model's
  description, which is marked as the model's. What runs at approval is exactly the registered
  action, checked again.
- `auto` mode starts **paused** (kill-switch engaged, fail-closed) and is gated behind
  confidence/rate/blast limits. It exists but is **not recommended on real clusters**.

The action config is **fail-closed**: `approve`/`auto` won't start without an approval token **and an
audit-log path** (both modes execute cluster mutations, so both must be audited), and `auto`
additionally requires an authenticated webhook, a positive confidence
threshold and rate cap, and a non-empty namespace allowlist (see
[Configuration → actions]({{< relref "/docs/configuration/configuration.md#actions--the-autonomy-ladder-off-by-default" >}})).

## External MCP tools

Remote MCP tools run outside RunLore's action gate: the gate stops RunLore from *executing* cluster
operations, but a remote tool that mutates state server-side would do so the moment it is called.
Treat every configured MCP server as part of your TCB. Two controls bound this: per-server
`mcp.servers[].tools` allowlists (a tool not listed is never registered, so the model can never call
it), and `mcp.require_allowlist: true` to refuse startup unless every server is allowlisted. Tool
*output* remains untrusted data (redaction + no-instruction-following), and per-server discovery
failures are isolated.

## Secret redaction at the LLM and egress boundaries

Tool output and incident text flow to a model provider and, for findings, into your KB PR and chat.
`internal/redact` masks secret-shaped values at **three** boundaries:

1. **Ingress** — incident text before it enters the prompt.
2. **Tool output** — every tool result (pod/controller logs, git diffs, status/event messages) before
   it reaches the model provider.
3. **Delivery** — the finished investigation (root-cause summaries, evidence, suggested actions)
   before it's copied into the KB PR body and chat.

Coverage (high-precision, masks the value while keeping structure): PEM private keys, whole or in
part, JWTs,
GitHub / Slack / AWS / Google / Stripe keys, `user:pass@host` and `redis://:pass@host` URLs,
`Authorization` headers, generic `*(password|secret|api_key|token|…): <value>` pairs (quoted values
with spaces and escaped JSON included), `--password <value>` flags, and the values under a
`kind: Secret` object's `data:`/`stringData:` (YAML, `List` or JSON, in any key order). A masked
Secret value is also **learned**: its base64 blob is decoded and both forms are scrubbed from the
**whole payload**, so the same secret quoted decoded in a log line or encoded in an event does not
outlive the manifest that names it. One shape is masked **structurally** rather than textually: a
container's `env` puts the sensitive word in the *value* of `name:` and the credential under the
literal key `value:`, which no key-name rule can see, so `resource_spec` walks the decoded object
and masks it before anything is rendered.

> [!WARNING]
> **Redaction is a mitigation, not a guarantee**
>
> The ruleset is deliberately high-precision, and the cost of precision is recall: unlabeled
> high-entropy strings, bare AWS secret keys with no context cue, and base64 blobs whose `kind:
> Secret` manifest is **not in the same payload** (decoding happens only with the manifest as
> ground truth — a lone blob is indistinguishable from a SHA or log blob) are **not** caught — see
> [LLM security architecture §2]({{< relref "security-architecture.md#2-secret-redaction-three-boundaries-one-chokepoint" >}})
> for the full list. If you run a **public KB repo** or **untrusted-tenant namespaces**, treat this
> as a gating concern — and prefer **self-hosting the model** (in-cluster vLLM/Ollama), which keeps
> data in-boundary regardless.

## Email addresses stay out of Git

A cloud audit log names a person by their email address. The model and your chat keep it, because a
team needs to know whom to ask. Everything RunLore writes to the knowledge base, on GitHub or
GitLab, shows `[email]` instead: titles, descriptions, comments, commit messages, labels, branch
names and entry text. The forge clients do this themselves, so no feature can skip it.

- **Kept, because they name a machine:** `git@host:…` and other URL or `scp` logins, service accounts
  (`…gserviceaccount.com`), the accounts `git`, `root`, `ubuntu`, `ec2-user` and `noreply`, private
  and cluster domains (`.local`, `.internal`, `.svc`, …), image digests, package versions and
  systemd units.
- **Existing text is not rewritten.** When RunLore edits an entry or a pull request description, only
  what it adds is masked. A revert restores files byte for byte.
- **Not covered:** addresses already in your repository or its history, and addresses written without
  an `@` (`jane at example.com`). The masking is a mitigation: review a pull request before you merge
  it into a public repository.


## Kubernetes Secrets in Git changes

`what_changed` and `source_diff` decide what is a Secret from the **whole file**, before and after
the change, not from the lines the diff happens to show.

- The model sees **key names, never values**. A changed key reads `[REDACTED, changed]` on its new
  side.
- This covers Secrets inside a `List`, JSON, merge keys and anchors, a manifest written as a string
  (a patch), and annotations that copy the Secret (`last-applied-configuration`).
- Comments are removed from a document that holds a Secret. Other documents are shown unchanged.
- A file that names `kind: Secret` and cannot be parsed (a Helm template, for example), or is over
  1 MiB, is shown as `content withheld`.
- The masked values are also removed from the rest of the same result, commit subjects included.
  Values under 6 characters and very common words (`default`, `production`, …) are not, nor are
  names shown anyway: a user called `grafana` does not blank the name of the `grafana` workload.
- Source and Markdown files (`.go`, `.py`, `.ts`, `.md`, …) are not read as manifests. Only the
  text rules above apply to them.
- Not covered: a value in a file with no `kind: Secret`, such as a `secretGenerator` literal or a
  JSON patch.

The forge token is sent only over HTTPS, unless your own forge URL (`forge.github_api_url` or
`forge.gitlab.base_url`) is `http`. An `http` repository is otherwise cloned without it.

## Least-privilege RBAC

The chart's RBAC is scoped tightly (`deploy/helm/runlore/templates/rbac.yaml`):

- **ClusterRole (read-only, cluster-wide):** `get/list/watch` on Flux/ArgoCD resources and `events`,
  `get/list` on `pods` (status only — **not** `pods/log`). No write verb. `patch` is *intentionally*
  never granted cluster-wide.
- **Namespaced Role for pod/controller logs:** `pods/log` (raw log bodies, which can carry secrets/PII) is
  granted only over `rbac.controllerLogNamespaces` (default `flux-system`) — never cluster-wide.
- **Defense-in-depth app-layer guard:** because pod logs are streamed to the external LLM, the `pod_logs`
  tool is *also* strictly constrained by **`config.investigation.pod_log_namespaces`** — a request for
  any namespace outside the list is rejected before the cluster is queried, not just denied by RBAC
  (omitted/`null` falls back to the incident's own namespace only; `[]` disables `pod_logs` completely).
  The chart **auto-defaults `pod_log_namespaces` to `rbac.controllerLogNamespaces`**, so the app-layer
  allowlist tracks the RBAC scope by default (no silent drift and no doomed `pods/log` calls outside the
  RBAC namespaces); leaving both at the defaults limits raw-log reads strictly to `flux-system`. Installs
  that grant `pods/log` RBAC out-of-band in additional namespaces should add them to
  `config.investigation.pod_log_namespaces` explicitly.
- **The log database has its own limit**, off by default: see [below](#log-database-limit).
- **`resource_spec` and `list_resources`' read-only kind allowlist:** `rbac.resourceSpecRules`
  grants `get` **and `list`** on the spec-bearing kinds these tools read (Services, workloads,
  NetworkPolicies, HPAs, PVCs, PVs, Nodes, scrape CRs …). Both verbs are needed because two tools
  share the rules: `resource_spec` reads one object by name (`get`), while `list_resources`
  enumerates a kind (`list`) and is registered automatically alongside it. Granting `get` alone
  leaves `list_resources` permanently denied — and the agent reports that as a **data gap rather
  than an error**, so it reasons around the missing evidence and nothing says why.
  **Overriding `rbac.resourceSpecRules` REPLACES this list rather than merging into it** — a values
  overlay or Kustomize patch that names one CRD leaves you with that one rule and silently drops the
  shipped ten, with no install-time error. To append custom kinds on top of the shipped defaults
  without copying them, use **`rbac.extraResourceSpecRules`** on the main chart (and
  **`extraResourceSpecRules`** on `runlore-reader`); reserve `rbac.resourceSpecRules` for replacing
  or clearing the defaults outright.
  **It ships populated — this is a default grant, not an opt-in menu**: a stock
  install adds 10 rules — 28 resource types, 23 of them granted nowhere else — of cluster-wide
  `get` and `list`, on top of the ClusterRole's 9 base rules. Set
  `rbac.resourceSpecRules: []` to decline it in full (that costs you `resource_spec` and nothing
  else — `workload_ownership`'s owner-chain kinds are granted separately and unconditionally, so
  narrowing this list can never silently truncate an owner chain). Kinds with **neither `.spec` nor
  `.status`** — ServiceAccount, EndpointSlice, StorageClass, ConfigMap — are deliberately absent:
  the read would return nothing while the grant stayed entirely real, and a cluster-wide
  ServiceAccount read in particular exposes the IRSA / Workload-Identity role ARNs in its
  annotations. It is an **allowlist, never a wildcard**, on purpose: `resources: ["*"]` includes
  `secrets`. Both charts enforce these guardrails in `values.schema.json` on `resourceSpecRules` and
  `extraResourceSpecRules`: `verbs` are restricted to `get`, `list`, or `watch` only, and
  `resources` can never include `*` or `secrets`. The tool refuses the `Secret` kind before *and*
  after resolution — a spelling that case-folds to "secret", and any resource literally named
  `secrets` in any API group, is refused — but that is an application-layer policy. **RBAC is the
  boundary.** A kind missing from the list is reported to the model as a *denial*, never as a
  missing object, so a gap degrades the tool instead of fabricating evidence.
- **Namespaced Role for actions:** only when `rbac.allowActions` is set, `get/patch` on
  `kustomizations`/`helmreleases` over `rbac.actionNamespaces` — a bounded, opt-in blast radius that
  must mirror `config.actions.allow.namespaces`.

## Multi-cluster isolation

When `clusters.registry` is configured, four boundaries keep investigations and actions isolated
per cluster:

- **Fail-closed cluster routing.** Only clusters listed in `clusters.registry` are ever read —
  including the local cluster, which must have an explicit `in_cluster` entry to be investigated.
  An alert carrying none of `clusters.cluster_labels`, or naming a cluster not in the registry, is
  **never** routed to the local cluster: it is dropped if the trigger policy would not investigate
  it, or reported as "Not investigated" with the routing reason if it would. The registry entry's
  `environment` overwrites the alert's environment label before the trigger policy runs, so an
  untrusted alert label cannot promote or demote an incident's environment.
- **Remote read-only RBAC (`runlore-reader`).** Remote clusters install the `runlore-reader` Helm
  chart (`deploy/helm/runlore-reader`), whose default `ClusterRole` matches the main chart's
  read-only rules — **no `secrets`, no `configmaps`, no wildcard resources**, and no write verbs.
  `pods/log` stays namespace-scoped via per-namespace `Role`s over `podLogNamespaces` (default
  `[flux-system]`).
- **Per-cluster `pod_log_namespaces` isolation.** Each cluster's `pod_log_namespaces` list is
  enforced independently on its own inside its `ClusterScope`, never leaking another cluster's list
  into the `pod_logs` tool or its advertised description. Omitted or `null` inherits
  `investigation.pod_log_namespaces`, a non-nil list is strictly enforced for that cluster, and
  `[]` disables `pod_logs` on that cluster. Set each spoke entry's `pod_log_namespaces` to match
  that spoke's `runlore-reader` `podLogNamespaces`.
- **Executor guard and server-side cluster stamping.** Every `Action` has its `cluster` stamped
  server-side from the routed request — never from model output — and carried into pending
  approvals, approval cards, and the tamper-evident audit log. A guard in front of the cluster
  executor refuses any cluster-mutating action whose cluster is not the `in_cluster` entry with
  `actions.enabled: true`. Findings for clusters without actions enabled drop to `suggest` mode
  with no Approve button. `revert_pr` skips the cluster guard and remains allowed for any cluster,
  since it is a Git operation already gated by `allowed_repos` and server-observed commits.

## Log database limit

`investigation.log_namespaces` limits what the log tools can read from VictoriaLogs, Loki,
Elasticsearch or OpenSearch: the listed namespaces plus the incident's own. It is **not set by
default**, so the model can search every namespace the log database holds.

The limit is applied to each request, not to the model's query text:

| Database | How | What is refused under a limit |
|---|---|---|
| VictoriaLogs (v1.8.0 or later) | `extra_filters`, which also covers sub-queries | the `stream_context` pipe, which re-reads streams without the filter |
| Elasticsearch, OpenSearch | a `filter` clause around the query | `discover_log_fields` (a mapping cannot be filtered); a namespace field that is not `keyword` and has no `.keyword` sub-field |
| Loki | a namespace matcher in every stream selector | a query that cannot be read with certainty, for example with `/` or `'` outside a string |

The namespace comes from `logs.fields.namespace_field`. Check that your collector fills it: a
wrong name matches nothing. The incident's namespace comes from the alert, so whoever can send an
alert chooses that one namespace. The limit covers these three tools only, not `pod_logs` and not
MCP tools.

## Credentials & the GitHub App

- **Short-lived tokens, no PAT.** The GitHub App mints an RS256 **JWT (~9 min)**, exchanges it for a
  **~1-hour installation token**, and refreshes ~1 minute before expiry. There is no long-lived
  personal access token; revocation is central (uninstall the App).
- **Each token is narrow.** RunLore asks GitHub for a token that writes to the KB repository only, and
  for others that only read, to clone and to read pull requests. A revert gets a token for its own
  repository. See [what each token may do]({{< relref "/docs/integrations/forge/github.md#what-each-token-may-do" >}}).
- **The App is not.** GitHub gives it the same permissions on every repository it is installed on, so on
  a GitOps source repository installed for the what-changed diff its private key can write too. Install
  it on as few repositories as you can, and require a review on their default branch. Disable the App's
  webhook. See [Getting started → GitHub App]({{< relref "getting-started.md" >}}).
- **The clone credential is confined to one host — on the paths that read a repo URL from the
  cluster.** RunLore attaches the forge token only to clones of `forge.git_host` (derived from
  `github_api_url` / `gitlab.base_url` unless you set it); any other host clones anonymously. This
  matters because a GitOps `spec.source.repoURL` is *cluster state* — a namespace admin who can
  create an Argo CD `Application` or a Flux `GitRepository` would otherwise choose where the token is
  sent. A GitHub Enterprise install with subdomain isolation must name `forge.git_host`, and **fails
  config load** until it does, so the credential is never quietly withheld from your own GitOps repo
  either. The confinement is implemented as the `TokenHost` field on the differ that `what_changed`
  and `source_diff` share.
- **The catalog git-sync is outside that confinement, and rests on a different argument.** The
  catalog syncer has no host field, so it sends its credential — `catalog.git.token_env`, or the
  shared forge GitHub App identity when that is unset — to whatever `catalog.git.url` names, on any
  host. `forge.git_host` does not gate this path and setting it changes nothing here. The reason
  this is not the same exposure as the GitOps case is that `catalog.git.url` is **operator config,
  not cluster state**: changing it means changing `runlore.yaml`, which no namespace admin can do.
  Treat it accordingly — point it at a host you would hand the forge credential to, and give it a
  dedicated read-scoped `catalog.git.token_env` when the catalog lives somewhere the forge App
  identity should not reach.
- **Secrets by indirection.** Every credential is referenced by the *name* of an env var / Secret key,
  never inlined in config — so config can't leak a secret (see [Configuration]({{< relref "/docs/configuration/configuration.md" >}})).
- **Webhook auth.** The incident webhook accepts a bearer token (`server.webhook_token_env`). It is
  **mandatory once any model is configured** (the `serve` path fails closed — an unauthenticated
  webhook must not reach the LLM and bill the model) and also enforced by `config.Validate` under
  `actions.mode=auto`. It is warning-only for the model-less log-only investigator. Pair it with a
  restrictive NetworkPolicy.
- **Failed-auth backoff.** Failed authentications on the control endpoints and the alert webhook are
  rate-limited per remote host: after 10 consecutive failures the host is blocked for 1s, doubling up
  to a 60s cap, and the block is checked before the token compare. A correct token always clears the
  counter. Behind a shared NAT this can delay a legitimate caller for at most one block window during
  a live attack. Tokens should be ≥128-bit random values (e.g. `openssl rand -hex 16`); the backoff
  is a brake on weak tokens, not a substitute for a strong one.
- **Behind a follower, the client still counts, not the follower.** A follower that proxies a request
  to the leader names the client's address and signs it with a key derived from all of the webhook
  token, the approval token and the Slack signing secret. Without a valid signature (a forged header,
  an older replica during an upgrade, or none of the three set) the direct address counts. Someone who
  holds all the configured secrets among the three can sign any address, and so block that address.
  With only a webhook token, that is every holder of the webhook token.

## Tamper-evident audit log

Every action attempt — gate result, op, target, actor, outcome — is appended to a **hash-chained**
JSON log (`internal/audit`): each record carries the previous record's hash, and the file is `0600`
and **fsync'd after every write**. Outcomes recorded: `attempting` / `executed` / `failed` /
`interrupted` / `dry-run` / `skipped` / `denied` / `rejected`, plus `note` when RunLore changes the
log itself. A rejection and a refused click (`denied`) name the person.

**No action without its record.** An `attempting` record is written before an action runs. If it
cannot be written (full disk, read-only volume), the action is refused. The result is recorded after.
An attempt left without a result, by a crash for example, gets an `interrupted` record the next time
the log is opened, and a warning in the RunLore log: check the target.

**What damage does.** Both executing modes are **required** to set `actions.audit_log_path`.

| State of the log | `approve` / `auto` | `off` / `suggest` |
|---|---|---|
| Intact, empty or absent | works | works |
| Last line unfinished (a crash during a write) | the line is moved to `<log>.torn-<time>`, a record says so, then works | the same |
| A write fails | the partial line is cut off and the action refused. If it cannot be cut off, no further action runs | a warning |
| Looks edited, or cannot be opened | investigates, **refuses every action**, posts one line in Slack at start, and knowledge base upkeep in `serve` is off | a warning; `serve` keeps appending |
| Moved, removed or cut while open | refuses every action until the next start | records fail with a warning until the next start |

`runlore_audit_healthy` on the leader is `0` while the log cannot be used.

**Repairing.** `lore audit archive --path <audit.jsonl>` keeps the damaged log as
`<log>.archived-<time>` and starts a new one, whose first record names the old file and its SHA-256.
RunLore accepts actions again after its next start.

**Verifiable on demand.** `lore audit verify --path <audit.jsonl>` (or `--config <runlore.yaml>`)
re-walks the chain, also while RunLore runs: it prints `OK: chain intact (<N> records)`, then each
attempt without a result, or prints the first broken link and exits non-zero.

**Replicas.** Only the leader opens the log for writing, and verifies it again each time it becomes
leader. Writers lock the file, so the two that overlap during a failover keep one chain. The volume
must support file locks.

**What the chain cannot detect.** Verification catches **insertion**, **edit** of a recorded field and
**mid-chain deletion**. It does not stop someone who can write the file:

- they can edit a record and recompute every hash after it;
- they can drop the most recent records, or replace the whole file, and what remains still verifies.

The remedy is a copy of the log, or of its last hash and record count, kept outside the volume where
RunLore's identity cannot rewrite it. RunLore does not make that copy.

**A log inside the catalog's clone.** `actions.audit_log_path` may sit under `catalog.dir`, as in the
chart's examples. A catalog sync never writes to it: a revision that tracks the log, or any other
file RunLore keeps there, is refused before a file changes. This holds for the commons too.

## The feedback channels (👍/👎) — exposure & trust model

Human feedback ratings weigh recalled-knowledge trust and re-arm the recurrence cooldown, so the
channels that carry them are part of the security surface. The two channels have opposite exposure
profiles and one shared trust model.

**Shared trust model — votes are workspace/room-scoped opinions.** Feedback is deliberately
*unprivileged*: any authenticated member of your Slack workspace / Matrix room can rate (it is an
opinion feeding the learning loop, not a cluster mutation — approve/reject keep their allowlist).
The blast radius of a hostile voter is bounded by construction: **one live vote per (incident
trigger, user), latest wins** (no stacking), a vote is one Bernoulli observation in the same Beta
posterior as resolve signals (several independent voters are needed to move an established entry),
recalled answers still pass the adversarial verify pass, recall confidence is hard-capped at 0.90,
and the worst a 👎 campaign achieves is *extra fresh investigations* (cost, not wrong answers —
decay fails toward re-investigation, never toward trusting). Every vote is an append-only ledger
line carrying the voter's stable id, so a campaign is auditable after the fact.

**Slack (`notify.slack.feedback_buttons`) — an exposed endpoint, hardened.** Clicks arrive on
`POST /slack/interactions`, which must be reachable from Slack's servers. Every request is verified
against the app **signing secret** (HMAC-SHA256 over the raw body, ±5-minute timestamp window
against replay, constant-time compare) *before* any parsing-derived action; unsigned or stale
requests are rejected and the body read is capped at 1 MiB. Replay within the window is idempotent
by the vote dedup. The message-update callback (`response_url`) is restricted to
`https://*.slack.com` with a bounded client (no SSRF). **Expose only the paths you use, not the
pod**: route `/slack/interactions` — and, if [thread capture](#slack-thread-capture-notifyslackthread_capture--a-second-exposed-endpoint)
is also enabled, `/slack/events` too — through your ingress/gateway, and nothing else; the same
listener also serves the alert webhook (open when `server.webhook_token_env` is unset!), `/metrics`,
and the token-gated control endpoints, none of which belong on the internet. If any part of the
server is reachable from outside, set `server.webhook_token_env` regardless of action mode.

**Matrix (`notify.matrix.feedback_reactions`) — nothing exposed, one explicit check.** Reactions
arrive over the client-server `/sync` **long-poll — an outbound HTTPS request** authenticated by
the notifier's existing access token. No inbound endpoint, no signing secret, no NetworkPolicy
change; responses are size-capped before decoding. The one attack Matrix enables that Slack cannot
is **attribution forgery**: any room member could post their own message carrying the
`io.runlore.trigger_key` content field and vote on it, misdirecting ratings to an arbitrary
incident. The listener closes this by resolving its own identity (`/whoami`) at startup and
counting a vote **only when the reacted-to event was sent by the bot itself** — and it refuses to
listen at all until that identity is known. Operational requirement: because vote identity is room
membership, use an **invite-only room** (and prefer disabling federation for it); in a federated
room, remote homeservers assert their own users' identities.

## Slack thread capture (`notify.slack.thread_capture`) — a second exposed endpoint

Opt-in and separate from the feedback channels above: replying `@runlore note: …` inside an
investigation thread lets a human write what they know straight into a knowledge-base PR, never
applied automatically — but it is **not** reviewed and merged like any other curated entry. It has
its own, deliberately different lifecycle: a note PR is markerless by design (no `DupFingerprint`),
so `curate`'s dedup pass never auto-closes it as a "duplicate" of another note on the same recurring
incident — closing one outright would discard a human's contribution. It is **not** exempt from the
stale sweep, though: an untouched note past the configured staleness window is closed like any other
stale draft, with a comment that says so and invites reopening — routine housekeeping, not a
rejection, and nothing is discarded (reopening the PR restores it for review). It shares the Slack
interactivity callback's *exposure* story above, but none of its vote trust model, which is why it
gets its own section here instead of folding into that one.

Mentions arrive on `POST /slack/events`, a Slack Events API Request URL subscribed to `app_mention`
only — never `message.channels` — so RunLore reads nothing in a channel it was not addressed in. The
route exists on every deployment, but is a no-op unless opted in: with `notify.slack.thread_capture`
off (the default) it answers **404**, exactly like `/slack/interactions` above when no feedback path
is configured. Once enabled, every request passes the *identical* check as the interactivity
callback, before any parsing-derived action: HMAC-SHA256 over the raw body against the app
**signing secret**, the same ±5-minute timestamp window against replay, constant-time compare, and a
1 MiB body cap. The Events API subscription handshake (Slack's `url_verification` challenge) is
verified the same way, so an attacker cannot repoint your endpoint by guessing the Request URL. See
**Expose only the paths you use** above — `/slack/events` needs the same ingress treatment as
`/slack/interactions`, nothing more.

## Matrix thread capture (`notify.matrix.thread_capture`) — a widened `/sync` filter

Opt-in and separate from the feedback channels above, same as Slack's: replying `@runlore note: …`
inside an investigation thread lets a human write what they know straight into a knowledge-base PR —
reviewed and merged like any other curated entry, never applied automatically. It shares Matrix
feedback's *exposure* story above (nothing inbound-reachable), but not its vote trust model, which is
why it gets its own section here too.

**The `/sync` filter widens while this is on — stated plainly, not softened.** With
`notify.matrix.thread_capture` off (the default), RunLore's `/sync` filter requests only
`["m.reaction"]`: the process receives reactions in the configured room and nothing else. With
`notify.matrix.thread_capture: true`, the filter widens to `["m.reaction","m.room.message"]` —
**the process now receives message events** from the configured room, where before it received only
reactions. That is what the option does the moment it is on; it is not a hypothetical worst case.

RunLore does not act on every message it receives. Two checks run before anything else happens: is
the message addressed to it (`m.mentions`, or the bot's own MXID/localpart appearing in the body —
the same detection `addressed()` implements in the listener), and is it rooted, via the `m.thread`
relation or the `m.in_reply_to` fallback, in one of RunLore's own investigation messages (the same
sender-is-the-bot trust anchor the feedback-reactions attribution check above uses). A message that
fails either check is dropped immediately, and its body is never logged. But — the honest part —
**every message in the room does transit the process first**: the homeserver delivers it over
`/sync`, and RunLore parses it far enough to run those two checks, before deciding to discard it. A
member's ordinary chatter, and anything typed in a thread RunLore never started, reaches the process
and is read, even though nothing from it is ever stored or written anywhere.

**The trade Matrix makes here is the transport's genuine advantage over Slack.** Enabling this needs
no exposed HTTP endpoint, no ingress change, and no new Kubernetes permission: the widened filter
rides the same outbound long-poll RunLore already runs for `feedback_reactions`, so there is nothing
new to route through your ingress or open in a NetworkPolicy. Weigh the two transports' opposite
trade-offs before choosing between them: [Slack's thread
capture](#slack-thread-capture-notifyslackthread_capture--a-second-exposed-endpoint) keeps its
inbound event stream limited to `app_mention` but adds an exposed, internet-reachable endpoint;
Matrix's stays unexposed but widens what it reads from a room it already polls.

Operational requirement, same reasoning as `matrix.feedback_reactions` above: use an **invite-only
room**. With thread capture on, every room member's messages reach the process (even though only an
addressed, correctly-rooted one is ever acted on), so an open room widens who can even attempt to be
heard by it.

## Read-only KB HTML explorer (`server.kb_ui`)

Opt-in (`server.kb_ui.enabled: false` by default) and strictly read-only (`GET`/`HEAD` only; all
other methods return `405 Method Not Allowed`). When enabled on `lore serve`, `/kb` and
`/kb/entry/{path...}` are served directly by each replica from its warm catalog and optional
read-only outcome ledger (never leader-forwarded, mirroring `/mcp`). Local `lore kb serve` binds
loopback `127.0.0.1:8081` by default.

- **Zero JavaScript & strict CSP.** Every response carries
  `Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'`,
  `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, and `Referrer-Policy: no-referrer`.
- **Escape-first markdown rendering.** OKF entry bodies are HTML-escaped before any safe subset
  formatting (headings, lists, code blocks, `https://`-only links) is emitted, neutralizing stored
  XSS payloads from untrusted markdown. Entry paths are matched strictly against the in-memory
  catalog index, rejecting path traversal (`..`) with `404`.
- **Optional Bearer authentication.** Set `server.kb_ui.token_env` to require a constant-time
  `Authorization: Bearer <token>` header (an empty variable fails closed with `401`). Without it,
  startup logs a warning and any caller admitted on the serve port can browse `/kb`.

## Honest limitations

- **The model sees cluster data.** Even with redaction, tool output reaches your model provider. The
  strongest mitigation is self-hosting the model in-cluster. The redaction recall gaps above are real.
- **RCA can be wrong.** Frontier RCA is sub-50% on real incidents; `unresolved` is a first-class
  output and an adversarial verify pass can only *lower* confidence. Treat findings as hypotheses, and
  the human PR review as the load-bearing quality gate.
- **Prompt injection is bounded, not impossible.** A poisoned alert or KB entry can bias an RCA, but it
  **cannot** trigger a write — the action gate ignores model-authored authorization fields, and recall
  is disabled under auto-execution so a poisoned catalog entry can't short-circuit into an action.
