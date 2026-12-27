# Design — KB identity and recall: one entry per blamed resource and cause

- **Date:** 2026-12-26
- **Status:** Approved (grilled 2026-12-26), implemented in 0.21.0
- **Owner:** Smaine Kahlouch
- **Companion:** [KB backlog upkeep](2026-12-26-kb-backlog-upkeep-design.md) (spec B). Decision numbers run across both specs.
- **Touches:** `internal/samecause` (new), `internal/curator`, `internal/investigate/{recall.go,culprit.go,loop.go}`, `internal/okf`, `internal/catalog`, `internal/kbvalidate`, `internal/providers`, `internal/providers/cluster`, `internal/forge/{github,gitlab}`, `internal/config`

## Problem

RunLore keys a knowledge entry on the resource that alerted, not on what broke. Measured on `Smana/runlore-kb`:

| Fact | Value |
|---|---|
| Drafts since the 2026-11-08 tidy-up, and how many merged | 48, none |
| Drafts caused by a node rotation, and distinct resources they blame | 28, 6 |
| Affected resources (of 6 tried) that can recall the merged source-controller entry (#124) | 1 |
| Best duplicate score ever recorded on a draft, against `dup_score` | 1.97, against 5.0 |

There are two causes in the code:

- **Write side.** `DupFingerprint` hashes the blamed resource and the trigger, never the cause. One cause seen through several alerts becomes several PRs. A new cause on a known trigger is dropped, and counted as *confirming* the old entry (`curator.go`, the `FindFingerprint` branch).
- **Read side.** `entryAgrees` matches an alert against one `resource` and one `alert_resource`. The other resources the same fault hits cannot recall the entry.

## Decisions

| # | Decision | Choice | Why |
|---|---|---|---|
| **Q2** | What an entry represents | **One entry per blamed resource and cause**, listing every affected resource | The 28 node-rotation drafts become about 6. The blamed resource can be checked in the cluster, unlike an abstract failure pattern |
| **Q3** | Deciding "same cause" | **A model compares** the new cause with the records for the same resource | Text similarity found half of the true repeats. A fixed list of cause types is coarse, and would leak the nightly eval's categories into the prompt |
| **Q4** | Adding an affected resource to a merged entry | **One shared upkeep PR**, updated in place | A human still approves every change, with one PR to look at |
| **Q5** | Model unsure or unavailable | **Open a PR marked "possible duplicate of X"** | No knowledge is lost, and the reviewer decides |
| **Q6** | Answering from an entry for an affected resource | **Only if the blamed resource shows a fault now**; otherwise investigate fully | `tooling` can fail for another reason, and a wrong recalled cause is worse than a paid investigation |
| **Q7** | Bar for switching it on | **Replay of real drafts with no wrong merge** | The clusters run in sessions, so a live trial would see few cases |
| **Q17** | GitLab | **Filing part only** | GitLab has no backlog sweeps today. It gets the comparison, the marking and the single comment. The upkeep PR stays GitHub-only |

## Design

```mermaid
flowchart TD
    F["Finding that passed the quality bar"] --> K["Collect known records on the same resource:<br/>merged entries, open PRs"]
    K -->|none| N["Open a new PR"]
    K -->|some| C{"Model: same cause?"}
    C -->|"yes, at or above skip"| S["Known cause"]
    C -->|"unsure, or no answer"| D["Open a PR marked possible duplicate"]
    C -->|no| N
    S -->|merged entry| U["Confirm the entry;<br/>new resource goes to the upkeep PR"]
    S -->|open PR| P["Add the resource to that PR;<br/>update its one comment"]
```

### 1. Entry format

A new optional frontmatter list, `affected_resources`, holds `namespace/name` refs. `resource` (what broke) and `alert_resource` (what alerted first) keep their meaning. Entries without the list behave as they do today.

### 2. Which records are compared

A record is a candidate when it shares an object with the finding, in either role: the blamed resource, the alerting resource, or an affected resource. The alerting side counts because the model sometimes blames a different depth of the same fault: #222 and #223 share one alert.

- Merged entries come from the loaded catalog. Retired, draft and commons entries are never candidates.
- Open PRs carry a hidden `runlore-identity` marker holding the resource, the alerting resource and the cause. PRs opened before this change have no marker, so only an equal fingerprint makes them candidates, with their title as the cause.
- At most 8 candidates go to the model: merged entries first, then the newest open PRs. Rejected PRs are compared in a second call, only when the first finds no known cause.

### 3. The comparison (`internal/samecause`)

- **One call.** The model gets the finding, the candidates and one tool, and answers with a candidate id (or none) and a confidence from 0 to 1.
- **No forced tool call.** Claude Opus and Sonnet 5.6 reject forced tool use, and #391 reports trouble on `glm-4.6`. The comparer offers the tool, asks for it in the prompt, and also accepts the same JSON as plain text.
- **Untrusted input.** Causes and titles are model or alert text. They are wrapped by `internal/untrusted`, and an id that was not offered is an error.
- **Which model.** `model.verify` when set, else the main model: the same choice as the recall reranker. With `dedup_backend: jev`, the decision model answers the same question.

### 4. Bands

| Confidence | Result |
|---|---|
| at or above `forge.dedup_skip_above` | same cause: no new PR |
| between the two, or no usable answer | new PR marked as a possible duplicate |
| below `forge.dedup_annotate_above`, or "none" | new PR |

When the finding would open a *second* marked PR with the same fingerprint, RunLore comments on the first instead, naming the new cause. An outage therefore costs one extra PR per incident, not one per firing.

**Trust:** only a "same cause" result confirms an entry. A matching fingerprint alone no longer does.

**Fingerprints keep their meaning.** A fingerprint names the incident (resource and trigger) and joins the outcome ledger. Two entries may share one when the same trigger has two causes.

### 5. The upkeep PR (GitHub)

- One branch, `runlore/kb-upkeep`, and one PR labelled `runlore` and `runlore-upkeep`. The label is protected like the retire and revalidate proposals: no pass closes it.
- Each addition merges `main` into the branch, then commits one frontmatter line. It also rebuilds `index.md` and `log.md` (Q15, spec B).
- The PR body lists each addition with a hidden marker. **To refuse one, delete its line from the entry on the branch:** the marker stays, so RunLore does not add it again while the PR is open. Closing the PR refuses all of them for 90 days.
- The KB's low-risk merge rule does not cover this PR, so it always needs a maintainer.

### 6. Recall for an affected resource

When an alert matches an entry only through `alert_resource` or `affected_resources`, RunLore first looks at the blamed resource:

- It reads Warning events and unhealthy pods for that object in the last 60 minutes. Any hit counts as a sign of the fault, and goes to the existing verify pass as evidence.
- With no sign, an error, or a blamed resource outside Kubernetes, it runs the full investigation, with the entry as an unverified lead.

This depends on `kube_events` being complete. Today it reads only the first page and ignores the event series time, so that fix ships first.

### 7. Rollout

`forge.dedup_backend` gains the value `model`. The default stays `bm25` until the replay passes, then becomes `model` when a model is configured. `dup_score` is then unused, and setting it logs a warning. An explicit `bm25` keeps today's behaviour.

**Replay set.** The live drafts give 124 pairs that share a blamed resource, across 17 resources. 100 of those pairs come from source-controller and external-secrets-webhook, so the set must not be a plain dump:

- at most 10 "same" pairs per resource;
- every available "different" pair on one resource (the four agent-factory drafts, for example), plus pairs across resources that share an alert;
- ambiguous pairs are labelled by the owner.

The bar is **zero wrong merges**. With about 30 "different" pairs, zero errors still allows a true error rate of up to about 10% (95% confidence), which is why skipped PRs stay visible as an updated comment or an upkeep line.

## Not included

- Grouping several blamed resources under one failure pattern. Such playbooks stay hand-written.
- A shared upkeep merge request on GitLab. New affected resources are logged there.
- Matching two names for one object, such as the HelmRelease `cert-manager` and the Deployment `cert-manager-webhook`. They are compared only when they share an alert.

## Acceptance

1. Replaying the node-rotation drafts opens one PR per blamed resource and cause.
2. Two different causes on one trigger give two entries, and neither confirms the other.
3. An alert on a listed resource recalls the entry when the blamed resource shows a fault, and investigates fully when it does not.
4. With the model unavailable, no finding is dropped.
5. An existing catalog loads, validates and recalls as before.
