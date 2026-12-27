# Never Lose an Incident Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every alert RunLore accepts is investigated, or people are told that it was not.

**Architecture:** The client-go workqueue is replaced by a small scheduler that knows retries, priority and the hourly cap. The pipeline and the coalescer release what they set aside when a waiting alert resolves. Failed deliveries are retried in the background. At the start of a leadership term, RunLore reads the firing alerts from Alertmanager. The ledger reads lines of any length and is set aside when it cannot be read.

**Tech Stack:** Go 1.26, `log/slog`, OpenTelemetry metrics, `httptest`, the Alertmanager v2 API.

**Spec:** [`docs/superpowers/specs/2026-12-27-never-lose-an-incident-design.md`](../specs/2026-12-27-never-lose-an-incident-design.md)

## Global Constraints

- One task is one branch and one PR. Agents never push, open PRs or merge: they commit locally and report.
- An investigation that is running is never cancelled, except by shutdown or lost leadership.
- A config that loads today must still load. `rate_limit.max_requeues` stays accepted.
- New durations are pointers (`*Duration`), so that an explicit `0` differs from "not set".
- Alert text is untrusted. Escape it in every message, and pass it through `redact.Secrets` before it leaves the process.
- Tests inject the clock. No test sleeps longer than 500 ms, and `go test -race` passes on every package a task touches.
- Each task updates the pages of `website/content/docs` that describe what it changes, `deploy/helm/runlore/values.yaml` comments included. Task C6 alone edits `operations/upgrade-uninstall.md`.
- TDD: write the failing test first and see it fail. Wrap errors with `%w`. Exported symbols carry doc comments. New files start with `// SPDX-License-Identifier: Apache-2.0`.
- Quality gate before every commit: `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`. If `hack/lint.sh` picks up golangci-lint v1 on this machine, run `PATH=/usr/bin:$PATH hack/lint.sh`. Two gosec G602 findings in `internal/httpx/client.go:54-55` predate this work.
- Never run a command with `HOME=...` or `env -i`. Go commands need an empty `GOROOT=` in front. Never co-author commits. Commit messages are in English.

## Order

| Wave | Tasks | Needs |
|---|---|---|
| 1 | C1 ledger, C2 delivery, C3 queue, C5 restart | nothing |
| 2 | C4 resolved alerts | C3 |
| 3 | C6 message and upgrade notes | C2, C3, C4 |
| after the release | C7 platform settings | a released version |

---

### Task C1: A ledger that never stops RunLore

**Files:**
- Create: `internal/outcome/setaside.go`, `internal/outcome/setaside_test.go`, `internal/outcome/forget.go`, `internal/outcome/forget_test.go`
- Modify: `internal/outcome/ledger.go` (`readEvents`, `loadLocked`, `compactLocked`), `internal/config/config_catalog.go`, `internal/config/load.go`, `internal/app/serve.go`, `website/content/docs/configuration/configuration.md`, `website/content/docs/operations/troubleshooting.md`

**Interfaces:**
- Produces:

```go
// OpenOrSetAside opens the ledger like NewWithMaxEvents. When the file cannot be read after
// three tries, or holds no valid line at all, it is renamed and an empty ledger is opened.
// aside is the new name, empty when nothing was moved. When the rename fails, the returned
// ledger is disabled and err says why: the caller logs it and goes on.
func OpenOrSetAside(path string, maxEvents int, forgetAfter time.Duration) (l *Ledger, aside string, err error)
```

- Config: `outcome.forget_after` (`*Duration`), default `4320h`, `0` keeps everything.

- [ ] **Step 1: Write the failing tests**

| Test | Setup | Expect |
|---|---|---|
| `TestLedgerReadsALineOverOneMiB` | 30,000 opens with distinct triggers, `maxEvents` 5000, open twice | the second open succeeds and `Recurrence` of the first trigger has `Count` 1 |
| `TestSetAsideAllCorrupt` | a file of three garbage lines | renamed, `aside` set, the ledger is empty and `Open` then works |
| `TestSetAsideUnreadable` | the path is a directory holding one file | renamed, the ledger works |
| `TestSomeCorruptLinesAreSkipped` | one garbage line, two valid | nothing renamed, both events loaded |
| `TestEmptyFileIsNotSetAside` | an empty file | nothing renamed |
| `TestSetAsideKeepsThree` | five earlier `.unreadable-*` files | the three newest remain |
| `TestSetAsideRenameFails` | parent directory `0o500`, skipped when running as root | disabled ledger and an error |
| `TestForgetAfter` | trigger A last seen 200 days ago with a vote, a silence, a confirmation and an open incident; trigger B seen yesterday; a recall statistic on entry `x.md` | A is gone everywhere, B is intact, the statistic of `x.md` is unchanged |
| `TestForgetSurvivesReload` | the same file, opened twice | same state both times |
| `TestForgetZeroKeepsAll` | `forgetAfter` 0 | A is kept |

