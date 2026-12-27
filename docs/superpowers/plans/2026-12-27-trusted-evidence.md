# Trusted Evidence Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A finding rests on evidence that is true, says what could not be checked, and gets a score that code computes from facts.

**Architecture:** Tools record gaps in a per-investigation recorder carried by the context, like the observed resources and changes. The Kubernetes, Flux, Argo CD and AWS tools stop reporting "fine" when they do not know. The review answers questions next to its verdict, and a pure function turns the answers into a score, logged beside today's score until the owner's proof passes.

**Tech Stack:** Go 1.26, `log/slog`, OpenTelemetry metrics, client-go fakes, go-git, `httptest`.

**Spec:** [`docs/superpowers/specs/2026-12-27-trusted-evidence-design.md`](../specs/2026-12-27-trusted-evidence-design.md)

## Global Constraints

- One task is one branch and one PR. Agents never push, open PRs or merge: they commit locally and report.
- A tool never turns "could not read" into "nothing there" or "fine". "Nothing found" after a complete read is not a gap.
- A config that loads today must still load, and behaves the same: `investigation.confidence` defaults to `model`.
- The score used for automatic actions never exceeds the one today's code would give.
- Tool output, gap text and model text are untrusted: `redact.Secrets` before they leave the process, escaped in every message.
- Tests check behaviour through the public tool or the loop, not through mocks of the unit under test. No test sleeps longer than 500 ms. `go test -race` passes on every package a task touches.
- Each task updates the pages of `website/content/docs` that describe what it changes. Task D6 alone edits `operations/upgrade-uninstall.md`.
- TDD: write the failing test first and see it fail. Wrap errors with `%w`. Exported symbols carry doc comments. New files start with `// SPDX-License-Identifier: Apache-2.0`.
- Quality gate before every commit: `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`. If `hack/lint.sh` picks up golangci-lint v1 on this machine, run `PATH=/usr/bin:$PATH hack/lint.sh`. Two gosec G602 findings in `internal/httpx/client.go:54-55` predate this work.
- Never run a command with `HOME=...` or `env -i`. Go commands need an empty `GOROOT=` in front. Never co-author commits. Commit messages are in English.

## Order

| Wave | Tasks | Needs |
|---|---|---|
| 1 | D1 gaps, D4 suggested fixes, D5 Argo CD and AWS | nothing |
| 2 | D2 Kubernetes tools, D3 changes in Git | D1 |
| 3 | D6 review, score and proof | D1, D4 |
| after the owner's proof | D7 `rules` becomes the default | a passed proof |

File ownership: `internal/providers/cluster/` and `workload_ownership_tool.go` belong to D2 alone, the Argo CD owner included. `verify.go` belongs to D4, then D6. `loop.go` belongs to D1, then D6.

---

### Task D1: Gaps

**Files:**
- Create: `internal/investigate/gaps.go`, `internal/investigate/gaps_test.go`
- Modify: `internal/investigate/loop.go` (`runTool`, `dispatchTools`, start and end of the loop), `internal/providers/providers_investigation.go`, `internal/notify/format.go`, `internal/notify/slack.go`, `website/content/docs/concepts/design.md`

**Interfaces:**
- Produces:

```go
// Gap is something an investigation tried to read and could not.
type Gap struct {
	Tool string // the tool that hit it
	What string // what was being read, e.g. "Flux status of apps/web"
	Why  string // e.g. "access denied", "timed out after 60s", "list cut at 50"
}

// WithGaps arms ctx to collect the gaps of one investigation.
func WithGaps(ctx context.Context) context.Context

// recordGap notes that what could not be read completely. A no-op when ctx is not armed.
func recordGap(ctx context.Context, tool, what, why string)

// gapsFrom returns the distinct gaps recorded so far, in a stable order.
func gapsFrom(ctx context.Context) []Gap
```

