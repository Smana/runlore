# OKF entry format — what RunLore actually parses

RunLore's catalog loader reads every `*.md` file in the KB repo (recursively),
splits YAML frontmatter from the markdown body, and indexes the result for
recall during investigations. This file is the contract: what the loader
parses, what the merge gate enforces, and what recall rewards.

## Parsed frontmatter fields

The loader parses exactly these fields (anything else is tolerated and
ignored — OKF consumers must accept unknown keys):

<!-- parsed-fields:start -->
`type` · `title` · `description` · `resource` · `alert_resource` ·
`affected_resources` · `environments` · `clusters` · `tags` · `timestamp` ·
`fingerprint` · `status` · `last_validated`
<!-- parsed-fields:end -->

| Field | Required | Why it matters |
|---|---|---|
| `type` | yes (gate) | `Incident`, `Playbook`, or `Concept` (capitalized). Decides the write directory and body requirements. |
| `title` | yes (gate) | Single line, ≤120 bytes (the gate measures bytes, so accented or emoji titles hit the limit sooner than the character count suggests). It *is* stored as a separate `title` field, but no query ever targets that field — all retrieval runs against the single corpus (title + description + resource + affected resources + tags + body) backing both BM25 and the embedding. So title text carries full recall weight through that corpus and gets no boost of its own. Make it the scoped symptom ("KubeContainerOOMKilled for oom-app"), never a vague theme ("OOM issues"). |
| `description` | yes (gate) | One or two sentences carrying the words an alert or a query would contain — prime recall signal. |
| `resource` | Incident: yes (gate) | `namespace/name` of the affected workload, no whitespace. Drives recall's structural workload filter. The gate checks only that it is present (Incident) and whitespace-free — the `namespace/name` shape is what recall *matching* needs, not what the gate enforces. Think hard before omitting it: a resource-less ("scopeless") entry can only be recalled by an incident that itself carries no workload at all, so any namespaced Kubernetes alert will never match it. It stays findable via `kb_search` inside an investigation. |
| `alert_resource` | no | Set when the alert fired on a different resource than the fault (symptom pod vs faulty config). An additional way for recall to match, never a replacement. An alert matching only this way is answered from the entry only if `resource` shows a fault at that moment (a Warning event or unhealthy pod), else it is investigated. |
| `affected_resources` | no | List of further `namespace/name` resources the same cause affects, besides `resource` and `alert_resource`. Indexed for search, and recall matches them exactly; such a match is answered from the entry only if `resource` shows a fault at that moment, so name a `resource` that is a real `namespace/name` workload. |
| `environments` | no | YAML list of environment names this entry applies to (e.g. `[production]`). Matched exact and case-sensitive against the cluster registry's `environment` field. Omit or leave empty to apply to all environments. Must be a list, not a scalar; empty elements fail the merge gate and surrounding whitespace warns. |
| `clusters` | no | YAML list of cluster names this entry applies to (e.g. `[prod-eu-west]`). Matched exact and case-sensitive against the cluster registry's `name` field. Omit or leave empty to apply to all clusters. Must be a list, not a scalar; empty elements fail the merge gate and surrounding whitespace warns. |
| `tags` | no (warned if empty) | Include the workload kind and namespace at minimum; reuse the platform's tag vocabulary. Lexical + vector signal, not a hard filter. |
| `timestamp` | no | RFC3339 or `YYYY-MM-DD`. Fallback freshness date when `last_validated` is absent. |
| `fingerprint` | no | Opaque dedup identity on agent-drafted entries. Omit on hand-written entries. |
| `status` | no | `active` (or absent) / `retired` / `draft`. `retired` and `draft` cannot fire recall — excluded from both instant recall and the near-miss lead. They stay *searchable* though: an in-investigation `kb_search` still returns them and does **not** print the status, so a retired entry reads there exactly like an active one. (Only the MCP `kb_search`/`kb_get` tools expose `status`.) That is the real reason to fix a wrong entry rather than leave it retired-and-lying. Anything other than those two counts as active. Retire — don't delete — entries that no longer apply. |
| `last_validated` | no | Date a human last confirmed the entry works. Older than the deployment's `catalog.instant_recall.stale_after` ⇒ confidence down-weighted (×0.75), never rejected. Set it to today whenever you author or revalidate. |

Agent-drafted entries may also carry extension fields such as `confidence` or
`provenance`. They are legal OKF (unknown keys are ignored) but the loader
does not parse them — never rely on them for recall. Two more are written by
RunLore and are not yours to author: `origin` (`runlore` on an agent draft) and
`resolution` (`fix_pr`, `merge_sha`, `verdict: resolved`, `verified_at`), the
outcome of the fix a machine verified, written into the entry once the fix is
verified under `factory.curation.defer`. Leave both alone when you edit.

## Files & directories

- Write entries under the type directory: `incidents/`, `playbooks/`,
  `concepts/` (a write-side convention matching RunLore's own PRs — the
  loader itself reads every directory).
- Filename: `<kebab-title-slug>-<short-suffix>.md`. RunLore uses the first 8
  fingerprint chars as suffix (a timestamp when a draft has no fingerprint);
  for hand-written entries any short stable suffix works (e.g. the date
  `20260721`). The suffix keeps two entries sharing a title from colliding.
- Reserved names the loader SKIPS: `index.md`, `log.md` (exact, lowercase),
  `readme.md` in any letter case, dotfiles, and hidden directories. Never put
  knowledge in those files.

## Body requirements (merge gate)

- Body must be non-empty for every type.
- **Incident** bodies must contain `## Symptom`, `## Cause`, and
  `## Resolution` sections; `## Investigate` (how to confirm this entry
  applies) is strongly recommended.
- Recall indexes ONE text corpus per entry: title + description + resource +
  affected resources + tags + body. Everything you want the entry found by must appear in one of
  those.

## Example

```markdown
---
type: Incident
title: KubeContainerOOMKilled for oom-app
description: Container 'hog' is OOMKilled because its memory limit (100Mi) is below actual usage.
resource: shop-prod/oom-app
tags: [deployment, shop-prod, oomkilled, memory]
timestamp: "2026-07-03T09:14:00Z"
status: active
last_validated: "2026-07-21"
---

## Symptom
`KubeContainerOOMKilled` fires for pod oom-app-*; container restarts with reason OOMKilled.

## Cause
Memory limit 100Mi is below the working set (~180Mi) after the v2 image bump.

## Investigate
`kubectl -n shop-prod describe pod -l app=oom-app` → last state OOMKilled;
compare `container_memory_working_set_bytes` against the limit.

## Resolution
Raise the limit to 256Mi in the HelmRelease values (gitops repo:
`apps/shop/oom-app/values.yaml`), reconcile, confirm restarts stop.
```