- [ ] **Step 2: Run them and see them fail**

Run: `GOROOT= go test ./internal/outcome -run 'OverOneMiB|SetAside|Forget|Corrupt|EmptyFile' -v`

- [ ] **Step 3: Read lines of any length**

In `readEvents`, replace the scanner with:

```go
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var e Event
			if json.Unmarshal(line, &e) != nil {
				corrupt++
			} else {
				events = append(events, e)
			}
		}
		if errors.Is(err, io.EOF) {
			return events, corrupt, nil
		}
		if err != nil {
			return events, corrupt, err
		}
	}
```

- [ ] **Step 4: Set the file aside**

`OpenOrSetAside` tries `NewWithMaxEvents` three times, one second apart (a package variable, so that tests set it to zero). "No valid line at all" means the load returned no event and counted at least one corrupt line. The new name is `<path>.unreadable-<UTC time as 20060102T150405Z>`. Only this function renames: `New` and `NewWithMaxEvents` behave as today, so `lore curate` still fails.

- [ ] **Step 5: Forget old triggers**

`forgetLocked(now time.Time)` runs at the end of `loadLocked`, before the compaction, and on the scratch ledger in `compactLocked`. A trigger is old when `triggerAgg.last` is before `now - forgetAfter` and no silence on it is still running. Drop it from `byTrigger`, `votes` (keys start with `trigger + "\x00"`), `silences` and `triggerConfirms`. Drop incidents of the same age from `open` and `pendingOpens`. Never touch `agg`: a vote already counted for an entry stays counted.

- [ ] **Step 6: Wire it**

`serve.go` calls `OpenOrSetAside`. A non-nil error is logged at Error and does not stop the start. When `aside` is not empty, log at Error, and once the notifier exists call `notifier.DeliverLine(ctx, "RunLore could not read its memory (past findings, votes, silences). It set the file aside and started empty.")`. Every feature that already tests `ledger.Enabled()` turns off by itself with a disabled ledger: add a test that `serve`'s wiring accepts one.

- [ ] **Step 7: Docs, gate, commit**

Document `outcome.forget_after`, and add a troubleshooting row for the set-aside file: what it means and how to restore it. Commit: `fix(outcome): start even when the ledger cannot be read, and forget old triggers`.

---

### Task C2: Deliver for up to an hour

**Files:**
- Create: `internal/providers/transient.go` with its test, `internal/notify/retry.go`, `internal/notify/retry_test.go`, `internal/notify/missed.go`, `internal/notify/missed_test.go`
- Modify: `internal/notify/{slack.go,matrix.go}`, `internal/notify/webhook/webhook.go`, `internal/notify/templated/templated.go`, `internal/providers/providers_forge.go`, `internal/config/config_notify.go`, `internal/config/load.go`, `internal/app/{notify.go,serve.go}`, `internal/telemetry/metrics.go`, `website/content/docs/configuration/configuration.md`, `website/content/docs/operations/{troubleshooting.md,observability.md}`

**Interfaces:**
- Produces:

```go
// Transient marks err as a failure that may pass. after is the wait the server asked for,
// zero when it asked for none.
func Transient(err error, after time.Duration) error

// IsTransient reports whether err carries that mark, and the wait.
func IsTransient(err error) (after time.Duration, ok bool)

// Missed is a group of alerts RunLore gave up on.
type Missed struct {
	Alerts []MissedAlert // at most five
	More   int           // how many others
}

// MissedAlert is one of them. Title and Resource are untrusted alert text.
type MissedAlert struct{ Title, Resource, Reason string }

// MissedNotifier is the optional capability of saying that alerts were not investigated.
type MissedNotifier interface {
	DeliverMissed(ctx context.Context, m Missed) error
}

// RetryFor makes m try a failed delivery again for up to d. Zero means one attempt.
func (m *Multi) RetryFor(d time.Duration, metrics *telemetry.Metrics)

// Drain gives every waiting delivery one last attempt, within ctx.
func (m *Multi) Drain(ctx context.Context)
```

