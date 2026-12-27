# Configuration and Models Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** RunLore works with models that refuse forced tool calls, a wrong setting is refused before it stops a running version, and the shipped chart profiles work as written.

**Architecture:** One package asks a model for a structured answer, and every caller uses it. One table describes the accepted values of every setting: the loader, the check command and the generated chart schema read it. The chart derives its network rule from the configuration it renders.

**Tech Stack:** Go 1.26, `gopkg.in/yaml.v3`, `httptest`, OpenTelemetry metrics, Helm 3.14, JSON Schema draft-07.

**Spec:** [`docs/superpowers/specs/2026-12-27-config-and-models-design.md`](../specs/2026-12-27-config-and-models-design.md)

## Global Constraints

- One task is one branch and one PR. Agents never push, open PRs or merge: they commit locally and report.
- No code path sends a forced tool choice, to any provider.
- A setting that works today must still load. The exceptions are the ones the spec names: a `model.provider` outside the four names, and the three removed settings.
- A generated schema rule that is wrong blocks an upgrade. When in doubt, leave the rule out.
- No live call to a model vendor. Use fake servers that answer as the vendor's documentation says, and name the page in the test's comment. Look up vendor behaviour in the documentation, not in memory.
- Tests check behaviour through the public function, client, command or rendered chart. No test sleeps longer than 500 ms. `go test -race` passes on every package a task touches.
- Each task updates the pages of `website/content/docs` that describe what it changes. The upgrade notes in `operations/upgrade-uninstall.md` belong to F4: other tasks put the lines they need there in their report.
- TDD: write the failing test first and see it fail. Wrap errors with `%w`. Exported symbols carry doc comments. New files start with `// SPDX-License-Identifier: Apache-2.0`.
- Quality gate before every commit: `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`, and `hack/check-screenshots-fresh.sh`. If `hack/lint.sh` picks up golangci-lint v1 on this machine, run `PATH=/usr/bin:$PATH hack/lint.sh`. Two gosec G602 findings in `internal/httpx/client.go:54-55` predate this work.
- Never run a command with `HOME=...` or `env -i`. Go commands need an empty `GOROOT=` in front. Never co-author commits, and add no session or tool trailer. Commit messages are in English.

## Order

| Wave | Tasks | Needs |
|---|---|---|
| 1 | F1 ask for an answer, F2 model clients, F3 settings, F4 chart, F5 paused cause, F6 eval | nothing |
| 2 | F7 paid test | F1, F2, F6 |

File ownership in wave 1:

| Task | Owns |
|---|---|
| F1 | `internal/ask/` (new), `internal/investigate/{loop,budget,verify,rerank,tools}.go`, `internal/thread/chat.go`, `internal/kbvalidate/`, `internal/kbimport/`, `internal/samecause/`, `internal/eval/judge.go`, `internal/telemetry/` |
| F2 | `internal/model/`, `internal/investigate/compact.go`, `internal/app/model.go`, `website/content/docs/integrations/llm/` |
| F3 | `internal/config/`, `internal/app/config.go`, `cmd/lore/`, `deploy/helm/runlore/values.schema.json`, `configuration.md`, `cli.md` |
| F4 | `deploy/helm/runlore/` except the schema, `hack/e2e-local.sh`, `getting-started.md`, `upgrade-uninstall.md`, `README.md` |
| F5 | `internal/investigate/confirm.go`, `internal/providers/cluster/` |
| F6 | `internal/eval/` except `judge.go`, `eval/`, `examples/` |

The field `providers.CompletionRequest.ToolChoice` is unset by F1 and unread by F2. Whichever merges second deletes it.

---

### Task F1: Ask, never force

**Interfaces:**
- Produces, in `internal/ask`:

```go
// Request is one question that a model answers through one tool.
type Request struct {
	Call     string             // names the caller in the metric, such as "review"
	System   string
	Messages []providers.Message
	Tool     providers.ToolSpec // the only tool offered; its schema's "required" keys define an answer
	// Again reports whether a second request may be paid for. Nil means yes.
	Again func(estimatedTokens int) bool
}

// Answer is what the model replied.
type Answer struct {
	Args     string // the JSON object; "" when there was no answer
	Response providers.CompletionResponse // the last reply, with the usage of every request made
	Requests int
}

// ErrNoAnswer means that the model replied, twice when allowed, without an answer.
var ErrNoAnswer = errors.New("the model gave no structured answer")

// Ask asks for an answer without forcing the tool. A refusal, a cut-off reply and a failed
// request are returned at once: the caller decides what they mean.
func Ask(ctx context.Context, m providers.ModelProvider, r Request) (Answer, error)

// FromText returns the JSON object in text that has every required key of schema. ok is
// false when there is none, or more than one.
func FromText(text, schema string) (object string, ok bool)
```

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestAsk` (table) | a tool call; bare JSON; JSON in a code fence with a sentence before it; prose, then a tool call; prose twice; another tool; malformed arguments, then good ones | the arguments, the number of requests, and the metric's result |
| `TestAskIgnoresAmbiguousText` (table) | two objects; a missing required key; an array; an object quoted from the evidence, next to the answer | no answer from that reply |
| `TestAskStopsAtOnce` (table) | a refusal; a cut-off reply; an error | one request, the error or the reply returned |
| `TestAskObeysTheLimit` | `Again` returns false | one request |
| `TestAskCountsBothRequests` | usage on each of two replies | their sum |
| `TestNothingForcesATool` | reflection over `CompletionRequest`, and every caller run against a model that fails when it is forced | no forced request |
| `TestReviewWithoutForcing`, and the same for the known answer, chat, the semantic check, the import and the judge | a model that replies in JSON text | the same result as with a tool call |
| `TestLastStepKeepsTheTools` | an investigation that reaches its last step | the last request offers the same tools as the first, and ends with the message that asks for findings |
| `TestNoToolRunsAfterTheLastStep` | the model calls `query_logs` when asked for findings | the tool does not run, a second request is made, then an inconclusive result is delivered |
| `TestLimitPassedByOneRequestAtMost` | the spending limit is reached and the model never submits | at most one request after the one that asks for findings |
| `TestFindingsAsJSON` | findings as JSON text, at any step | delivered as findings |
| `TestEmptyTurnKeepsGoing` | an empty reply, then findings | delivered, and no empty message in any request |
| `TestPanickingToolIsAnError` | a tool that panics | an error result, and the investigation ends normally |
| `TestConfidenceAboveOne` | `85` | invalid, and never 1.0 |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Keep each caller's rule for a failure: a known answer falls through to an investigation, a review leaves the finding unreviewed, a chat falls back to capture. The review's own retry and the second request share one limit of two calls. Chat's budget is asked before the second request. The comment that says a chat message costs exactly one completion must change with it.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(model)!: ask for structured answers instead of forcing them`

---

### Task F2: Model clients

**Interfaces:**
- Produces:

```go
// HistoryEditor is implemented by a client whose replayed content depends on the turns
// before it. After history was edited, the loop calls AfterEdit and keeps its result.
type HistoryEditor interface {
	AfterEdit(messages []providers.Message) []providers.Message
}
```

- [ ] **Step 1: Write the failing tests**, against fake servers

| Test | Setup | Expect |
|---|---|---|
| `TestEmptyAssistantTurn` (three clients) | a history with an empty assistant turn, first, in the middle and last | a valid body with no `null` and no empty list |
| `TestThinkingAfterCompaction` | thinking on, a history long enough to be shortened, a fake server that checks each block against the turns before it, as the vendor documents | no request is rejected; thinking from after the edit is still sent |
| `TestThinkingWithoutCompaction` | the same, short | every block is sent back unchanged |
| `TestGeminiKeepsItsSignatures` | a shortened history | the signatures are still sent |
| `TestStreamError` (OpenAI-compatible) | `{"error":…}` then `[DONE]`; `[DONE]` alone; a normal stream without an end reason | an error with its message; an error; an error as today |
| `TestGeminiBlockedPrompt` | `promptFeedback.blockReason` and no candidate | `Refused()` is true, no retry |
| `TestContextWindowExceeded` | that stop reason | `Truncated` |
| `TestMaxTokensField` | OpenAI's own host; any other host | `max_completion_tokens`; `max_tokens` |
| `TestMistral` | the acceptance check of #616 | as written there |
| `TestAnthropicXHigh` | `effort: xhigh` | sent as is |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Check that a wrapper around a client does not hide `HistoryEditor`. The model pages stop saying that a forced tool is required, and say what is.
- [ ] **Step 4: Tests, `-race`, gate, commit** — `fix(model): survive empty turns, stream errors and a shortened history`

---

### Task F3: Settings that are refused early

**Interfaces:**
- Produces:

```go
// Rule describes what one setting accepts.
type Rule struct {
	Path string   // such as "model.provider"; "*" stands for a list index or a map key
	OneOf []string // accepted values; "" is always accepted
	Min, Max *float64
	Match string  // a regular expression for the whole value
	Hint string   // what to write instead, shown in the error
}

// Rules returns the rule of every setting that has fixed values or a range.
func Rules() []Rule

// Schema returns the JSON Schema of the configuration file.
func Schema() ([]byte, error)
```

