# Design: safety boundaries that hold

- **Date:** 2026-12-27
- **Status:** Approved (grilled 2026-12-27), implemented (#690 to #696)
- **Owner:** Smaine Kahlouch
- **Follows:** [Evidence people can trust](2026-12-27-trusted-evidence-design.md) (spec D). Decision numbers continue from it.
- **Touches:** `internal/redact`, `internal/whatchanged`, `internal/logs`, `internal/investigate`, `internal/forge`, `internal/audit`, `internal/action`, `internal/executor/revertpr`, `internal/server`, `internal/notify`, `internal/app`, `internal/config`, `cmd/lore`

## Problem

The masking cases were run on the code released as 0.23.0. The others were reproduced on `efe5eee2` and read again on 0.23.0.

| Case | Result today |
|---|---|
| A Git change to a Secret with `data:` before `kind:`, in a `List`, in JSON, with `kind: Secret # comment`, or whose hunk does not show `kind:` | The value reaches the model |
| `redis://:pw@host`, `password: "two words"`, `--password pw`, `{\"password\":\"pw\"}` | The password reaches the model |
| A cloud audit log names a person by email address | The address is published in the knowledge base |
| `pod_log_namespaces` is set, and the model writes the namespace in a raw query, or uses `logs_error_summary` | Logs of any namespace are returned |
| A GitOps object has `repoURL: http://github.com/…` | The forge token is sent unencrypted |
| An action waits for approval in Slack | The card shows the model's words. The operation and its target are not shown |
| Someone who may not approve clicks a button | The card and its buttons are replaced for everyone |
| Slack closes the connection during a revert | The revert stops halfway, and that commit can never be reverted again |
| Flux follows `production`, the default branch is `main` | A pull request against `main` is prepared from `production`'s files |
| More than 300 files changed since the reverted commit | A later edit to the same file can be undone silently |
| A reverted script was executable | It loses its executable bit |
| Two replicas share a volume, and the leader changes | The new leader overwrites the action log. The next start fails |
| The action log cannot be written | The action runs, and nothing says that it was not recorded |
| A crash cuts the last line of the action log | RunLore refuses to start, so nothing is investigated |
| Two replicas: one client sends a wrong token | Alertmanager's correct token is refused through the other replica |

## Decisions

| # | Decision | Choice | Why |
|---|---|---|---|
| **Q63** | A changed file holds a Kubernetes Secret | **Key names, never values**, decided from the whole file. Withheld when it looks like a Secret and cannot be parsed | The model can still link a changed Secret to an outage |
| **Q64** | Email addresses | **Hidden in everything sent to Git.** Slack and the model keep them | A team needs to know whom to ask. A public knowledge base does not |
| **Q65** | Limit on the log database | **Its own optional list, enforced by code.** Unset means no limit, and the misleading refusal goes away | Today's limit is easy to bypass, and investigations need logs across namespaces |
| **Q66** | Approvals and reverts | **Fix every known fault**, after the leaks | The docs offer the feature, so someone may rely on it |
| **Q67** | The action log is damaged or cannot be written | **Investigate, but refuse every action**, and say so in Slack. A line cut by a crash is repaired | No action without a record, and no alert missed |
| **Q68** | Delivery | One PR per part, docs in the same PR, merged once reviewed and green. The owner decides on the release | |

## Design

### 1. Secrets in Git changes

The decision is made where the diff is computed, from the full content of the file before and after the change.

- Each document of the file is parsed. In a `Secret`, a `List` that holds one, or their JSON form, every value under `data` and `stringData` is replaced before the diff is computed. A value that changed reads `[REDACTED, changed]` on its new side, so the diff shows which key changed. Annotations of a Secret that hold a copy of it, such as `last-applied-configuration`, are replaced as a whole.
- Other documents of the same file are diffed as today.
- A file that names `kind: Secret` and cannot be parsed, a Helm template for example, is reported as `content withheld: looks like a Secret and cannot be parsed`.
- The replaced values, encoded and decoded, are also removed from the rest of the same tool result, as today.
- `what_changed` and `source_diff` share this code.

`redact.Secrets` keeps protecting the text that is not a Git change. It learns the layouts of the problem table. A mask on ordinary text is a fault too: every new rule comes with sentences that must stay untouched.

### 2. Email addresses

- One function replaces a person's address with `[email]`. It leaves alone `git@host:…`, service accounts (`…gserviceaccount.com`), image digests, package versions and systemd units.
- It runs in the forge clients, on every title, body, comment and entry text that RunLore writes. Nothing can reach Git around it.
- When RunLore edits an existing entry, only the text it adds is changed.
- A revert restores files byte for byte, so their content is never touched. The revert's description is.

### 3. The log database

`investigation.log_namespaces` is optional. When it is set, every search is limited to these namespaces plus the incident's own, in all log tools.

| Database | How the limit is enforced |
|---|---|
| VictoriaLogs | `extra_filters` on every request. The database applies it to sub-queries too |
| Elasticsearch, OpenSearch | a `filter` clause around the query |
| Loki | a namespace matcher added to every stream selector of the query. A query that cannot be read with certainty is refused |

- The limit lives in the clients, not in the tools, so a new tool cannot forget it.
- When the list is not set, nothing is limited, and `query_logs` no longer refuses a namespace. `pod_log_namespaces` keeps limiting `pod_logs` alone.
- The Elasticsearch and Loki field for the namespace is the configured one. A list with no known namespace field is refused at start.

### 4. The forge token

The token is sent only over HTTPS, unless the operator's own forge URL is `http`. An `http` repository on the forge's host is cloned without a token.

### 5. Approvals

- Every notifier shows a line built by RunLore for each action: `suspend Kustomization payments/ledger-db`, or `revert_pr org/gitops@abcdef1` with a link to the commit. The model's description follows, marked as its words.
- Only an action with an operation gets buttons.
- RunLore answers Slack at once, then runs the action on its own time limit. A shutdown waits for a running action within the drain time.
- A refused click is answered to that person alone. The card stays as it is.
- After an approval or a rejection, the card keeps its content. Only the buttons of that action are replaced by the result.
- An action that failed can be approved again until it expires. The reason is posted in the channel, redacted and escaped.
- Rejections and refused clicks are recorded in the action log, with who did them.

### 6. Reverts

- The checks run before the button is offered: a merge commit, a protected path, too many files, a later edit, or a commit that is not on the default branch turns the action into a suggestion that says why. They run again at approval.
- The commit must be an ancestor of the default branch.
- "No later edit" compares each touched file at the head of the branch with the same file at the reverted commit. It no longer depends on a list that the forge may cut.
- The parent's file is restored with its mode. A symbolic link stays one.
- A branch left by an attempt that failed is reused when it holds exactly the expected revert, and refused otherwise. Nothing is deleted.
- The repository's host is part of the check against `allowed_repos`.
- `private_key_ref` alone no longer passes validation for `revert_pr`, because nothing reads it. RunLore refuses to start when `revert_pr` is enabled and its forge cannot be built.

### 7. The action log

- An `attempting` record is written before an action runs. If it cannot be written, the action is refused.
- A failed write is undone: the file is cut back to its last complete record. If that fails too, actions stop.
- A last line without its end is moved next to the log, and a record says so. RunLore then works as usual.
- When the log looks edited, RunLore investigates, refuses every action, and posts one line in Slack at start. `runlore_audit_healthy` says the same.
- Only the leader opens the log for writing. It verifies the log again each time it becomes leader, and always appends.
- `lore audit archive --path <file>` puts a damaged log aside and starts a new one. The first record of the new log names the old file and its hash. RunLore accepts actions again after its next start.
- The docs say what the chain cannot detect: someone who can write the file can recompute it. A copy outside the volume is the remedy.

### 8. Several replicas

- A failed login counts against the client that sent it, not against the replica that passed it on. The address given by a replica is trusted only when the request proves that it comes from one; otherwise the direct address counts.
- A request that reaches a replica which has just lost the lead gets `503` with `Retry-After`, which Alertmanager retries. It does not retry today's `421`.

## Left out

- Signing the action log with a key kept outside the volume.
- Cleaning addresses from Git history that is already published.
- `actions.mode: auto`, which stays experimental and frozen. It gets the action log's rules, since it shares the code.
- Model compatibility (forced tool choice, empty turns) and configuration typos: spec F.

## Tests that must exist

Every row of the problem table becomes a regression test that fails on `cd4a8e6`. Each masking rule has a test on text that must not change.