- `providers.Investigation.Unchecked []string`: rendered gaps, `<what> (<why>)`, without the "not checked:" prefix. Set by the loop, redacted.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestGapToolError` | a tool returns an error, then the model submits | `Unchecked` names the tool's subject and the error |
| `TestGapToolTimeout` | `ToolTimeout` 20 ms, a tool that blocks on its context | one gap, "timed out" |
| `TestGapOutputCut` | output over `MaxToolOutputBytes` | one gap, "output cut" |
| `TestNoGapOnEmptyResult` | a tool returns "no events" | no gap |
| `TestGapsAreMerged` | the same failing call three times | one gap |
| `TestGapsConcurrent` | four tools fail in one turn, `-race` | four gaps, same order on every run |
| `TestGapsRedacted` | an error that holds a token | the token is masked in `Unchecked` |
| `TestUncheckedRendered` (Slack, plain text) | seven gaps and one model data gap | five "not checked:" lines, "and 2 more", then the model's own, all escaped |

- [ ] **Step 2: Run them and see them fail** — `GOROOT= go test ./internal/investigate ./internal/notify -run 'Gap|Unchecked'`
- [ ] **Step 3: Implement.** A bad argument sent by the model (unknown tool, unparsable JSON) is not a gap. A later success of the same call removes its gap.
- [ ] **Step 4: Tests, gate, commit** — `feat(investigate): name what an investigation could not check`

---

### Task D2: Kubernetes tools that say what they know

**Files:**
- Create: `internal/investigate/eventgroups.go`, `internal/investigate/eventgroups_test.go`
- Modify: `internal/investigate/kube_tools.go`, `internal/investigate/workload_ownership_tool.go`, `internal/investigate/podlogs_tool.go`, `internal/investigate/timeline_tool.go`, `internal/providers/cluster/cluster.go`, `internal/providers/cluster/ownership.go`, `internal/providers/providers_cluster.go`, the tool reference page under `website/content/docs`

**Interfaces:**
- Consumes: `recordGap`.
- Produces:

```go
// groupEvents folds events by type, reason and kind of object, failures first.
func groupEvents(events []providers.KubeEvent) []eventGroup
```

- `providers.OwnerChain.DriftAssessed bool`: false when no last-applied baseline exists.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestEventsNoiseDoesNotHideFailure` | 60 newest `PolicyViolation` on 12 workloads, one older `BackOff` | the first line is the `BackOff`; one line says 60 events, 12 objects |
| `TestEventsObjectListsAll` | `object` set, three events of one reason | three lines |
| `TestEventsPageCap` | more pages than the reader accepts | a gap and a line that says so |
| `TestOwnershipStatusForbidden` | reading the owner's status is denied | "not assessed", a gap, never "none detected" |
| `TestOwnershipNotReady` | Kustomization `Ready=False`, `BuildFailed` | "owner not Ready: BuildFailed" |
| `TestOwnershipNoBaseline` | owner Ready, no last-applied annotation | the text claims only what the owner reports |
| `TestOwnershipGenericLabel` | `app.kubernetes.io/instance: x`, no such Application | owner unresolved |
| `TestOwnershipArgoTrackingID` | the annotation names `shop`, the label names `release-x` | Application `shop` |
| `TestPodStatusEvicted`, `TestPodStatusUnschedulable` | `status.reason=Evicted`; `PodScheduled=False` with a message | the reason and the message are shown |
| `TestPodStatusCompleted` | a succeeded Job pod | not listed among failures |
| `TestPodLogsInitContainer` | an init container in `CrashLoopBackOff` | its log comes first |
| `TestPodLogsForbidden` | 403 on `pods/log` | the RBAC explanation and a gap |
| `TestPodLogsLongLine` | a 2 MiB line, then `panic: x` | the line is cut, `panic: x` is present |
| `TestTimelineKeepsNewest` | 80 old probe failures, one OOM a minute ago | the OOM is shown, "21 older" is said |
| `TestTimelineDates` | a three-day window | every row carries its date |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Failure reasons are one table in `eventgroups.go`. An unknown warning reason ranks between failures and policy reports, so that a new failure is never ranked last.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(investigate): make the Kubernetes tools say what they do not know`

---

### Task D3: The change that was really made

**Files:**
- Modify: `internal/providers/providers_gitops.go`, `internal/whatchanged/differ.go`, `internal/whatchanged/mirror.go`, `internal/investigate/whatchanged_tool.go`, `internal/investigate/observedchanges.go`, `internal/investigate/sourcediff_tool.go`, `internal/investigate/gitops_status_tool.go`, `internal/providers/gitops/flux/flux.go`, their tests, the GitOps pages under `website/content/docs`

**Interfaces:**
- Consumes: `recordGap`.
- Produces: `providers.Diff` gains `FromRev`, `ToRev string` and `When time.Time`, the commits the patch covers. `providers.ResourceStatus` gains `Suspended bool`, `Generation`, `ObservedGeneration int64`.

- [ ] **Step 1: Write the failing tests**, with real repositories created by go-git in `t.TempDir()`

| Test | Setup | Expect |
|---|---|---|
| `TestFallbackDiffNamesItsCommit` | "bump web", then an unrelated docs commit deployed as HEAD | the diff and the recorded change name the "bump web" commit and its time |
| `TestRevertTargetIsTheRealCommit` | same, the model cites the shown commit | the revert target is "bump web", and never the docs commit |
| `TestWhatChangedSaysNotTouched` | same | the text says that the deployed revision did not touch the app |
| `TestRevertRefusesARange` | a deployed range of three commits | no revert target from its end commit |
| `TestFluxSuspended`, `TestFluxGenerationLag` | `suspend: true`; generation 7, observed 3 | both are said in `gitops_status` |
| `TestFluxFallbackNamespace` | asked in `shop`, found in `flux-system` | events and the default source come from `flux-system` |
| `TestSourceDiffConcurrent` | two calls in one turn through `dispatchTools`, `-race` | no race, and the budget holds |
| `TestMirrorsOppositeOrder` | two batches take two mirrors in opposite order, 200 ms deadline | both return before 500 ms, one may fall back to a clone |
| `TestSlowCloneIsAGap` | a clone that outlives the tool timeout | a gap names the repository |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** The mirror lock becomes one that honours the context: a buffered channel per entry, or `golang.org/x/sync/semaphore` if the module already needs it.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(whatchanged): name the commit a diff really comes from`

