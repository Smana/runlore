---
title: Security Architecture
weight: 20
---

RunLore feeds **attacker-influenceable text** — alert annotations, pod logs, Kubernetes events, git
diffs, MCP tool output — to an LLM, and then delivers the model's reply to chat, a git repo, and (on
the upper autonomy rungs) a cluster executor. That is the textbook prompt-injection setup: anything
in that text can *tell the model what to do*, and no model reliably refuses.

This page explains how RunLore is built so that a successful injection **degrades an answer, not a
cluster**. It is the companion to the [Security model]({{< relref "security-model.md" >}}) (permissions, RBAC, audit)
and [Design §9]({{< relref "design.md#9-safety--trust-model" >}}) (rationale): this page is the LLM-specific trust
story, sourced from the code paths it cites.

The design stance, in one line: **the model is an untrusted text generator inside a trusted Go
program.** Every security-relevant decision — what executes, what leaves the cluster, what renders in
chat — is made by server code that treats model output the same way it treats alert text: as data.

---

## 1. The core invariant: the model proposes, the server decides

The investigation loop gives the model read-only tools and exactly one structured exit:
`submit_findings`. A finding may include *proposed* actions, but a proposal is inert text until the
server-side action gate (`internal/action`) lets it through.

### A closed registry of executable operations

The only operations an executor can ever run are the ones in the canonical registry
(`internal/providers/providers.go`):

```go
var Ops = map[string]OpSafety{
    "suspend":   {Reversible: true, Blast: 1},
    "resume":    {Reversible: true, Blast: 1},
    "reconcile": {Reversible: true, Blast: 1},
    "revert_pr": {Reversible: true, Blast: 2, ApproveOnly: true},
}
```

Three reversible cluster GitOps operations (`suspend`, `resume`, `reconcile`, blast-radius 1) plus
one approve-only deterministic Git-revert operation (`revert_pr`, blast-radius 2, `ApproveOnly: true`).
There is no `delete`, no `apply`, no `exec`, and no cluster-mutating MCP tool. A model that
"invents" an op proposes something the registry doesn't contain — the gate refuses it as
`unknown op`.

`revert_pr` carries additional structural safety invariants:
- **Hard-blocked from `auto`:** `ApproveOnly: true` is enforced in both `Policy.Review` and
  `Auto.runOne` and cannot be overridden by config.
- **Server-derived commit target:** `Action.Revert` is populated exclusively from server-observed
  GitOps changes (`what_changed`, never `source_diff` or model-authored SHAs). Unobserved SHAs,
  `source_repos`, and multi-commit ranges have `Op` stripped to an advisory suggestion.
- **Pure-Go deterministic Draft PR/MR only:** `internal/executor/revertpr` never shells out to `git`
  and never auto-merges. It fails closed on merge/root commits, >50 files, protected paths
  (`flux-system`, `kube-system`, `.github/**`, `.gitlab-ci.yml`, `.gitlab/**`, plus operator
  `protected_paths`), submodules, a file and a directory changing places, or empty `allowed_repos`.
- **One commit, on the right branch:** the repository must be in `allowed_repos` **and** on the
  forge's own host, and the commit must be on the default branch.
- **No later edit is undone:** every file the commit touched must have, at the head of the default
  branch, the same content and mode as at that commit. RunLore compares blob hashes in Git trees,
  not a file list the forge may cut.
- **Exact restore:** content and mode come from the parent commit. GitLab's API cannot create a
  symbolic link, so that revert is refused there. The new branch is read back before the pull request
  is opened.
- **Nothing is deleted or overwritten:** a branch left by a failed attempt is reused only when it is
  one commit on the default branch's history holding exactly this revert. The same holds for a pull
  request that is already open from that branch, which must also target the default branch. Otherwise
  RunLore refuses and names the pull request.
- **Credential separation:** requires dedicated `actions.revert_pr.forge` credentials unless the
  operator explicitly opts in with `reuse_forge_credentials: true`. On GitHub, the token reaches the
  repository of the revert only, and writes contents and pull requests.

### Server-derived safety metadata

The model is not asked whether an action is reversible, and a claim it sends anyway is ignored. Its
`submit_findings` schema *does* let it claim a small `blast_radius`, and the gate throws that claim
away. `deriveSafety` (`internal/action/safety.go`) sets reversibility and blast radius from the
registry for every executable action; an unknown op is marked not-reversible. A suggestion with no
op is never executed: `reversible_only` withholds it only when its wording can lose data.
Model-authored safety fields never reach an authorization decision.

