# Safety Boundaries Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** No secret reaches the model, no address reaches Git, a configured limit cannot be bypassed, and no action runs unseen or unrecorded.

**Architecture:** Each protection moves to the one place that everything passes through: the diff computation for Secrets, the forge clients for addresses, the log clients for namespaces, the audited executor for the action log. Tools, prompts and notifiers no longer carry their own copy of a rule.

**Tech Stack:** Go 1.26, go-git, `gopkg.in/yaml.v3`, `log/slog`, OpenTelemetry metrics, `httptest`.

**Spec:** [`docs/superpowers/specs/2026-12-27-safety-boundaries-design.md`](../specs/2026-12-27-safety-boundaries-design.md)

## Global Constraints

- One task is one branch and one PR. Agents never push, open PRs or merge: they commit locally and report.
- When in doubt, fail closed: withhold the content, refuse the query, refuse the action. Never stop an investigation for it.
- A config that loads today must still load and behave the same, except `revert_pr` with `private_key_ref` alone, which never worked.
- A mask on ordinary text is a bug. Every new masking rule has a table of texts that must come out unchanged.
- No real credential in a test. Use obvious fakes that the repository's secret scanner accepts.
- Tests check behaviour through the public tool, handler or command, not through mocks of the unit under test. No test sleeps longer than 500 ms. `go test -race` passes on every package a task touches.
- Each task updates the pages of `website/content/docs` that describe what it changes. Task E6 alone edits `operations/upgrade-uninstall.md`.
- TDD: write the failing test first and see it fail. Wrap errors with `%w`. Exported symbols carry doc comments. New files start with `// SPDX-License-Identifier: Apache-2.0`.
- Quality gate before every commit: `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`. If `hack/lint.sh` picks up golangci-lint v1 on this machine, run `PATH=/usr/bin:$PATH hack/lint.sh`. Two gosec G602 findings in `internal/httpx/client.go:54-55` predate this work.
- Never run a command with `HOME=...` or `env -i`. Go commands need an empty `GOROOT=` in front. Never co-author commits, and add no session or tool trailer. Commit messages are in English.

## Order

| Wave | Tasks | Needs |
|---|---|---|
| 1 | E1 Secrets, E2 addresses, E3 log database, E4 action log, E7 replicas | nothing |
| 2 | E5 approvals, E6 reverts | E4; E6 also needs E2 |

File ownership in wave 1: `internal/redact/redact.go` and `internal/whatchanged/` belong to E1. `internal/redact/email.go` and the forge clients belong to E2, except `revert.go`, which E6 changes. `internal/audit/`, `internal/action/` and `internal/app/action.go` belong to E4. `internal/server/authguard.go` and `forward.go` belong to E7. In wave 2, `internal/server/server.go`, `internal/notify/` and `internal/app/investigate.go` belong to E5; `internal/executor/revertpr/` and `internal/forge/*/revert.go` belong to E6.

---

### Task E1: Secrets never reach the model

**Files:**
- Create: `internal/redact/manifest.go`, `internal/redact/manifest_test.go`
- Modify: `internal/redact/redact.go`, `internal/redact/redact_test.go`, `internal/whatchanged/differ.go` (diff loop, `auth`), `internal/whatchanged/source.go`, `internal/investigate/whatchanged_tool.go`, `security-model.md`

**Interfaces:**
- Produces:

```go
// Manifest masks the values of every Kubernetes Secret in one file, before and after a
// change. held is false when neither side holds a Secret, and the inputs come back as they
// are. An error means that the file looks like it holds a Secret and cannot be parsed: the
// caller must withhold its content. learned are the values that were masked, encoded and
// decoded, for the caller to remove from the text around the diff.
func Manifest(before, after []byte) (maskedBefore, maskedAfter []byte, learned []string, held bool, err error)
```

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestDiffHidesSecret` (table, real go-git repositories, through `what_changed`) | `data` before `kind`; a hunk ten lines below `kind`; a `List`; JSON; `kind: Secret # x`; `stringData` with a block scalar; a Secret added; one deleted; a rename | the value never appears, plain or in base64; the key and the object's name do |
| `TestDiffSaysWhichKeyChanged` | two keys, one changed | only that key has a changed line |
| `TestDiffKeepsNeighbours` | a Deployment and a Secret in one file, both changed | the Deployment's change is complete |
| `TestDiffWithholdsUnparsable` | a Helm template with `kind: Secret` | "content withheld", and the path |
| `TestDiffSecretCopyInAnnotation` | `last-applied-configuration` holds the Secret | masked |
| `TestDiffScrubsLearned` | the Secret's value is also in a ConfigMap of the same change | masked there too |
| `TestSourceDiffHidesSecret` | same file through `source_diff` | same result |
| `TestSecretsLayouts` (table) | each text layout of the spec's problem table | masked |
| `TestSecretsLeavesText` (table) | "the password was rotated", `--password-file /etc/x`, `kind: SecretStore`, `kind: ExternalSecret`, `redis://host:6379`, a Go stack trace, a git SHA | unchanged |
| `TestTokenNeedsHTTPS` | `http://` on the forge's host; the same with an `http` forge URL | no credential; credential |

- [ ] **Step 2: Run them and see them fail** — `GOROOT= go test ./internal/redact ./internal/whatchanged ./internal/investigate -run 'Diff|Secrets|Token'`
- [ ] **Step 3: Implement.** Work on `yaml.Node`, so that comments and order survive. A document without a Secret keeps its exact bytes. Aliases and merge keys that lead to a Secret's value count as part of it. Bound the work: a file over 1 MiB that names `kind: Secret` is withheld.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(redact): decide what is a Secret from the whole file`

---

### Task E2: No address in Git

**Files:**
- Create: `internal/redact/email.go`, `internal/redact/email_test.go`
- Modify: `internal/forge/github/` and `internal/forge/gitlab/` (every write except `revert.go`), their tests, `security-model.md`

**Interfaces:**
- Produces:

```go
// Emails replaces the email addresses of people with "[email]". Addresses that name a
// machine are kept: git@host, service accounts, digests, versions, systemd units.
func Emails(s string) string
```

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestEmails` (table) | `jane.doe@example.com`; the same in an ARN, in `<…>`, after `mailto:`, in upper case, before a full stop, twice in a line | `[email]`, the text around it unchanged |
| `TestEmailsKept` (table) | `git@github.com:org/repo`, `ssh://git@host/x`, `x@p.iam.gserviceaccount.com`, `image@sha256:…`, `pkg@1.2.3`, `getty@tty1.service`, `@runlore`, `user@host` | unchanged |
| `TestForgeWritesHideEmails` (table, both forges, fake server) | every exported write method, with an address in each text it takes | no request body, decoded, holds the address |
| `TestEntryEditKeepsExistingText` | an entry that already holds an address, RunLore adds a line with another | the first stays, the second is hidden |
| `TestForgeWritesComplete` | reflection over the clients' exported methods | a new write method that is not in the table above fails the test |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement** at the narrowest point through which every request body passes, before encoding. Markers that RunLore reads back must survive.
- [ ] **Step 4: Tests, gate, commit** — `fix(forge): keep email addresses out of Git`

---

### Task E3: A limit on logs that holds

**Files:**
- Create: `internal/logs/namespaces.go`, `internal/logs/namespaces_test.go`
- Modify: `internal/logs/victorialogs/`, `internal/logs/loki/`, `internal/logs/elasticsearch/`, `internal/investigate/query_tools.go`, `internal/investigate/logs_summary_tool.go`, `internal/investigate/discover_tools.go`, `internal/config/config_model.go`, `internal/config/config_validate.go`, `internal/app/investigate.go`, `deploy/helm/runlore/values.yaml`, `configuration.md`, the three pages of the log databases, `security-model.md`

**Interfaces:**
- Produces:

```go
// WithIncidentNamespace adds the incident's own namespace to those a limited client may read.
func WithIncidentNamespace(ctx context.Context, ns string) context.Context

// Allowed returns the namespaces a request may read, and whether there is a limit at all.
func Allowed(ctx context.Context, configured []string) (namespaces []string, limited bool)
```

- Config: `investigation.log_namespaces []string`. Absent: no limit. Present and empty: the incident's namespace only.

- [ ] **Step 1: Write the failing tests**, against fake servers that record each request