---

### Task D4: Suggested fixes

**Files:**
- Create: `internal/providers/risk.go`, `internal/providers/risk_test.go`
- Modify: `internal/investigate/tools.go`, `internal/investigate/verify.go` (`applyVerdicts`), `internal/notify/format.go`, `internal/notify/slack.go`, `internal/curator/draft.go`, `internal/kbvalidate`, the pages that describe findings and entries

**Interfaces:**
- Produces:

```go
// Risk says what a reader must know before following a suggestion.
type Risk int

const (
	RiskUnknown    Risk = iota // no label
	RiskReversible             // the operation is in Ops and marked reversible
	RiskDataLoss               // the text mentions something that can lose data
)

// SuggestionRisk classifies a suggestion from its operation and its text. Data loss wins
// over a reversible operation.
func SuggestionRisk(op, text string) Risk

// Label is the suffix every renderer shows, empty for RiskUnknown.
func (r Risk) Label() string
```

- `providers.Action.Cause *int`: the 0-based cause it fixes, from the model, checked against the number of causes.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestSuggestionRisk` (table) | "delete the old WAL files", "Force a rollout", `kubectl delete pvc x`, `DROP TABLE`, "wipe the volume" | data loss |
| | op `suspend`; op `revert_pr`; op `suspend` with "then delete the PVC" | reversible; reversible; data loss |
| | "increase the memory limit", "do not delete the PVC", "the deleted pod", "enforce the policy" | no label |
| `TestModelReversibleIgnored` | the model sends `reversible: true` with "delete the backups" | Slack, plain text and draft show the warning, never "(reversible)" |
| `TestActionOfRejectedCauseDropped` | causes 0 and 1, an action for each, 0 rejected | only the action of 1 remains, renumbered |
| `TestUnnumberedActionDroppedAfterReject` | an action without a number, one cause rejected | dropped; kept when nothing is rejected |
| `TestCausesSortedAfterReview` | cause 0 lowered to 0.2, cause 1 kept at 0.7 | cause 1 leads, and actions follow their cause |
| `TestValidateReversibleDeletion` | an entry that says "delete …" and "reversible=true" | a warning |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** `reversible` leaves the model's schema; a model that still sends it is ignored. `actions.mode: auto` already reads the registry: add a test that proves it.
- [ ] **Step 4: Tests, gate, commit** — `fix(investigate): let code decide what is reversible`

---

### Task D5: Argo CD and AWS

**Files:**
- Modify: `internal/providers/gitops/argocd/dynamic.go`, `argocd.go`, `inspect.go`, `internal/providers/cloud/aws/resourcehealth.go`, their tests, the Argo CD and AWS pages under `website/content/docs`

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestArgoPendingIsNotDeployed` | history c1, c2 at 09:00; compared revision c3 | the change is c1 to c2 at 09:00; c3 is "pending, not deployed" |
| `TestArgoEveryGitSource` | a Helm source and a Git values source | one change for the Git source; the Helm one is named as not examined |
| `TestArgoMultiSourceRevisions` | three sources with their own revisions in history | each change has the revisions of its own source |
| `TestArgoOldFailedSync` | Synced, Healthy, last operation Failed three weeks ago | no failure event, ready |
| `TestArgoFailedSyncStillFires` | OutOfSync, last operation Failed | a failure event, as today |
| `TestASGManagedNodeGroup` | cluster `prod`, group `eks-default-1a2b` returned by the tag filter | the group and its activities are shown |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** For self-managed groups, a second query uses the tag `kubernetes.io/cluster/<name>`; results are merged by name.
- [ ] **Step 4: Tests, gate, commit** — `fix(argocd,aws): report what is deployed, and every node group`

