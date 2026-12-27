# Design: never lose an incident

- **Date:** 2026-12-27
- **Status:** Approved (grilled 2026-12-27), implemented. The platform settings follow the release
- **Owner:** Smaine Kahlouch
- **Follows:** [KB identity and recall](2026-12-26-kb-identity-and-recall-design.md) (spec A) and [KB backlog upkeep](2026-12-26-kb-backlog-upkeep-design.md) (spec B). Decision numbers continue from them.
- **Touches:** `internal/investigate`, `internal/coalesce`, `internal/source`, `internal/trigger`, `internal/notify`, `internal/outcome`, `internal/ratelimit`, `internal/app`, `internal/config`

## Problem

Each case was reproduced with a test on `4a0c3ea`, the code released as 0.21.0.

| Case | Result today |
|---|---|
| Three critical alerts of one group arrive, then the first resolves while it waits | The other two are never investigated |
| A critical alert fires, resolves while it waits, then fires again (`dedup.window: 30m`) | Ignored until the window ends and Alertmanager repeats it |
| The model keeps failing | No limit on retries: 11 runs in 6 seconds |
| Slack answers 429 once | One attempt. The finding never reaches Slack |
| The hourly limit is reached | Dropped almost at once. Only a log line and a metric say so |
| The pod restarts | Waiting alerts are gone until Alertmanager repeats them |
| The ledger's checkpoint line passes 1 MiB (30,000 different triggers in the test) | `serve` refuses to start |

An investigation that is already running is never cancelled. That stays true.

## Decisions

| # | Decision | Choice | Why |
|---|---|---|---|
| **Q45** | RunLore gives up on an alert | **One short "Not investigated" message**, at most one per alert and per hour, grouped when many are dropped | Silence looks as if RunLore never saw the alert |
| **Q46** | The model fails | **4 tries**: at once, then after 1, 5 and 15 more minutes | Rides out short outages for at most 4 partial investigations |
| **Q47** | A waiting alert resolves | **Drop it, then look at the rest of its group.** If it comes back, it is new | A recovered alert still costs nothing |
| **Q48** | A finding cannot be delivered | **Keep trying for an hour**, in memory. A message may rarely appear twice | A second state file is not worth it |
| **Q49** | RunLore restarts | **Ask Alertmanager what is firing** and investigate what has no answer | No state to store, and it also catches alerts sent while RunLore was down |
| **Q50** | The ledger cannot be read | **Set it aside, start empty, say so** | Alerts must be investigated even without memory |
| **Q51** | The hourly limit is reached | **Wait for a slot, critical first**, then give up after an hour | The cost stays capped |
| **Q52** | Old triggers | **Forgotten after 6 months** without being seen | Twice the 90 days of a closed draft |
| **Q53** | Delivery | One PR per part, docs and website in the same PR. The owner merges | |

## Design

### 1. The queue

The workqueue is replaced by a small scheduler with the same public methods.

- One investigation at a time, as today. The next one is the oldest ready critical alert, else the oldest ready alert.
- A failed try sets the earliest time of the next one. The fourth failure, or an error marked permanent, ends in giving up.
- A new firing of a waiting alert replaces its content. It resets neither the tries nor the waiting time.
- A try cut short because RunLore stops or loses leadership does not count.
- When no slot is free, ready alerts wait. One that has waited `investigation.rate_limit.max_wait` (default `1h`) is given up. That limit applies only while the hourly cap is what blocks it: an alert waiting behind another investigation is never given up.
- `rate_limit.max_requeues` is still accepted, does nothing, and logs a warning. `max_wait: 0` gives up at once, as before.

### 2. A waiting alert resolves

When a resolved alert drops a waiting investigation, or a held one:

1. its fingerprint leaves the dedup window, so a return is new;
2. its group's cooldown ends;
3. the alerts the coalescer had set aside for that group, and that have not resolved, are submitted again.

The coalescer keeps at most 20 set-aside alerts per group, for two hours: an investigation can wait longer than the cooldown, for its next try or for a slot. An alert that resolves leaves that list. When RunLore gives up on an alert, step 2 applies but not step 3: the others would meet the same failure.

### 3. The "Not investigated" message

`providers.MissedNotifier` is an optional capability, implemented for Slack and Matrix. Each renders and escapes the text itself, because alert names are untrusted.

> ⚠️ Not investigated: **PodDown** (apps/web), because the model did not answer after 4 tries.

- Alerts given up within the same minute share one message: the first five by name, then "and N more".
- The same trigger is reported at most once per hour.
- Three reasons exist: the model failed after 4 tries, the model refused the request, no free slot for an hour.
- `runlore_investigations_dropped_total` still counts each one.

### 4. Delivery

- The first attempt is made at once, as today. If it fails in a way that can pass (network error, 429, 5xx, or Slack's `ratelimited`, `internal_error`, `service_unavailable`, `fatal_error`), a background task tries again after 5 s, 30 s, 2 min, then every 5 min, for `notify.retry_for` (default `1h`; `0` means one attempt). A `Retry-After` longer than the next wait is respected.
- Each destination is retried alone, so a working one never gets the message twice.
- Slack posts a summary, then details in its thread. Only the summary is retried: posting it again because the details failed would duplicate it.
- At most 100 messages wait. Beyond that the oldest is abandoned and logged.
- At shutdown each waiting message gets one last attempt.
- `runlore_deliveries_abandoned_total` counts what never arrived.

### 5. Restart

When a replica starts leading, it asks Alertmanager for active alerts that are neither silenced nor inhibited, and sends them through the normal pipeline: policy, dedup, coalescing, hourly limit.

- An alert is skipped when the ledger holds a look at the same trigger made after the alert started firing.
- `sources.alertmanager.url` gives the address. When it is empty, `factory.verify.alertmanager_url` is used. With neither, nothing happens and one log line says so.
- `sources.alertmanager.receiver` limits the question to one receiver, so that alerts the operator never routes to RunLore are not picked up.
- If Alertmanager does not answer, RunLore tries 5 times, a minute apart, then logs a warning.
- Flux and Argo CD failures need nothing: their watchers list what is failing at start.
- PagerDuty, Grafana and custom webhooks are not covered.

### 6. The ledger

- Lines of any length are read.
- When the file cannot be read after 3 tries, or when it is not empty and none of its lines is valid, it is renamed `<name>.unreadable-<time>`. RunLore starts empty and posts one line. The three newest such files are kept.
- If the rename fails too, RunLore runs without a ledger and logs an error.
- `lore curate` and the other commands still fail on an unreadable ledger. They never rename it.
- `outcome.forget_after` (default `4320h`, `0` for never) drops a trigger's count, votes, silence, confirmations and open incidents once it has not been seen for that long. Statistics about KB entries are kept.

An older binary cannot read a line over 1 MiB. Going back to 0.21 with such a file means setting it aside by hand.

## Left out

- Saving waiting alerts or undelivered messages to disk.
- A free recall or a suppressed repeat still uses an hourly slot.
- An alert on abandoned deliveries in the platform repository.

## Tests that must exist

Every row of the problem table becomes a regression test that fails on `4a0c3ea`. Time is injected: no test sleeps for real minutes.
