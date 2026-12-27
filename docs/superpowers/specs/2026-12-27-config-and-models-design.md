# Design: configuration and models that fail early

- **Date:** 2026-12-27
- **Status:** Approved (grilled 2026-12-27)
- **Owner:** Smaine Kahlouch
- **Follows:** [Safety boundaries that hold](2026-12-27-safety-boundaries-design.md) (spec E). Decision numbers continue from it.
- **Touches:** `internal/investigate`, `internal/model`, `internal/thread`, `internal/eval`, `internal/kbvalidate`, `internal/kbimport`, `internal/samecause`, `internal/config`, `internal/app`, `cmd/lore`, `deploy/helm/runlore`

## Problem

"Tested" means run on `9ab237a` or on the code of the first review and read again on `9ab237a`. "Documented" means that the vendor's documentation says so and no live call was made.

| Case | Result today | |
|---|---|---|
| Claude Opus 5.6, Sonnet 5.6, Fable 5.2: a forced tool call | Rejected with a 400. A finished investigation is lost, a review is skipped, a known answer never fires | documented, tested with a fake server |
| GLM 4.6: a forced tool call | Hangs until the 2 minute limit (#391) | seen live on 2026-08-02 |
| The same Claude models, once RunLore has shortened a long history | Rejected: the thinking of later turns is tied to the text that was removed | documented |
| The model returns an empty turn | RunLore sends it back as `null`, and the request can be rejected | tested with a fake server |
| A server reports an error inside the stream, then `[DONE]` | Read as an empty success. The real error is never shown | tested |
| Gemini blocks a prompt | An unclear error, retried for nothing | tested |
| `model.provider: antropic` without `base_url` | Loads. RunLore only logs the alerts | tested |
| `forge.min_confidence: 80`, `gitops.engine: argo`, `logging.level: verbose`, `investigation.timeout: -1m`… | Load, with no message | tested |
| `actions.require_approval`, `github_app.private_key_ref`, `telemetry.otlp_endpoint` | Documented, and do nothing | tested |
| A mistake found at start | The chart has already stopped the previous version | tested by render |
| `values-standard.yaml` | Its network rule blocks its own metrics and logs addresses | tested by render |
| `helm uninstall` | Deletes the volume that the docs say it keeps | tested by render |
| A volume on block storage | Owned by root, so RunLore cannot write to it | tested by render, seen on aws-0 |
| `values-full.yaml` | Its Slack buttons cannot work: no signing secret in the recipe | read |
| The curation CronJob | Never starts with a StatefulSet, and writes even when the sweeps are in dry-run | tested by render |
| `provider: mistral` | Needs a `base_url`, and is reported as `openai` (#616) | tested |
| A known answer whose cause is a paused Crossplane or Flux object | Rejected, because nothing read that state (#643) | seen on aws-0 |
| Live eval when its token budget runs out | The injected fault stays in the cluster | tested |
| Eval scores | Some tools count for no source, the case name gives the answer away, a judge outage counts as a bad grade | tested |

## Decisions

| # | Decision | Choice | Why |
|---|---|---|---|
| **Q69** | Getting an answer through one tool | **Ask, never force.** Accept the same answer as JSON text, and ask once more if neither comes | One behaviour for every model, and no list of models to maintain |
| **Q70, Q71** | A wrong setting | **Helm refuses it first**, then RunLore at start. `lore config check` finds both before a deployment. The three settings that do nothing are removed | The chart stops the old version before it starts the new one, so an error found only at start means no RunLore at all |
| **Q72** | The chart's network rule | **It opens the ports of the addresses in the configuration.** Strict mode opens nothing by itself and lists what is missing | A new address works without a second edit |
| **Q73** | Proof | **One paid test before 0.24.0**, run by the owner. It covers the answers of Q69 and the confidence score of Q61 | A fake server cannot tell whether a real model follows a request |
| **Q74** | Delivery | One PR per part, docs in the same PR, merged once reviewed and green. The owner decides on the release | |

## Design

### 1. Asking for an answer

One function asks a model for an answer through one tool. Every place that forces a tool today uses it: the review, the choice of a known answer, chat replies, the semantic check, the import, the eval judge, and the comparison of causes.

- The request offers only that tool. The last message ends with an instruction to call it once, or to reply with only the same JSON object.
- An answer is a call to that tool, or a reply that holds exactly one JSON object with every required key. Two objects, or a missing key, are no answer.
- With no answer, it asks once more. The first reply and a short reminder are added to the conversation.
- A refusal, a cut-off reply or an error is not asked again here. The caller keeps its own rule for those. No caller makes more than two calls in all.
- The second call obeys the caller's spending limit, and its cost is counted.
- `runlore_model_answers_total{call, result}` counts `tool`, `json`, `second_ask` and `none`.
- `CompletionRequest.ToolChoice` is deleted, so nothing can force a tool again.

The investigation itself is a conversation, so its end differs:

- When RunLore wants the conclusion, at the last step or at the spending limit, it adds a message that asks for `submit_findings`. **The list of tools does not change**, because the newest Claude models reject a changed list.
- From then on, any other tool call is answered with "not run: submit your findings", and is not run.
- A JSON reply with the findings is accepted as `submit_findings`.
- With no findings, it asks once more, then delivers an inconclusive result. The spending limit can be passed by that one request at most.

### 2. Replies that go wrong

- An empty turn is never sent back as empty. The history gets a short placeholder, and each client skips what is still empty.
- An error inside a stream is an error, with its message. `[DONE]` alone, with no text, no tool call and no end reason, is an error too.
- A prompt that Gemini blocks is a refusal. It is delivered as one, and not retried.
- `model_context_window_exceeded` counts as a cut-off reply.
- `max_completion_tokens` replaces `max_tokens` when the address is OpenAI's own. Other servers keep `max_tokens`.
- A tool that panics gives an error result, and the investigation goes on.
- A confidence above 1 is invalid. It is not read as certainty.

### 3. Thinking and a shortened history

When RunLore shortens the history, the Anthropic client removes every thinking block that came before. The vendor allows a conversation without them, and thinking produced later is kept. Gemini's signatures are not touched, because that model needs them.

`effort: xhigh` is accepted for Anthropic.

### 4. Mistral

`provider: mistral` uses the OpenAI-compatible client with Mistral's address by default, and is reported under its own name. `effort` is refused for it. It gets a docs page and a line in the README.

### 5. Settings

- One table in `internal/config` lists every setting that has fixed values or a range, with its accepted values. `Load` checks it and reports every mistake at once.
- `model.provider` accepts `openai`, `anthropic`, `gemini` and `mistral`. Another name with a `base_url` worked by accident until now. The error says to write `openai`.
- The chart's `values.schema.json` holds the same rules, and refuses unknown names under `config`. It is generated from the Go types and the table, and a test fails when the file is out of date. A setting whose shape the generator does not know gets no rule, never a wrong one.
- What a schema cannot express stays an error at start: two settings that contradict each other, or a missing secret.
- `lore config check --config <file>` loads the file, prints every error and every start-up warning, and exits with 1 on an error. A missing environment variable is a note, not an error, so it works in CI.
- `actions.require_approval`, `github_app.private_key_ref` and `telemetry.otlp_endpoint` are removed. Using one is an error that says what to use instead.

### 6. The chart

- **Network rule.** In the default mode, the chart reads the addresses under `config` and opens their ports, to any destination, as for 443 today. In strict mode the install notes list the ports to allow. A test fails when a new address setting is neither read by the chart nor listed as not needing it. The docs say that the rule applies to the pod's port, which can differ from the Service's.
- **Volume.** The PVC is kept by `helm uninstall`, and by a switch to a StatefulSet. `fsGroup: 65532` is the default, with a note for OpenShift, which sets its own.
- **CronJob.** The template is removed. Enabling it is an error that names `config.curate.sweeps`.
- **Slack in the full profile.** The recipe has the signing secret, and says that `approver_ids` is needed for approvals. RunLore warns at start when a button is enabled and its secret is empty.

### 7. A paused cause

Before a known answer is reviewed, RunLore also reads the object that manages the workload, and the object the entry names: whether Flux suspended it, whether Crossplane paused it, and how many replicas it wants. An event from a pod that is gone or terminating is marked as such.

### 8. Eval

- A test fails when a tool belongs to no source group.
- The recorded and live cases use an alert title, not the case name.
- A judge error leaves the run ungraded, and the report counts it apart.
- The cleanup of a live case runs even when the campaign is stopped.
- The report of the paid test adds, per kind of answer, how often the model used the tool, replied in JSON, needed a second request, or gave no answer.

## Proof

The owner runs the 17 recorded incidents, 5 times each, on GLM 5.2. Before that run, the thresholds are fixed:

| Measure | Pass |
|---|---|
| Findings submitted | at least 98 % of the runs |
| Reviews answered | at least 95 % |
| Second requests | at most 20 % |
| Confidence rules | the three conditions of [spec D](2026-12-27-trusted-evidence-design.md), section 8 |

If the answers fail, forcing comes back only for models where it is known to work, and the owner decides again. If only the confidence fails, `investigation.confidence` stays `model`.

## Left out

- The price of cache writes, which makes the cost of Claude models read slightly low.
- JSON Schema features that Gemini does not accept in tools from MCP servers.
- #589: the docs already say that the review always runs. It gets closed with that explanation.
- Splitting `configuration.md` and `loop.go`.

## Tests that must exist

Every "tested" row of the problem table becomes a regression test that fails on `9ab237a`. No test and no code path sends a forced tool choice.