---

### Task D6: The review, the score and the proof

**Files:**
- Create: `internal/investigate/confidence.go`, `internal/investigate/confidence_test.go`, `internal/eval/confidence_report.go`, `internal/eval/confidence_report_test.go`
- Modify: `internal/investigate/verify.go`, `internal/investigate/loop.go`, `internal/providers/providers_investigation.go`, `internal/notify/format.go`, `internal/notify/slack.go`, `internal/notify/payload.go`, `internal/action/auto.go`, `internal/config/config_model.go`, `internal/config/load.go`, `internal/app/eval.go`, `deploy/helm/runlore/values.yaml`, `configuration.md`, `upgrade-uninstall.md`, `design.md`

**Interfaces:**
- Consumes: `gapsFrom`, `Action.Cause`.
- Produces:

```go
// Facts is what the review and the loop established about one cause.
type Facts struct {
	FailureSeen, LinkSeen bool
	Cited, Traced         int
	BlamesChange          bool // the cause names a change
	ChangeRead            bool // and its diff was read
	DependsOnGap          bool
}

// Score turns facts into a confidence. It is the only place that does.
func (f Facts) Score() float64
```

- `providers.Hypothesis.RuleConfidence float64`, `Facts string`; `providers.Investigation.Reviewed bool`; `providers.Investigation.ActionConfidence float64`, the lower of the two scores, read by `internal/action`.
- Config: `investigation.confidence`, `model` (default) or `rules`; anything else is refused at load.
- Log: one line per investigation, `msg="confidence" model=… rules=… facts=…`.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestScore` (table) | every row of the spec's table, and the combinations around 0.75 | the exact value; never under 0.10 |
| `TestReviewRetriedOnce` | the first review call fails, the second answers | reviewed, two calls counted in the cost |
| `TestReviewRetryRespectsBudget` | no budget left after the first call | no second call |
| `TestNotReviewedLabel` (all notifiers) | both calls fail | "not reviewed", no percentage, no draft, no automatic action |
| `TestUnmentionedCauseDoesNotLead` | verdict only for cause 1 | cause 1 leads, cause 0 is "not reviewed" |
| `TestModelModeUnchanged` | `confidence: model` | delivered scores equal today's; both are logged |
| `TestRulesModeDrafts` | model 0.55, failure and link seen, all traced | 0.90 is shown and a draft is opened |
| `TestAutoUsesTheLower` | model 0.55, rules 0.90, `mode: auto`, minimum 0.8 | nothing runs |
| `TestGapUnderTheCause` | gaps 0 and 1, the cause depends on 1 | minus 0.20, and gap 1 is listed first |
| `TestGapElsewhere` | same gaps, no dependence | no penalty, both listed |
| `TestInvalidGapNumberIgnored` | the review answers 7 of 2 gaps | ignored |
| `TestConfidenceReport` | canned results for three cases, five runs | lowest right, highest wrong, spread and drafts for both scores |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Missing answers read as "no". `transcriptExcerpt` and `maxJudgeTranscriptBytes` in `internal/eval/judge.go` share one bound, so that the judge sees what the review saw.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `feat(investigate): compute confidence from facts, next to the model's`

---

### Task D7: `rules` by default, after the proof

- [ ] The owner runs `lore eval --confidence-report -n 5` with their key and hands over the report.
- [ ] Check the three conditions of the spec. If one fails, change the questions or the table in a PR of its own and ask the owner for another run.
- [ ] When they pass: the default becomes `rules`, with an upgrade note, in one PR that quotes the report.