### The autonomy ladder fails closed

`actions.mode` is `off | suggest | approve | auto` (default `off`). The fail-closed properties are
structural, not configuration hygiene:

- **`off` (default):** proposals aren't even surfaced.
- **`suggest`:** proposals are shown, never executed.
- **`approve`:** execution requires an authenticated human approval (see [§5](#5-server-authentication)).
- **`auto`:** unattended execution of reversible, in-envelope actions — with the sharp edges filed
  down in code (`internal/action/auto.go`):
  - the **kill-switch starts engaged**: `NewAuto` constructs with `paused: true`, so a process or
    leader restart can never resume unattended execution on its own — an operator must explicitly
    `Resume()` through an authenticated endpoint;
  - an **empty namespace allowlist permits nothing** (`internal/action/policy.go`:
    `namespaceViolation`) — there is no "allow all" default;
  - **`flux-system` and `kube-system` are hard-denied** as targets regardless of config
    (`builtinProtectedNamespaces` in `internal/action/safety.go`); operators can extend the deny
    list, never shrink it;
  - config validation (`internal/config/config.go` `Validate`) refuses to start `auto` without an
    approval token, an audit-log path, an authenticated webhook, a positive confidence threshold,
    and a positive rate cap.

### Unobserved action targets never auto-execute

The gate validates *op*, *kind*, and *namespace* — but the target **name** is model-authored, so a
prompt-injected finding could steer an otherwise in-envelope action onto an arbitrary named
resource. Each investigation therefore tracks the resources it confirmed **server-side**
(`internal/investigate/observedresources.go`): the request's own workload (the alert/failure
subject always counts), plus everything `what_changed`, `gitops_resource_status`, and `gitops_tree`
actually read. An executable action whose target was never observed is handled per rung
(`guardUnobservedTargets`):

- **`auto`:** the executable op is **stripped** — the proposal is still delivered, but only as a
  suggestion. A hallucinated or injected target cannot reach an unattended cluster write.
- **`approve`/`suggest`:** the action stays executable but it carries an explicit
  *"target was never observed server-side"* warning into the approval queue and chat message. The
  human approval is the gate; the observed set is a heuristic with false negatives (a legitimate
  target the investigation never re-read), so under a human gate its verdict is advisory — it arms
  the approver rather than silently starving the queue.

### Recall is disabled under auto

The knowledge catalog is community-shaped markdown — **untrusted input**. Under `off`/`suggest`/
`approve`, a catalog hit can short-circuit an investigation (instant recall), and even then the
recalled finding goes through the adversarial verify pass ("catalog content is untrusted"). Under
`auto`, instant recall is disabled outright (`internal/investigate/loop.go`):

> *Instant recall is disabled under auto-execution: a poisoned catalog entry must not short-circuit
> a real investigation straight into an auto-executed action.*

A crafted KB entry can therefore bias a *suggestion*; it cannot become an unattended cluster write.

### Re-validation at the execution boundary (TOCTOU)

The envelope is checked when actions are surfaced (`Policy.Review`) **and re-checked at every
execution boundary**, so a decision made earlier can't go stale between check and use:

- `Approvals.Approve` (`internal/action/approvals.go`) **claims** the pending entry under the same
  lock that reads it — two concurrent approvals of one id cannot both execute — then re-runs
  `deriveSafety` + `policy.violation` before touching the executor, which makes its own checks again
  (`revert_pr`: the same ones as before the button was offered). The action runs on a context the caller cannot cancel, with a 2 minute limit. One that fails stays
  approvable until it expires.
- The line a human approves (`action.Describe`) is built from the operation and target alone, and
  escapes every character a Kubernetes name or repository path cannot hold, so neither model prose
  nor a crafted name can imitate it, add a mention or hide part of it.
- `Auto.runOne` (`internal/action/auto.go`) re-checks the kill-switch immediately before executing
  (a `Pause()` landing mid-gate wins), re-derives safety, re-validates the full envelope, and only
  then reserves a rate-limit slot — so a denial can't burn budget for an action that never ran.

### Structural untrusted-data delimiters at every LLM boundary

As defense-in-depth alongside the server-side gates above, `internal/untrusted` wraps all
attacker-influenceable inputs entering RunLore's **8 LLM call sites** — the investigation loop
(seed prompt and every built-in/MCP tool result), adversarial verify pass, recall reranker,
compaction summarizer, thread chat responder, KB semantic validator, KB import enricher, and the
eval judge (where ground truth stays outside the untrusted block) — in deterministic XML-style
boundaries:

```xml
<untrusted_data source="tool:pod_logs">
...
</untrusted_data>
```

- **Tag-breakout and attribute neutralization:** `untrusted.Wrap` sanitizes the `source` attribute
  to `[A-Za-z0-9_.:/-]` and neutralizes any embedded `<untrusted_data` or `</untrusted_data` tags
  (case-insensitive, whitespace-tolerant) by rewriting `<` to `&lt;`, so untrusted text cannot
  close or spoof the boundary.
- **Strict ordering (`redact → truncate → wrap`):** every tool result and bounded excerpt is
  redacted first, truncated to its byte budget second, and wrapped last (with `untrusted.Unwrap`
  used before re-slicing an already-wrapped transcript), so truncation can never clip a closing
  `</untrusted_data>` tag. A very long tool result is also shortened once before redaction, see
  [§2](#2-secret-redaction-three-boundaries-one-chokepoint).
- **Static prefix-cache stability:** the system-prompt notice (`untrusted.SystemNotice`) and tag
  shape are static across investigations (no per-request random nonces), preserving cross-request
  prompt caching across Anthropic, OpenAI, and Gemini as well as deterministic replay tests.

Delimiters are defense-in-depth, not a guarantee — see [§7](#7-what-this-architecture-does-not-claim).

---

## 2. Secret redaction: three boundaries, one chokepoint

Tool output flows to a model provider and, quoted as evidence, on into a (possibly public) KB pull
request and chat. `internal/redact` masks secret-shaped values at three boundaries, all in
`internal/investigate/loop.go`:

1. **Ingress** — the incident text (alert annotations/messages) is redacted before it enters the
   seed prompt, so a secret pasted into an alert never reaches the model provider.
2. **The tool-output chokepoint** — every tool result passes through
   `redactOutput` before joining the message history. Because *all* tools —
   built-in and **MCP** — share this one call path, an operator-added MCP tool gets the same
   protection with zero extra wiring. Redaction runs **before** truncation, so a secret that
   straddles the size cap is masked, not sliced into an unrecognizable (and unredacted) fragment.
   And because the model only ever *sees* redacted text, the evidence it later quotes into findings
   inherits the protection.
3. **The egress catch-all** — `redactInvestigation` re-scrubs the finished investigation (title,
   root-cause summaries, evidence, unresolved notes, action names and descriptions) in `deliver`,
   just before chat/KB delivery. This is the only boundary that also covers **non-model text**
   appended after the loop — e.g. the recall-confirmation step's pod-status lines, or the raw
   incident title.

**The work is bounded.** Redaction takes a time proportional to the length of the text, whatever the
text holds, and reads at most four times `max_tool_output_bytes` of a tool result: its start and its
end, cut between two lines, or between two fields of a very long line. The bytes left out are counted
in the `[truncated N bytes]` mark. A result that names a `kind: Secret` is read whole, because the
kind can be far from the values. Past 1 MiB, such a result is withheld and says so. With
`max_tool_output_bytes: -1` there is no limit at all.

What the ruleset catches (`internal/redact/redact.go`): PEM private keys, whole or in part, JWTs, GitHub /
Slack / Stripe / Google / OpenAI-style / AWS key formats, `user:password@host` URLs, `Bearer`/
`Basic` authorization values, generic sensitive `key: value` pairs (`password`, `secret`,
`api_key`, `token`, `dsn`, `connection_string`, …), secret command-line flags (`--password pw`),
and the **values under `data:`/`stringData:` of a `kind: Secret` object** in YAML or JSON.

A private key is found without its `BEGIN` or `END` line, and from two consecutive lines of its body,
also behind a log prefix, in a diff or in a JSON string. The log and diff tools look for keys before
they leave lines out. Certificates and public keys stay readable when their `BEGIN` or `END` line is
there.

Git changes are stronger than text: `what_changed` and `source_diff` mask Secrets from the whole
file before the diff is computed. See
[Kubernetes Secrets in Git changes]({{< relref "security-model.md#kubernetes-secrets-in-git-changes" >}}).

One shape is **structural rather than textual**. The ruleset is key-name oriented — it masks
`password: <value>` because the sensitive word is the *key*. A Kubernetes container's env inverts
that: the sensitive word is the *value* of `name:`, and the credential sits under the literal key
`value:`, which is in no keyword vocabulary. `redact.SensitiveNameValues` therefore walks the
decoded object — every `{name, value}` pair, at any depth, so an embedded PodSpec in a CRD is
covered too — and masks the value when the name is credential-shaped, **before** anything is
marshalled to YAML. `resource_spec` applies it to every object it reads. A `valueFrom` reference is
left intact: it names a Secret key rather than carrying it.

> [!WARNING]
> **Redaction is a mitigation, not a guarantee**
>
> The ruleset is deliberately **high-precision**: it masks values while preserving structure (the
> key name, the diff line) so the investigation can still reason — "the password field changed" —
> without the secret. The cost of precision is recall. Things the regexes deliberately do **not**
> catch:
>
> - a **bare 40-character AWS secret key** with no adjacent context cue (`aws_secret_access_key`,
>   a `key:`/`key=` form) — a bare `[A-Za-z0-9/+]{40}` rule would false-positive on every git SHA
>   and base64 log blob;
> - **unlabeled high-entropy strings** — a password sitting in free prose with no recognizable
>   prefix and no key label;
> - **base64 blobs whose `kind: Secret` manifest is not in the same payload** — when the manifest
>   IS present, its `data:` values are decoded and both the blob and the plaintext are scrubbed
>   payload-wide; without it there is no ground truth, and a lone blob is indistinguishable from a
>   git SHA or a benign base64 log blob, so it is not decoded speculatively;
> - a **single line of a private key** with no other line of it next to it: it looks like any other
>   base64;
> - secrets under a key name outside the sensitive-keyword vocabulary.
>
> If you run a public KB repo or untrusted-tenant namespaces, the strongest mitigation is
> **self-hosting the model** (in-cluster vLLM/Ollama), which keeps data in-boundary regardless of
> redaction recall.

**The `Action.Name` lesson.** The egress pass originally scrubbed `Action.Description` but not
`Action.Name` — which `buildInvestigation` fills with the same model-authored description, and which
`GET /actions` serializes verbatim (fixed in
[#197](https://github.com/Smana/runlore/pull/197)). The rule that came out of it: when a struct
crosses the egress boundary, **enumerate the serialized shape** — redact every field that appears
on the wire, not the fields you remember being free text.

---

## 3. Untrusted output stays inert in every renderer

Model output quotes cluster logs and alert text, so everything RunLore renders is transitively
attacker-influenceable. Each output surface neutralizes it for *its own* interpreter:

- **Slack mrkdwn** (`internal/notify/slack.go`, [#196](https://github.com/Smana/runlore/pull/196)):
  `escapeMrkdwn` replaces Slack's three mrkdwn control characters (`&`, `<`, `>`) with HTML
  entities before untrusted text is interpolated — so a hostile log line like
  `<https://evil.example|click here>` renders as literal text instead of a phishing link. The
  plain-text fallback (parsed as mrkdwn by notifications and block-less clients) is escaped too;
  the header block is `plain_text`, which Slack never parses.
- **Matrix HTML** (`internal/notify/matrix.go`): escape-first — `html.EscapeString` runs *before*
  the markup transforms, which only ever emit a fixed tag set (`<strong>`, `<code>`, `<a>`), so
  user content can never inject live markup.
- **GitHub and GitLab Markdown** (`internal/okf/images.go`): pull request and issue bodies, comments,
  entry files and appended notes go through `okf.DefuseMarkup`. An image becomes the text
  `[image: alt]`, and the `<` of an HTML tag or comment becomes `&lt;`, so the page loads and hides
  nothing. In code, a placeholder such as `<pod-name>` or `<none>` stays as it is, while a real HTML
  element is escaped there too. RunLore adds its own hidden markers after this step, so untrusted
  text cannot copy one.
- **Link previews**: every message asks the chat not to open the links it quotes. Slack applies it
  (`unfurl_links` and `unfurl_media` are off). On Matrix it is a request to the reader's client
  (`m.url_previews`, [MSC4095](https://github.com/matrix-org/matrix-spec-proposals/pull/4095)), and a
  client that does not know the field may still show previews, which its homeserver fetches. To be
  sure, turn URL previews off in the room's settings.
- **Model-client error surfacing** (`internal/model/{anthropic,openai,gemini}`,
  [#193](https://github.com/Smana/runlore/pull/193) /
  [#195](https://github.com/Smana/runlore/pull/195)): a non-2xx body from a model endpoint —
  which, for OpenAI-compatible backends, is an *operator-configurable* upstream — is read through
  a **4 KiB `LimitReader`**, and only the **structured** `error.type` / `error.message` fields are
  surfaced (never the raw bytes), with **control characters collapsed to spaces** and the message
  truncated at 300 chars. A hostile or broken upstream can't inject log lines, terminal escapes,
  or megabytes of noise through an error path.
- **Log-injection defense for headers** (`internal/httpx/redact.go`): upstream request-id headers
  are logged for correlation, but only after `SanitizeHeader` drops everything below `0x20` plus
  DEL (CR/LF/NUL/ANSI ESC) and caps the value at 200 chars — an upstream can't forge log structure
  through a header.

---

## 4. Network boundaries

- **`httpx.SecureClient` redirect guard** (`internal/httpx/client.go`): every outbound client to an
  operator- or externally-configurable endpoint (model, forge, notifiers, MCP, metrics/logs,
  embeddings, the `decision_model` decider — including the SSE variant `SecureStreamingClient`)
  installs `DenyInternalRedirect`, which:
  - refuses a redirect from a **public-origin** chain to a loopback / private / link-local /
    unspecified address — closing the redirect → `169.254.169.254` cloud-metadata SSRF path — and
    **fails closed** when the target doesn't resolve;
  - **strips credential headers** (`Authorization`, `X-Api-Key`, `X-Goog-Api-Key`) whenever a
    redirect changes host, so a provider key is never replayed to a different host (Go strips
    `Authorization` itself, but not custom headers);
  - caps the chain at 10 redirects. Chains that *originate* at a private address (an in-cluster
    backend behind a proxy) are allowed, so the guard never breaks in-cluster traffic.
- **Git clones** (`internal/gittransport`): every clone and fetch over HTTP (`what_changed`,
  `source_diff`, the knowledge base and the commons) goes through one client. It has the redirect
  guard above, and also refuses a redirect from `https` to `http`. A redirect within one host, such
  as a forge that adds `.git`, is followed. A download stops at 2 GiB, the list of branches and tags
  at 64 MiB, and the text of an error at 1,000 bytes. `git://`, which has neither encryption nor
  authentication, is refused.
- **Slack `response_url` host pinning** (`internal/server/server.go` `updateSlack`): the
  interaction payload's `response_url` is attacker-influenceable, so it is only followed when it is
  `https` on `slack.com`/`*.slack.com`, posted with a bounded `SecureClient` — no SSRF into
  internal services via a forged interaction.
- **Cleartext-key startup rejection** (`internal/config/config.go` `checkSecureKeyEndpoint`):
  config validation refuses to start when an API key would be sent over plain `http` to a
  **public** host — covering the model endpoint, a verify override (including one that *inherits*
  an insecure parent `base_url`), embeddings, every MCP server, `forge.gitlab`, and the
  `decision_model` decider. Loopback and in-cluster hosts are exempt; the check is pure (no DNS) so
  validation stays deterministic.

> [!NOTE]
> **Explicitly out of scope: dial-time DNS rebinding**
>
> The redirect guard resolves the redirect target when deciding; it does not re-check at dial time,
> and no client pins resolved IPs. Endpoints you put in the config are part of the **operator trust
> boundary** — RunLore defends against a *legitimate* endpoint redirecting somewhere hostile, not
> against an operator-configured hostname whose DNS is adversarial.

---

## 5. Server authentication

Every endpoint that can influence execution authenticates, and every check compares in constant
time (`internal/server/server.go`):

- **Control endpoints** (`GET /actions`, approve/reject, pause/resume): require `X-Approval-Token`,
  compared with `subtle.ConstantTimeCompare`. The check **fails closed** — an empty configured
  token denies everything, and config validation refuses to start `approve`/`auto` without one, so
  a running executing-rung server always has a token.
- **The alert webhook**: optional bearer token (constant-time), **mandatory once any model is
  configured** (the `serve` path fails closed — an unauthenticated webhook must not reach the LLM
  and bill the model) and enforced by `config.Validate` under `actions.mode=auto`; warning-only for
  the model-less log-only investigator.
- **Slack interactions**: the request signature is verified (HMAC-SHA256 over `v0:{ts}:{body}`)
  with a ±5-minute timestamp window against replay — and then the **user** is authorized
  separately: only Slack IDs in the approver allowlist may approve *or* reject (a signature-valid
  but unlisted user must not cancel a pending remediation either). An empty allowlist permits no
  one. Approval ids are `crypto/rand` (unguessable), as defense-in-depth behind the auth gates.

Every action attempt — approved, auto, denied, dry-run — lands in the hash-chained audit log, and an
action whose attempt cannot be recorded does not run; see [Security model → Tamper-evident audit log]({{< relref "security-model.md#tamper-evident-audit-log" >}}).

---

## 6. Threat model at a glance

| Attacker-controlled input | Reaches the model? | What stops it from doing damage |
| --- | --- | --- |
| **Alert text** (webhook payload) | Yes, redacted | Bearer-token webhook auth (mandatory once a model is configured; also required under `actions.mode=auto`); ingress redaction; injected "instructions" can only shape a *proposal*, which the action gate re-derives and re-validates |
| **Cluster logs / events / status** (pod logs, controller logs, kube events) | Yes, redacted | RBAC + app-layer namespace allowlist bound what's readable ([Security model → RBAC]({{< relref "security-model.md#least-privilege-rbac" >}})); redact-before-truncate at the tool-output chokepoint; mrkdwn/HTML escaping keeps quoted lines inert in chat |
| **Git diffs** (`what_changed`) | Yes, redacted | Same chokepoint; `kind: Secret` `data:`/`stringData:` values masked even inside diff markers |
| **MCP tool output** (operator-added servers) | Yes, redacted | Same single chokepoint (no per-tool wiring to forget); no cluster-mutating MCP tools exist; MCP endpoints get the SecureClient redirect guard and the cleartext-key startup check |
| **KB catalog entries** (poisoned recall) | Yes | Recall disabled under `auto`; recalled findings go through the adversarial verify pass; unconfirmable recalls get their confidence capped; entries enter the catalog via human-reviewed PRs |
| **The model's own output** | — | The core invariant (§1): closed op registry, server-derived safety metadata, namespace allow/deny, approval or fail-closed auto gates, exec-boundary re-validation; egress redaction; escaped rendering |
| **Slack interaction payloads** | No | HMAC signature + replay window; per-user approver allowlist for approve *and* reject; `response_url` pinned to `https` `*.slack.com`; unguessable approval ids |
| **Upstream provider responses** (error bodies, headers) | No | Bounded 4 KiB read, structured-fields-only surfacing, control-character collapse, truncation; sanitized request-id headers; redirect guard + credential-header strip |

---

## 7. What this architecture does not claim

Honesty is part of the design (see [Security model → Honest limitations]({{< relref "security-model.md#honest-limitations" >}})):

- **A prompt injection can still bias an answer.** The controls above bound *consequences* — no
  write without the gate, no secret past the redactor's coverage, no live markup in chat — but a
  poisoned log line can absolutely steer the model toward a wrong root cause. The human review of
  findings and KB PRs is the load-bearing quality gate.
- **Redaction is best-effort** (§2). The model provider sees redacted cluster data; if that is
  unacceptable, self-host the model.
- **The `decision_model` decider is a hosted-only fourth vendor.** Off by default; enabling it (the
  instant-recall reranker's `jev`/`shadow` backend, or the curator's dedup `jev` backend) sends
  alert titles, labels and runbook excerpts to a hosted third party (TypeSafe) with **no published
  retention window** — its policy commits to not training or fine-tuning on submitted input, but
  states retention only as "as long as reasonably necessary". **Zero data retention is offered but
  is enterprise-gated**: it must be arranged directly with the vendor, not set via a config flag.
  **There is no self-hosted option** — unlike the model provider above, the in-cluster keyless
  story does not extend to this decider.
- **Configured endpoints are trusted** (§4). The network guards defend against redirects and
  response content, not against a hostile operator-supplied hostname.
- **The audit chain can't detect a rewrite or a truncation** by someone who can write the file,
  without a copy kept outside the volume — see
  [Security model → Tamper-evident audit log]({{< relref "security-model.md#tamper-evident-audit-log" >}}).