| Test | Setup | Expect |
|---|---|---|
| `TestLimitCannotBeBypassed` (table: three databases, every log tool) | limit `[flux-system]`, incident in `apps`; a raw query for `payments`; a container and no namespace; the error summary; field discovery | every request carries the limit to `apps` and `flux-system` |
| `TestLokiEverySelector` | a query with two selectors and a string that holds `{` | both selectors limited, the string untouched |
| `TestLokiUnreadableRefused` | an unbalanced query | refused, no request sent |
| `TestVictoriaLogsSubquery` | `in(…)` with a sub-query | `extra_filters` is sent |
| `TestNoLimitByDefault` | no list, `pod_log_namespaces` set | `query_logs` on any namespace is sent as written |
| `TestPodLogsStillLimited` | the same | `pod_logs` refuses as today |
| `TestLimitNeedsAField` | a list and an empty namespace field | refused at start |
| `TestIncidentWithoutNamespace` | a node alert | the list alone |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Values are quoted by the function each database's builder already uses. The tool descriptions tell the model about the limit only when there is one.
- [ ] **Step 4: Tests, gate, commit** — `feat(logs): enforce the namespace limit in the log clients`

---

### Task E4: No action without its record

**Files:**
- Modify: `internal/audit/audit.go`, `internal/action/executor.go`, `internal/action/approvals.go`, `internal/action/auto.go`, `internal/app/action.go`, `internal/app/serve.go`, `internal/telemetry`, `cmd/lore/audit.go`, their tests, `security-model.md`, `security-architecture.md`, `cli.md`, `observability.md`

**Interfaces:**
- Produces:

```go
// DecisionAttempting is written before an action runs. An action whose attempt cannot be
// recorded does not run.
const DecisionAttempting Decision = "attempting"

// Usable reports why no action may run now, or nil.
func (l *Logger) Usable() error

// Archive moves the log at path aside and starts a new chain that names it.
func Archive(path string) (aside string, err error)
```

- The auditor is opened by the leader, and closed when it stops leading.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestAttemptIsRecordedFirst` | an executor that reads the log while it runs | the `attempting` record is there |
| `TestUnwritableLogRefusesAction` | the file is closed under the logger | the executor is never called; an error, a log line, a metric |
| `TestFailedWriteIsUndone` | a write that stops halfway, then a good one | the chain verifies |
| `TestTornTailRepaired` | the last line is cut | opens, the fragment is kept in its own file, a record says so, actions run |
| `TestEditedLogStartsWithoutActions` (`approve` and `auto`) | one byte changed in the middle | `serve` starts, an alert is investigated, every action is refused, one Slack line |
| `TestFailoverKeepsTheChain` | A and B on one file; A writes three records, B takes over and writes two | five records, the chain verifies |
| `TestStandbyHoldsNoWriter` | a replica that never leads | the file is not opened for writing |
| `TestArchive` | an edited log | the old file is intact, the new chain names it and its hash, and verifies |
| `TestReadOnlyModesUnchanged` | `off` and `suggest` with an edited log | a warning, as today |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Open with `O_APPEND`. Records written by earlier versions must still verify: test with a file written by 0.23.0.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(audit): run no action that cannot be recorded`

---

### Task E7: Several replicas

**Files:**
- Modify: `internal/server/forward.go`, `internal/server/authguard.go`, the two calls to the guard in `internal/server/server.go`, their tests, the page on high availability

- [ ] **Step 1: Write the failing tests**, with two real servers

| Test | Setup | Expect |
|---|---|---|
| `TestBadClientDoesNotBlockOthers` | twenty wrong tokens from one client through a follower, then a right one from another | accepted |
| `TestForgedClientHeader` | a client that sends the header itself, with changing values | it is blocked by its own address |
| `TestBadClientStillBlocked` | twenty wrong tokens from one client through a follower | that client is blocked |
| `TestLostLeadIsRetried` | a forwarded request reaches a replica that no longer leads | `503` with `Retry-After`, and never a second hop |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** The follower sets the client's address and removes any that came in. The leader trusts it only with a proof that the sender is a replica: an HMAC of the address and the time, keyed from a secret that every replica already holds. Without such a secret, the direct address counts, as today.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(server): count a failed login against the client that sent it`

---

### Task E5: Approve what you see