- Config: `notify.retry_for` (`*Duration`), default `1h`.
- Metric: `runlore_deliveries_abandoned_total`.

- [ ] **Step 1: Write the failing tests**

| Test | Expect |
|---|---|
| `TestSlack429IsRetried` | one 429, then healthy: two requests, one message |
| `TestRetryAfterIsRespected` | `Retry-After: 60` after the first failure: the next try is 60 s later, not 5 |
| `TestOnlyTheFailingSinkIsRetried` | two sinks, one failing: the healthy one gets one message |
| `TestSlackDetailFailureIsNotRetried` | the summary succeeds and the thread fails: the summary is posted once |
| `TestPermanentIsNotRetried` | 404, and `{"ok":false,"error":"not_in_channel"}`: one request |
| `TestSlackTransientOKFalse` | `{"ok":false,"error":"ratelimited"}` is retried |
| `TestGivesUpAfterAnHour` | the last try is at or before one hour, and the metric is 1 |
| `TestAtMost100Waiting` | 101 failures: the oldest is abandoned and counted |
| `TestDrainTriesOnce` | a waiting message is sent during `Drain`, and `Drain` returns when ctx ends |
| `TestMissedIsEscaped` | a title `<!channel> *x*` pings nobody on Slack, and `<b>` is escaped on Matrix |
| `TestMissedGroupsRest` | `More: 7` renders "and 7 more" |

- [ ] **Step 2: Run them and see them fail**

Run: `GOROOT= go test ./internal/notify/... ./internal/providers -run 'Retr|Sink|Permanent|OKFalse|GivesUp|Waiting|Drain|Missed|Transient' -v`

- [ ] **Step 3: Mark what may pass**

In each `post`/`send`: a transport error, a 429 and a 5xx become `providers.Transient(err, retryAfter(resp))`. Keep `httpx.SanitizeURLError` on the incoming webhook: its URL is a secret. `retryAfter` reads `Retry-After` in seconds, capped at 10 minutes. For the bot, these `error` values are transient too: `ratelimited`, `internal_error`, `service_unavailable`, `fatal_error`. In `SlackBot.Deliver`, a failed detail post is returned without the mark (`%v`, not `%w`), because the summary already landed.

- [ ] **Step 4: Retry in the background**

```go
// retryWaits is the pause before each new try; the last one repeats.
var retryWaits = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}
```

`Multi.Deliver` and `Multi.DeliverMissed` make the first attempt themselves and return its error, as today. When the error is transient and `RetryFor` is above zero, they start one goroutine per failed sink. It waits the longer of the schedule and the server's wait, stops at the first success or non-transient error, and abandons once the next try would come after `RetryFor`. It never uses the caller's context, which may end. A success is logged at Info with the number of tries, and an abandon at Error with the title. `Multi` holds the waiting deliveries in a slice under a mutex, together with an injectable `after func(time.Duration) <-chan time.Time`.

- [ ] **Step 5: Wire it**

`BuildNotifier` calls `RetryFor(cfg.Notify.RetryFor.Std(), metrics)`. `serve`'s shutdown calls `notifier.Drain(dctx)` after `queue.Drain(dctx)`, because the last investigation may have just failed to deliver. The log line in `onInvestigationComplete` says "will be retried" when that is so.

- [ ] **Step 6: Docs, gate, commit**

Correct the troubleshooting page, which says the fan-out is best effort. Commit: `feat(notify): keep trying to deliver a finding for an hour`.

---

### Task C3: A queue that waits, and gives up in the open

**Files:**
- Create: `internal/investigate/queue.go` (the `Queue` type moves there from `investigate.go`), `internal/investigate/queue_schedule_test.go`
- Modify: `internal/investigate/investigate.go`, `internal/investigate/queue_{cancel,ratelimit}_test.go`, `internal/ratelimit/ratelimit.go` and its test, `internal/config/config_model.go`, `internal/config/load.go`, `internal/app/serve.go`, `deploy/helm/runlore/values.yaml`, `website/content/docs/configuration/configuration.md`, `website/content/docs/operations/{troubleshooting.md,observability.md}`

