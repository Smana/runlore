# Design — KB backlog upkeep: fewer PRs, no lost knowledge

- **Date:** 2026-12-26
- **Status:** Approved (grilled 2026-12-26), implemented in 0.21.0
- **Owner:** Smaine Kahlouch
- **Companion:** [KB identity and recall](2026-12-26-kb-identity-and-recall-design.md) (spec A). Decision numbers run across both specs.
- **Issue:** [#642](https://github.com/Smana/runlore/issues/642)
- **Touches:** `internal/curate`, `internal/curator`, `internal/okf`, `internal/forge/{github,gitlab}`, `internal/outcome`, `internal/investigate/recurrence.go`, `internal/app`, `internal/config`

## Problem

| Problem | Evidence on `Smana/runlore-kb` |
|---|---|
| RunLore reads its own closes as a human "no" | #190 was closed as stale by RunLore; #239 was then closed as "a human already rejected this" |
| Merging one entry PR conflicts the others | 26 of 27 in a simulated merge, all on `index.md` and `log.md` |
| Repeats are paid for and noisy | 83 "saw this again" comments, each after a full investigation; 17 on #223 in about 27 hours |
| Any close rejects a cause forever | The labels that say otherwise were never used on a closed PR |
| Closed gap issues come back | #642 |

## Decisions

| # | Decision | Choice | Why |
|---|---|---|---|
| **Q8** | The 27 open PRs | **One clean-up, done with the owner** | A regroup command would be code for a rare need |
| **Q9, Q15** | `index.md` and `log.md` | **Entry PRs contain only the entry.** Both files are rebuilt in the shared upkeep PR | The KB ruleset blocks direct pushes to `main`. A key that bypasses the merge gate is not worth it for two files RunLore never reads |
| **Q10** | What RunLore may close | **Only stale PRs**, marked as its own closes | Duplicates and rejected causes are caught before a PR opens |
| **Q11** | What a human close means | **No new PR for that cause for 90 days**, or forever with `not-kb-worthy`. `needs-work` allows a better draft at once | In a sample of 70 closes, about half were noise and the rest were duplicates, tidy-ups or bad drafts |
| **Q12** | Repeats with the same cause | **Double the quiet time**: 30 min, 1 h, 2 h, up to 12 h, with one updated comment per PR and a short Slack line | #223 would have cost about 6 investigations instead of 17 |
| **Q13** | Incidents that heal themselves | **Slack only the first time**; a PR if the same cause returns within 30 days | Keeps recurring weaknesses, drops one-off noise |
| **Q14** | RunLore's memory | **Backed up by the platform**, not by RunLore | Only clusters that are rebuilt need it |
| **Q16** | Critical alerts | **Keep the fixed cooldown**, no back-off | A new cause behind a critical alert must be seen quickly |
| **Q17** | GitLab | **Entry-only merge requests, rejections and the single comment.** Sweeps stay GitHub-only | GitLab has no sweeps today |

## Design

### 1. RunLore's own closes

RunLore adds the label `runlore-auto-closed` before it closes a PR. If the label cannot be added, it does not close. A close with that label is never a rejection. When someone reopens such a PR, the next sweep removes the label, so a later human close counts.

GitHub's listing does not say who closed a PR, so the 29 closes RunLore already made are labelled once, by hand, during the clean-up.

### 2. Entry-only PRs and generated files

- `OpenPR`, on both forges, and `RebuildEntryPR` write the entry file and nothing else.
- `index.md` and `log.md` each get a generated block between two marker lines. RunLore replaces only that block, so hand-written text around it is safe. A file without markers is left alone.
- The block is rebuilt from the loaded entries whenever the upkeep PR changes. `lore kb index <dir>` does the same by hand.
- Between two upkeep merges the files lag behind. That is accepted.

### 3. Closing and rejecting

- With `dedup_backend: model` or `jev`, the `Suppress` and `Dedup` passes no longer run. With `bm25` they stay, because nothing else stops duplicates there.
- `Lifecycle` still closes PRs untouched for `curate.stale_after`.
- Closed, unmerged PRs become a third source of candidates for the comparison in spec A. A confident match means no PR: the finding goes to Slack only. An unsure match opens a PR marked as a possible duplicate of the closed one.
- `curate.rejection_window` (default `2160h`, 90 days) bounds a plain close. Merged entries are compared first, so a close as "duplicate" never blocks anything.
- PRs closed before this change carry no identity marker and stop blocking anything. Old noise can come back once.

### 4. One comment per PR

Repeats update a single comment: how many times, first and last seen, which resources, and the latest cause. RunLore edits only comments written by a bot that carry its marker. Editing a comment also refreshes the PR's last-updated date on GitHub, so a PR that keeps recurring never looks stale.

### 5. Back-off

- The ledger records a `repeat` when the comparison says "same cause". The next `open` for that trigger raises its streak by one, and any other open resets it to zero. A gap of more than 24 hours also resets it.
- The quiet time is `recurrence_cooldown × 2^streak`, capped by `investigation.recurrence_cooldown_max` (default `12h`).
- Critical alerts always use the plain cooldown. A 👎 still ends the quiet time at once.
- Slack gets one "still happening" line per quiet period.

### 6. Self-healed incidents

An incident counts as self-healed when the top cause is marked `transient`, or when its alert resolved before the investigation ended. The first time, RunLore records the cause in the ledger as `unfiled` and opens no PR. Before a self-healed incident would be filed, it is compared with the unfiled causes of the last 30 days on the same resource. A match opens the PR, and so does an unsure answer. Without a ledger there is no memory, so RunLore files at once, as today.

### 7. Knowledge-gap issues (#642)

- An incident that ended with a `no_action` verdict does not count as unresolved.
- After a human closes a gap issue, only later occurrences count.
- A pattern with an open KB PR or a merged entry for the same resource opens no gap issue.

### 8. Memory across clusters

The ledger is `/var/lib/runlore/catalog/outcomes.jsonl` on the cluster's volume. The change belongs to `cloud-native-ref` and gets its own plan there:

- copy the file to the bucket on a schedule and at the end of a session;
- restore it before RunLore starts, only when no file exists yet;
- keep one object per cluster, since two clusters must not overwrite each other.

The chart offers `extraVolumes` but no init containers, so the restore needs a Flux post-renderer or a Job that runs before the HelmRelease. That a rebuilt cluster starts empty is inferred from the configuration, and the plan must confirm it first.

## Clean-up of the open PRs (Q8)

Done with the owner, not by code. Until section 3 ships, PRs are closed with `needs-work`, so they do not become permanent rejections.

| Blamed resource | Open PRs | Result |
|---|---|---|
| `flux-system/source-controller` | 201, 202, 207, 208, 209, 210, 211 | Affected resources added to the merged entry from #124 |
| `security/cert-manager-webhook` | 204, 235 | One new entry |
| `security/kyverno-admission-controller` | 229, 230 | One new entry |
| `security/external-secrets-webhook` | 199 | One new entry |
| Others | 185, 220, 221, 222, 223, 225, 226, 228, 233, 234, 236, 237, 238, 242, 243 | Reviewed one by one |

## Not included

- Running `lore curate` outside the cluster. With only stale closes left, the in-server sweep is enough, and its 6-hour first delay is deliberate.
- A stale sweep or queue for GitLab.

## Acceptance

1. A PR RunLore closed as stale never blocks a later draft.
2. Merging one entry PR leaves the others mergeable.
3. Ten repeats of one cause leave one comment on the PR.
4. A non-critical alert that keeps firing with the same cause is investigated about 6 times in 27 hours, and a critical one at every cooldown.
5. The three acceptance checks of #642 pass.
