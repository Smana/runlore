# Design: evidence people can trust

- **Date:** 2026-12-27
- **Status:** Approved (grilled 2026-12-27), implemented in 0.23.0. The new score waits for its proof
- **Owner:** Smaine Kahlouch
- **Follows:** [Never lose an incident](2026-12-27-never-lose-an-incident-design.md) (spec C). Decision numbers continue from it.
- **Touches:** `internal/investigate`, `internal/providers`, `internal/whatchanged`, `internal/notify`, `internal/curator`, `internal/eval`, `internal/app`, `internal/config`

## Problem

Each case was read or reproduced on the code released as 0.22.0.

| Case | Result today |
|---|---|
| The same fault, with the same correct cause, is investigated twice | Confidence 0.7, then 0.55. A draft needs 0.75 |
| `workload_ownership` cannot read the owner's status, or the owner is not Ready | "in-sync/Ready", "no out-of-band edit found" |
| A controller carries `app.kubernetes.io/instance` on a Flux-only cluster | An Argo CD Application that does not exist is named as its owner |
| Several apps share one Git repository, and the last commit did not touch the failing one | The older commit's diff is shown under the newest commit's SHA. `revert_pr` can then target the wrong commit |
| A Flux object is suspended, or its latest generation is not applied | It looks healthy |
| The timeline has more than 60 rows | The newest rows are cut, often the crash itself |
| 48 Kyverno reports are the newest warnings of a namespace | A real failure can fall off the 50-row list |
| A pod is evicted or cannot be scheduled | `pod_status` gives no reason |
| An init container crashes | `pod_logs` cannot read it |
| The review call fails | The finding is posted with the model's own confidence. Only a missing "✓ verified" shows it |
| A cause is rejected and another is kept | The fix proposed for the rejected cause is still suggested |
| The model calls the deletion of backup files "reversible" | Shown as such in Slack and in the draft |
| Two `source_diff` calls run in the same turn | The process can crash (concurrent map writes) |
| Two tool calls each hold a Git mirror the other needs | Both hang, past the tool timeout |
| Argo CD: a commit is pushed but not synced | Shown as deployed at the time of the last deploy |

## Decisions

| # | Decision | Choice | Why |
|---|---|---|---|
| **Q55** | Who sets the confidence | **Fixed rules on facts.** The review answers yes/no questions, code computes the score | A free number varies from run to run and explains nothing |
| **Q56** | A tool does not have the full picture | **Say it, lower the score** only when the cause depends on it | A gap elsewhere should not cost a draft |
| **Q57** | "(reversible)" | **Decided by code**, and wording that can lose data gets a warning | A model's label once made a deletion look safe |
| **Q58** | Noisy events | **Grouped, failures first.** Nothing is hidden | Works for any noisy controller, not only Kyverno |
| **Q59** | The review call fails | **One more try, then "not reviewed"** in place of the percentage. No draft | The information is kept, and its weight is clear |
| **Q60** | Which tools | **All of them.** Shared, Kubernetes and Flux first, Argo CD and AWS in their own PRs | RunLore supports them, so its users rely on them |
| **Q61** | Proof of the new score | **17 recorded incidents, 5 runs each, run by the owner.** Until it passes, the new score is only logged | It decides which findings become drafts |
| **Q62** | Delivery | One PR per part, docs and website in the same PR. The owner decides on the merges | |

## Design

### 1. Gaps

A tool that could not read everything records a gap: what it tried to read, and why it could not.

- The loop records one by itself when a tool fails, times out, or has its output cut.
- A tool records one when it succeeds with a hole: access denied on one object, a list stopped at its limit, a source left out.
- "Nothing found" is not a gap.

The gaps are numbered and given to the review. The delivered finding lists them under "Data gaps", each as `not checked: <what> (<why>)`, before those the model wrote. Five are shown at most, those the cause depends on first, then "and N more". Repeats are merged. Gap text is untrusted: it is redacted and escaped like the rest.

### 2. The score

For each cause, the review answers these, and still gives its verdict:

| Question | Meaning |
|---|---|
| `failure_seen` | A tool result shows the failure itself |
| `link_seen` | A tool result shows how the cause leads to the failure, beyond timing |
| `ungrounded_evidence` | As today: the cited items that no tool result supports |
| `depends_on_gaps` | The numbers of the gaps that this cause rests on |

Code adds one fact by itself: whether the diff of the blamed change was read.

| Facts | Score |
|---|---|
| failure and link seen | 0.90 |
| link seen only | 0.60 |
| failure seen only | 0.50 |
| neither | 0.30 |
| the blamed change was never read | at most 0.50 |
| some cited evidence cannot be found | minus 0.10; at most 0.50 when it is half or more |
| the cause depends on a gap | minus 0.20 |