**Interfaces:**
- Produces:

```go
// GiveUp says why an accepted request will not be investigated.
type GiveUp string

const (
	GaveUpModelFailed GiveUp = "model_failed" // every try failed
	GaveUpRefused     GiveUp = "refused"      // a permanent error
	GaveUpNoSlot      GiveUp = "no_slot"      // the hourly cap left no slot in time
)

// OnGiveUp is called, outside the queue's lock, for each request given up. Set it before Run.
// (field of Queue)
OnGiveUp func(ctx context.Context, r Request, why GiveUp)

// ConfigureRateLimit installs the hourly cap. maxWait bounds how long a request waits for a slot.
func (q *Queue) ConfigureRateLimit(starts *ratelimit.Window, maxWait time.Duration, m *telemetry.Metrics)

// NextFree returns how long until the window has room; zero when it has some now.
func (w *Window) NextFree() time.Duration
```

- Unchanged: `NewQueue`, `Enqueue`, `CancelByFingerprint`, `Run`, `Drain`.
- Config: `investigation.rate_limit.max_wait` (`*Duration`), default `1h`.

- [ ] **Step 1: Write the failing tests**

They call `q.step(ctx)`, one scheduling decision, with an injected `q.now`.

| Test | Expect |
|---|---|
| `TestFourTriesThenGiveUp` | an always failing investigator runs at 0, 1, 6 and 21 min, then `OnGiveUp(GaveUpModelFailed)` once |
| `TestPermanentGivesUpAtOnce` | one run, `GaveUpRefused` |
| `TestCriticalFirst` | a warning queued first, then a critical, with no free slot: once a slot frees, the critical runs |
| `TestWaitsForASlot` | cap 1 per hour, two requests: the second runs when the first leaves the window, nothing is given up |
| `TestNoSlotGivesUpAfterMaxWait` | cap full for longer than `maxWait`: `GaveUpNoSlot` once |
| `TestBusyWorkerNeverGivesUp` | no cap, waiting two hours behind another: it runs |
| `TestMaxWaitZero` | cap full and `maxWait` 0: given up at the first step |
| `TestRefireKeepsTheBackoff` | after one failure, the same alert arrives again: not run before 1 min, and run with the new content |
| `TestRefireWhileRunningRunsAgain` | a new firing during a run: one more run, tries back to zero |
| `TestLostLeadershipDoesNotCount` | ctx cancelled during a run: the request stays, tries unchanged, and the next `Run` picks it up |
| `TestResolvedDuringBackoffIsDropped` | `CancelByFingerprint` returns true while it waits for its next try |
| `TestDrainLetsTheRunningOneFinish` | the existing drain tests pass unchanged |
| `TestNextFree` | zero with room; else the time until the oldest entry leaves |

Rewrite `queue_ratelimit_test.go` and `queue_cancel_test.go` on `step`. Keep what each test proves.

- [ ] **Step 2: Run them and see them fail**

Run: `GOROOT= go test ./internal/investigate ./internal/ratelimit -run 'Queue|Tries|Permanent|Critical|Slot|Busy|MaxWait|Refire|Leadership|Backoff|Drain|NextFree' -v`

- [ ] **Step 3: Write the scheduler**

```go
// retryWaits is the pause before each new try of a failed investigation: four tries in all.
var retryWaits = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// item is one waiting request.
type item struct {
	req        Request
	seq        uint64    // changes when a new firing replaces req
	readySince time.Time // when it could first have started: the start of its wait for a slot
	notBefore  time.Time // set by a failed try
	tries      int
	throttled  bool // already counted as throttled
}

// step makes one decision: start the next request, give up those that waited too long for a
// slot, or do nothing. It returns how long Run may sleep; negative means until woken.
func (q *Queue) step(ctx context.Context) time.Duration {
	now := q.now()
	q.mu.Lock()
	k, it, wait := q.nextLocked(now)
	if it == nil {
		q.mu.Unlock()
		return wait
	}
	if q.starts != nil && !q.starts.Allow() {
		late, wait := q.blockedLocked(ctx, now)
		q.mu.Unlock()
		q.maybeNotifyThrottle()
		for _, r := range late {
			q.giveUp(ctx, r, GaveUpNoSlot, nil)
		}
		return wait
	}
	q.inflight[k] = struct{}{}
	req, seq := it.req, it.seq
	q.mu.Unlock()

	if q.metrics != nil {
		q.metrics.InvestigationsStarted.Add(ctx, 1)
	}
	err := q.inv.Investigate(ctx, req)
	q.finish(ctx, k, seq, err)
	return 0
}
```