**Files:**
- Create: `internal/action/describe.go`, `internal/action/describe_test.go`
- Modify: `internal/action/approvals.go`, `internal/server/server.go`, `internal/slackcard/`, `internal/notify/slack.go`, `internal/notify/format.go`, `internal/notify/payload.go`, `internal/app/investigate.go`, `internal/app/serve.go`, their tests, the pages on approvals and Slack

**Interfaces:**
- Consumes: `audit.DecisionAttempting`, `Usable`.
- Produces:

```go
// Describe says what an action will really do, from the fields the server set, never from
// the model's text.
func Describe(a providers.Action) string

// Preflighter is implemented by an executor that can tell, before a person is asked,
// whether an action would be refused.
type Preflighter interface {
	Preflight(ctx context.Context, a providers.Action) error
}
```

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestCardShowsTheRealAction` (every notifier) | text "Reconcile the web app", operation `suspend` on `payments/ledger-db` | the operation and the target are shown, escaped, before the model's text |
| `TestSuggestionHasNoButtons` | an action without an operation | no approval registered, no button |
| `TestPreflightRefusalBecomesSuggestion` | an executor that refuses | no button, the reason is shown |
| `TestSlowActionSurvivesSlack` | the client hangs up after 50 ms, the action takes 200 ms | it completes, once, and the card shows the result |
| `TestShutdownWaitsForAction` | shutdown during an action | it completes within the drain time |
| `TestRefusedClickIsPrivate` | a user who is not an approver | an answer to that user only, the card is untouched, a record |
| `TestOneOfTwoActions` | two actions, one approved | its buttons become the result, the other keeps its own |
| `TestFailedActionCanBeRetried` | the executor fails once | the reason in the channel, redacted and escaped; a second approval works |
| `TestDoubleClickRunsOnce` | two clicks at the same time, `-race` | one execution |
| `TestRejectionRecorded` | a rejection | a record with the person |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** The card is rebuilt the way `slackcard.Silenced` does it. The HTTP route keeps its answer: it waits for the result, on a context that the caller cannot cancel.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(action): show and run exactly what was approved`

---

### Task E6: Reverts that are exact

**Files:**
- Modify: `internal/executor/revertpr/revertpr.go`, `internal/forge/github/revert.go`, `internal/forge/gitlab/revert.go`, `internal/providers/providers_forge.go`, `internal/providers/providers_gitops.go` (`RevertTarget`), `internal/app/action.go`, `internal/config/config_validate.go`, their tests, `configuration.md`, `design.md`, `security-architecture.md`, `upgrade-uninstall.md` ("Changes in 0.24.0", for all the tasks of this plan)

**Interfaces:**
- Consumes: `redact.Emails`.
- Produces: `(*revertpr.Executor).Preflight(ctx, action) error`, the same checks as `Execute`, with no write.

- [ ] **Step 1: Write the failing tests**, against fake GitHub and GitLab servers

| Test | Setup | Expect |
|---|---|---|
| `TestRevertNeedsDefaultBranch` | the comparison says "diverged" | refused, both forges |
| `TestRevertLaterEditBeyondTheList` | 400 later files, the comparison returns 300, the touched file is not among them | refused |
| `TestRevertKeepsMode` | an executable script; a symbolic link | mode `100755`; mode `120000` |
| `TestRevertRetryAfterFailure` | the branch exists from a first try that failed | the pull request is opened from it |
| `TestRevertForeignBranch` | the branch exists with other content | refused, nothing deleted |
| `TestRevertOtherHost` | the same `owner/repo` on another host | refused |
| `TestRevertCommitLandsMeanwhile` (GitLab) | the branch moves between the check and the write | refused or based on the checked commit |
| `TestPreflightWritesNothing` | every case above | only reading requests |
| `TestPrivateKeyRefRefused` | `private_key_ref` alone | refused at load, the message names `private_key_env` |
| `TestRevertForgeMissing` | `revert_pr` enabled, empty key | `serve` refuses to start and says why |
| `TestRevertBodyHidesEmail` | an address in the evidence and in a restored file | hidden in the description, kept in the file |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Reuse blob hashes from the parent's tree instead of sending contents again, where the forge allows it.
- [ ] **Step 4: Tests, gate, commit** — `fix(revert_pr): revert exactly one commit, on the right branch`