The result is never below 0.10. A missing answer counts as "no". A `reject` verdict still removes the cause.

With the default `curate.min_confidence` of 0.75, a draft needs the failure and the link, and no gap under the cause. One missing citation is tolerated.

`investigation.confidence` chooses what decides: `model` (today's behaviour, the default) or `rules`. The review answers the questions in both modes, and each investigation logs both scores with the facts behind them. In `rules` mode the finding shows those facts in one line, for example `failure seen, link seen, 4 of 5 citations found`.

Automatic actions (`actions.mode: auto`) always use the lower of the two scores. The new one can never make RunLore act where today's would not.

### 3. The review

- When the call fails or gives no usable verdict, it is tried once more. The second try counts in the investigation's cost and respects its spending limit.
- After a second failure the finding says "not reviewed" where the percentage was, in every notifier. It opens no draft, as today, and no automatic action runs on it.
- A cause that the review did not mention, while it judged others, is marked "not reviewed" too. It cannot lead the finding when a reviewed cause exists.
- Causes are sorted by score after the review.
- An action is dropped when it belongs only to rejected causes. The model names the cause of each action by its number. An action without a number is kept only when no cause was rejected.

### 4. Suggested fixes

- "(reversible)" is shown only for an action whose operation is in the `providers.Ops` registry and marked reversible there.
- Free text that mentions deleting, dropping, wiping, purging, truncating, pruning, formatting or forcing gets `⚠️ may lose data, check first`. The match is on whole words, in the suggestion and in any command it holds.
- Everything else has no label. The model is no longer asked.
- Drafts and Slack use the same function, and `lore validate-kb` warns about an entry that calls such a text reversible.

### 5. Kubernetes tools

- **Events** are grouped by reason, type and kind of object: one line with the count, the number of objects, the newest time, one example. Groups are ordered: failures of pods, nodes, volumes and scheduling, then other warnings, then policy reports (`PolicyViolation` and events from an admission or policy controller), then normal events. The limit applies to groups. `object` still lists events one by one.
- **`workload_ownership`** answers one of: drifted, no drift found, owner not Ready (with its reason), not assessed (with why). `app.kubernetes.io/instance` alone no longer names an Argo CD Application, unless that Application exists.
- **`pod_status`** adds why a pod was evicted or cannot be scheduled. A completed pod is not a failure.
- **`pod_logs`** reads init containers, first when the pod is not initialised. A refused read is a gap. A line over the limit is cut and the rest is still read.
- **The timeline** keeps the newest 60 rows and says how many older ones are left out. Rows show the date when the window is longer than a day.

### 6. Changes in Git

- A diff carries the commits and the time it really covers. `what_changed`, the links in the finding and `revert_pr` use those, never the revision that was asked for.
- When the deployed revision did not touch the app, the tool says so and names the last commit that did.
- Flux: suspended objects and generations not yet applied are shown. Events and the default source are looked up in the namespace where the object was found.
- The clone budget of `source_diff` is safe under concurrent calls.
- Waiting for a Git mirror respects the tool timeout. A tool that cannot get one in time records a gap.

### 7. Argo CD and AWS

- The deployed revision comes from `status.history`. A newer one that is not synced is shown as "pending, not deployed".
- Every Git source of an application is examined. Helm repositories are named as not examined.
- An application that is Synced and Healthy is not a failure because its last operation failed.
- The `argocd.argoproj.io/tracking-id` annotation names the owner before any label.
- AWS: node groups are found by their cluster tag, not by their name.

### 8. The proof

`lore eval --confidence-report` runs each recorded incident `-n` times and prints, for both scores: the lowest score of right findings, the highest of wrong ones, the spread per incident, and how many drafts each would open at `curate.min_confidence`. A finding is right when it passes the case's existing expectations.

`rules` becomes the default, in a separate PR, when over 17 incidents and 5 runs:

1. no wrong finding reaches 0.75;
2. at least as many right findings reach 0.75 as with today's score;
3. the median spread per incident is smaller than today's.

The recorded incidents hold few gaps, so the 0.20 for a gap is covered by unit tests, not by this proof.

## Left out

- Reaching the full history of very large repositories within the tool timeout. It becomes a named gap.
- The MCP client's lost sessions, log namespace confinement and secrets inside diffs: spec E.
- Choosing better playbooks at recall.

## Tests that must exist

Every row of the problem table becomes a regression test that fails on `9b5459a`, except the first, which the proof covers. The score table is tested row by row, with its combinations at the 0.75 limit.