- `nextLocked` skips items whose `notBefore` is in the future. Among the others it takes a critical one before the rest, then the smallest `readySince`, then the smallest `seq`. With none ready it returns the time until the nearest `notBefore`, or a negative duration when the map is empty.
- `blockedLocked` counts each ready item once in `InvestigationsThrottled`, removes and returns those with `now - readySince >= maxWait`, and returns the shorter of `starts.NextFree()` and the time until the next one expires, never below 10 ms.
- `finish`, under the lock, clears `inflight`, then:

| Case | Action |
|---|---|
| `ctx.Err() != nil` | keep the item as it is |
| success, same `seq` | remove it |
| success, newer `seq` | `tries = 0`, `readySince = now`, `notBefore` zero |
| permanent error | remove it, give up with `GaveUpRefused` |
| other error, fewer than 4 tries | `tries++`, `notBefore = readySince = now + retryWaits[tries-1]` |
| other error, fourth try | remove it, give up with `GaveUpModelFailed` |

- `Enqueue` on an existing item changes only `req` and `seq`, keeps `byFP` in step, then wakes `Run` through a channel of capacity 1.
- `Run` loops on `step` and sleeps on a timer, the wake channel, the drain channel or `ctx.Done()`. Items survive the end of a term.
- `Drain` closes the drain channel and waits for `Run` to return. A new term makes new channels.
- `giveUp` adds to `InvestigationsDropped`, logs at Error with the reason, then calls `OnGiveUp`.

- [ ] **Step 4: Config**

`max_wait` defaults to `1h`. When `max_requeues` is above zero, `Load`'s caller logs once: `investigation.rate_limit.max_requeues has no effect since 0.22; use max_wait`. Keep the field and its parsing test.

- [ ] **Step 5: Docs, gate with `-race`, commit**

Correct the pages that say a dropped request returns when Alertmanager fires again. Commit: `fix(investigate): bound retries and wait for a slot instead of dropping`.

---

### Task C4: A resolved alert no longer hides the others

**Files:**
- Modify: `internal/trigger/dedup.go`, `internal/source/{pipeline.go,debounce.go}`, `internal/coalesce/coalescer.go`, `internal/app/serve.go`, with their tests; `website/content/docs/concepts/design.md`, `website/content/docs/configuration/configuration.md`

**Interfaces:**
- Consumes: `investigate.Queue.CancelByFingerprint`, `Queue.OnGiveUp` (C3).
- Produces:

```go
// Forget drops key, so that its next event is new.
func (d *Deduper) Forget(key string)

// Cancel drops the hold on fingerprint and reports whether there was one.
func (d *incidentDebouncer) Cancel(fingerprint string) bool

// Resolved tells the coalescer that an alert resolved. With dropped, its waiting investigation
// was cancelled: the group's cooldown ends and the alerts set aside for it are added again.
func (c *Coalescer) Resolved(fingerprint string, dropped bool)

// Release ends the cooldown of the groups that fingerprints started, without adding anything.
func (c *Coalescer) Release(fingerprints []string)
```

- [ ] **Step 1: Write the failing tests**

| Test | Expect |
|---|---|
| `TestStormSurvivesOneResolve` | criticals a, b, c of one group, then a resolves while it waits: one investigation runs, for b or c |
| `TestStormAllResolved` | a, b and c resolve in one webhook: nothing runs |
| `TestFlapThenStays` | `dedup.window: 30m`, fire, resolve, fire: one investigation runs |
| `TestHeldFlapThenStays` | the same with a warning held by the debounce |
| `TestResolveAfterAnswerStaysDeduplicated` | the investigation ran, then resolve and fire within 30 min: no second one |
| `TestSetAsideIsBounded` | 30 suppressed alerts: 20 kept |
| `TestReleaseAddsNothing` | after `Release`, the next alert of the group is flushed, and the set-aside ones are not |
| `TestCancelOff` | `cancel_queued_on_resolve: false`: no change |