- Command: `lore config check --config <file>`. Exit 0 when it would start, 1 when it would not, 2 on wrong usage.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestWrongValues` (table) | every row of the spec's problem table, and each rule broken once | an error with the setting, the value and what is accepted |
| `TestEveryMistakeAtOnce` | three wrong values | all three in one error |
| `TestEveryFixedValueHasARule` | a scan of the settings compared with constants in `internal/config` and `internal/app` | a new one without a rule fails |
| `TestRemovedSettings` (table) | the three | an error that says what to use |
| `TestUnknownProviderWithAddress` | `provider: vllm` and a `base_url` | an error that says to write `openai` |
| `TestSchemaIsUpToDate` | `Schema()` and the chart's file | equal; the test names the command that rewrites it |
| `TestSchemaAcceptsWhatLoads` | the three profiles, `values.yaml`, every configuration block in the docs, durations, `null`, a boolean or a word where both are allowed | accepted by the schema whenever `Load` accepts it |
| `TestSchemaRefusesWhatRulesRefuse` | each rule broken once, and an unknown name at three depths | refused by the schema |
| `TestConfigCheck` | a good file; a bad one; a missing secret; a start-up warning | 0; 1 with every error; 0 with a note; 0 with the warning |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Use `helm lint` on the real chart in at least one test when `helm` is installed, and skip it otherwise. Error messages from Helm must name the setting. Do not add a JSON Schema library to the binary: a test dependency is enough.
- [ ] **Step 4: Tests, gate, commit** — `feat(config)!: refuse wrong values, in the chart and at start`

---

### Task F4: A chart that works as written

- [ ] **Step 1: Write the failing tests**, on rendered manifests

| Test | Setup | Expect |
|---|---|---|
| `TestPortsFollowTheConfig` (table) | each address setting, with a port, without one for `http` and `https`, as `host:port` | its port is in the rule once; 443 is not repeated |
| `TestStrictOpensNothing` | strict mode | no new port, and the install notes list what to allow |
| `TestEveryAddressIsConsidered` | reflection over the configuration's address settings | each is read by the chart or listed with a reason |
| `TestStandardProfileReachesItsBackends` | `values-standard.yaml` | 8429 and 9428 are open |
| `TestVolumeIsKept` | persistence on | the PVC has `helm.sh/resource-policy: keep` |
| `TestVolumeIsWritable` | the default values; `fsGroup: null` | `fsGroup: 65532`; none |
| `TestCronJobIsRefused` | `curate.cronjob.enabled: true`; `false` | an error that names `config.curate.sweeps`; renders |
| `TestFullProfileSlack` | `values-full.yaml` and its recipe | every `*_env` it uses is in the recipe |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** An address that cannot be read opens nothing and gets a line in the install notes. Add an end-to-end phase with the network rule on, if the local cluster enforces it; say so in the report if it does not. Correct `grafana-mcp.md`, where `extraEgress` is one level too deep. Write the "Changes in 0.24.0" lines for this spec.
- [ ] **Step 4: Render every profile, gate, commit** — `fix(chart)!: open the configured ports, keep the volume, drop the CronJob`

---

### Task F5: A paused cause is read

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestRecalledPausedCause` (table) | a known answer whose cause is a paused Crossplane object; a suspended Flux object; a Deployment scaled to 0; each with a stale pod event | the reviewer's request holds the state of that object, and the stale event is marked |
| `TestRecalledCauseNotPaused` | the same entry, nothing paused | the request says so |
| `TestPausedStateUnreadable` | access denied | a named gap, never "not paused" |
| `TestConfirmStaysBounded` | an entry that names many objects | a fixed number of reads |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement** with the tools that exist. Names written by a model are only used to read, inside the permissions RunLore already has. List in the docs any permission that Crossplane objects need.
- [ ] **Step 4: Tests, gate, commit** — `fix(recall): read the paused state before rejecting a known answer`. Closes #643.

---

### Task F6: Eval that can be trusted

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestEveryToolHasASource` | every tool that RunLore can register | a source group, or a listed reason |
| `TestCaseNameIsNotGivenAway` | every recorded and live case | the request's title holds no accepted keyword that the alert itself does not hold |
| `TestJudgeOutage` | a judge that fails | the run is ungraded, excluded from the averages, and counted in the report |
| `TestLiveCleanupAlwaysRuns` | the campaign's context is cancelled during a case | the cleanup steps run, within their own time limit |

- [ ] **Step 2: Run them and see them fail**
- [ ] **Step 3: Implement.** Say in the report which published scores this can move.
- [ ] **Step 4: Tests, gate, commit** — `fix(eval): score every tool, hide the answer, always clean up`

---

### Task F7: The paid test

**Files:** `internal/eval/`, `internal/app/eval.go`, `eval/`, and a script outside the repository for the owner.

- [ ] **Step 1: Write the failing test** — `TestConfidenceReportCountsAnswers`: recorded replies of each kind give the table of the spec's "Proof" section, with pass or fail for each line.
- [ ] **Step 2: Implement, gate, commit** — `feat(eval): report how a model answers`
- [ ] **Step 3: Give the owner the command.** It stops by itself at a token limit, and never prints or stores the key.