The first three go through the real `Pipeline`, `Coalescer` and `Queue`.

- [ ] **Step 2: Run them and see them fail**

Run: `GOROOT= go test ./internal/source ./internal/coalesce ./internal/trigger -run 'Storm|Flap|Resolve|SetAside|Release|CancelOff' -v`

- [ ] **Step 3: Implement**

`cooldown` gains `started map[string]struct{}`, the fingerprints of the flushed batch, and `aside []investigate.Request`, at most 20, one per fingerprint, newest content kept. `Add` appends to `aside` where it suppresses. `Resolved` removes the fingerprint from every `aside`. With `dropped`, it deletes the cooldown that `started` it and, after unlocking, calls `Add` for each request set aside.

In `Pipeline.Ingest`:

```go
	held := p.debounce.Cancel(r.Fingerprint)
	dropped := false
	if p.cancel != nil && p.cfg.Triggers.Incidents.CancelQueuedOnResolveEnabled() {
		dropped = p.cancel.CancelByFingerprint(r.Fingerprint)
		// the metric stays as it is
	}
	if held || dropped {
		p.dedup.Forget(r.Fingerprint) // it was never looked at: a return is new
	}
	if p.group != nil {
		p.group.Resolved(r.Fingerprint, dropped)
	}
```

`WithGroup(g interface{ Resolved(string, bool) })` follows `WithCanceller`. `serve` passes the coalescer only when it exists, through a nil-checked variable, and sets `queue.OnGiveUp` to call `cz.Release(r.Fingerprints)`.

- [ ] **Step 4: Docs, gate with `-race`, commit**

Commit: `fix(source): keep looking at a group when one of its alerts resolves`.

---

### Task C5: Pick up after a restart

**Files:**
- Create: `internal/source/alertmanager/firing.go`, `internal/source/alertmanager/firing_test.go`, `internal/app/catchup.go`, `internal/app/catchup_test.go`
- Modify: `internal/source/alertmanager/alertmanager.go`, `internal/app/serve.go`, `internal/config` (validation), `deploy/helm/runlore/values.yaml`, `website/content/docs/integrations` (Alertmanager page), `website/content/docs/configuration/configuration.md`, `website/content/docs/operations/troubleshooting.md`

**Interfaces:**
- Consumes: `source.Pipeline.Ingest`, `outcome.Ledger.Recurrence`, `httpx.SecureClient`.
- Produces:

```go
// Config is the sources.alertmanager block. Both fields are optional.
type Config struct {
	URL      string `yaml:"url"`      // Alertmanager's base URL, read when RunLore starts leading
	Receiver string `yaml:"receiver"` // ask only for alerts routed to this receiver
}

// Firing returns the alerts that are active, not silenced and not inhibited. A transport
// error, a status other than 200 and a malformed body are errors: never an empty list.
func Firing(ctx context.Context, hc *http.Client, baseURL, receiver string) ([]investigate.Request, error)

// catchUp sends the firing alerts nobody has looked at through the pipeline.
func catchUp(ctx context.Context, firing func(context.Context) ([]investigate.Request, error),
	stats investigate.RecurrenceStats, pipe *source.Pipeline, wait time.Duration, log *slog.Logger)
```

- [ ] **Step 1: Write the failing tests**

| Test | Expect |
|---|---|
| `TestFiringMatchesTheWebhook` | the same alert, from the webhook and from the API, gives the same `Request` except `GroupKey` |
| `TestFiringQuery` | `active=true`, `silenced=false`, `inhibited=false`, and `receiver=^runlore$` with the name quoted for a regexp |
| `TestFiringErrors` | 500, HTML, and a closed connection are errors |
| `TestCatchUpSkipsAnswered` | last look after `startsAt`: skipped. Before it, or none: submitted |
| `TestCatchUpWithoutTriggerKey` | submitted |
| `TestCatchUpRetries` | two failures, then an answer: submitted once |
| `TestCatchUpGivesUp` | five failures: one Warn, no panic |
| `TestCatchUpStopsWithLeadership` | ctx cancelled between tries: returns |
| `TestCatchUpHonoursThePolicy` | a warning with a policy of `critical` is not submitted |
| `TestURLFallsBackToFactory` | empty `url` and `factory.verify.alertmanager_url` set: that one is used |
| `TestURLValidation` | `ftp://x` is refused at load; `alertmanager: {}` still loads |

- [ ] **Step 2: Run them and see them fail**

Run: `GOROOT= go test ./internal/source/alertmanager ./internal/app -run 'Firing|CatchUp|URL' -v`

- [ ] **Step 3: Implement**

Move the construction of a `Request` out of `Decode` into `requestFrom(a amAlert, groupKey string)`, used by both. Read at most 16 MiB. `serve` starts `catchUp` in a goroutine inside `startWork`, after the ledger's reload and after `queue.Run`, with a one-minute wait between tries. It logs once: `caught up with Alertmanager`, with `firing`, `already_answered` and `submitted`.

- [ ] **Step 4: Docs, gate, commit**

Say what is not covered: PagerDuty, Grafana and custom webhooks. Commit: `feat(alertmanager): pick up firing alerts when RunLore starts`.

---

### Task C6: Say what was not investigated

**Files:**
- Create: `internal/app/missed.go`, `internal/app/missed_test.go`, `internal/app/lost_incident_test.go`
- Modify: `internal/app/serve.go`, `website/content/docs/operations/{upgrade-uninstall.md,troubleshooting.md}`, `website/content/docs/concepts/design.md`, `README.md`, `ROADMAP.md`, the status line of the spec

**Interfaces:**
- Consumes: `Queue.OnGiveUp` (C3), `Coalescer.Release` (C4), `providers.MissedNotifier` (C2).
- Produces:

```go
// missedReporter groups the requests given up within a minute into one message, and reports a
// trigger at most once per hour.
type missedReporter struct { /* sink, clock, mutex, waiting, last report per trigger */ }

func (m *missedReporter) Add(r investigate.Request, why investigate.GiveUp)

// Drain sends what is waiting, within ctx.
func (m *missedReporter) Drain(ctx context.Context)
```

- [ ] **Step 1: Write the failing tests**

| Test | Expect |
|---|---|
| `TestOneMessagePerMinute` | eight different alerts at once: one message, five names, `More: 3` |
| `TestSameTriggerOncePerHour` | the same trigger at 0, 30 and 61 min: two messages |
| `TestReasons` | each `GiveUp` value has its own plain sentence, none is empty |
| `TestSecretsAreRedacted` | a title holding a token is redacted |
| `TestLastReportsArePruned` | 10,000 triggers over two hours: the map keeps only the last hour |
| `TestDrainSends` | a waiting group is sent at shutdown |
| `TestModelDownIsReported` | end to end with a fake Slack and a model that answers 503: four tries, then one message |

- [ ] **Step 2: Run them and see them fail**

Run: `GOROOT= go test ./internal/app -run 'Missed|OneMessage|SameTrigger|Reasons|Redacted|Pruned|DrainSends|ModelDown' -v`

- [ ] **Step 3: Implement and wire**

Reasons, verbatim:

| Value | Text |
|---|---|
| `model_failed` | the model did not answer after 4 tries |
| `refused` | the model refused the request |
| `no_slot` | the hourly limit left no free slot in time |

`queue.OnGiveUp` calls `cz.Release` when there is a coalescer, then `missed.Add`. At shutdown, drain the reporter after the queue and before the notifier.

- [ ] **Step 4: Upgrade notes**

Add "Changes in 0.22.0" to the upgrade page: the message, the 4 tries, the wait for a slot, the hour of delivery, the check with Alertmanager at start, the set-aside ledger, `forget_after`, and that `max_requeues` has no effect. Say that a ledger with a line over 1 MiB cannot be read by 0.21.

- [ ] **Step 5: Gate with `-race`, commit**

Commit: `feat(notify): say which alerts were not investigated`.

---

### Task C7: Platform settings, after the release

- [ ] In `cloud-native-ref`, set `sources.alertmanager.url` and `receiver: runlore`, and move the version pin.
- [ ] Prove it on a cluster: restart RunLore while an unanswered alert fires, and see it picked up; block the model endpoint, and see one "Not investigated" message after about 21 minutes.
