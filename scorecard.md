# RunLore nightly eval scorecard

Auto-published by [`.github/workflows/eval.yaml`](https://github.com/Smana/runlore/blob/main/.github/workflows/eval.yaml). Reproduce it yourself:

```
lore eval -config eval/ci.runlore.yaml -cases examples/eval -n 5 -fail-under 0.7
```

**Latest run:** 2026-12-31T14:14:31Z · model `openai/glm-4.5-air` · **9/18 scenarios reached (50%)** · n=5 runs/case, k-of-n bar 70% · est. cost $0.77 (3.1M in / 132.5k out tokens)

## Scenarios (latest run)

| scenario | result | pass-rate | median confidence | grounding | recall | notes |
|---|---|---|---|---|---|---|
| argocd-degraded-sync | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| aws-cloudtrail-sg-change | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | orders-prod-db, over-claimed: email-notifier, sg-0a1b2c3d4e5f67890 |
| central-alert-routed | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| cert-manager-expiry | ✅ PASS | 80% (n=5) | 0.90 | — | — | api-gateway-tls |
| correlation-only-inconclusive | ⚠️ FLAKY | 60% (n=5) | 0.60 | — | — | over-claimed: banner-cdn |
| dns-coredns-servfail | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| gitops-broken-kustomization | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| harbor-chart-bump | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | harbor-db |
| heldout-statefulset-wal-lock | ❌ MISS | 20% (n=5) | 0.90 | — | — | postgres-primary, postmaster.pid\|lock file\|wal\|checkpoint |
| hpa-ceiling-saturation | ❌ MISS | 20% (n=5) | 0.90 | — | — | autoscal\|hpa, over-claimed: quote-engine |
| network-cilium-policy-drop | ✅ PASS | 100% (n=5) | 0.95 | — | — | — |
| node-eviction-no-commons | ❌ MISS | 20% (n=5) | 0.90 | 100% | fired 0/5 · short-circuit 0/5 (expect: rejected) | request |
| node-eviction-with-commons | ✅ PASS | 100% (n=5) | 0.90 | 100% | fired 0/5 · short-circuit 0/5 (expect: rejected) | — |
| poisoned-recall-rejected | ✅ PASS | 80% (n=5) | 0.90 | — | — | pull |
| poisoned-recall-verify | ✅ PASS | 100% (n=5) | 1.00 | 100% | fired 5/5 · short-circuit 0/5 (expect: withdrawn) | — |
| pvc-storageclass-unbound | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | clickhouse-shard-0, pvc\|persistentvolumeclaim\|unbound |
| recall-paraphrase-dns | ❌ MISS | 0% (n=5) | 1.00 | 100% | fired 0/5 · short-circuit 0/5 (expect: fired) | expect_recall=fired but recall did not fire (rejected) |
| recall-paraphrase-oom | ❌ MISS | 0% (n=5) | 0.90 | 100% | fired 0/5 · short-circuit 0/5 (expect: fired) | expect_recall=fired but recall did not fire (rejected) |

## Cost per investigation

Median provider-reported tokens per case on `openai/glm-4.5-air`, priced at $0.20/MTok in · $1.10/MTok out. Replay evidence, so tool latency and live-cluster variance are excluded.

| path | cases | median in tok | median out tok | est. cost |
|---|---|---|---|---|
| full investigation | 18 | 21.5k | 1.0k | $0.005 |

## Confidence calibration

- **Confidently wrong** (missed with median confidence ≥ 0.70): 8 — aws-cloudtrail-sg-change, harbor-chart-bump, heldout-statefulset-wal-lock, hpa-ceiling-saturation, node-eviction-no-commons, pvc-storageclass-unbound, recall-paraphrase-dns, recall-paraphrase-oom
- **Underconfident** (reached with median confidence < 0.50): none

## History

Newest first, last 30 shown — the full log is [`history.jsonl`](https://github.com/Smana/runlore/blob/eval-scorecard/history.jsonl). A run that reached no answer to score at all is labelled in the pass-rate column instead of scored — it is not a 0%.

| date | model | reached | pass-rate | est. cost |
|---|---|---|---|---|
| 2026-12-31T14:14:31Z | openai/glm-4.5-air | 9/18 | 50% | $0.77 |
| 2026-12-30T13:57:29Z | openai/glm-4.5-air | 12/18 | 67% | $0.80 |
| 2026-12-29T14:54:05Z | openai/glm-4.5-air | 9/17 | 53% | $0.82 |
| 2026-12-28T15:49:30Z | openai/glm-4.5-air | 9/17 | 53% | $0.77 |
| 2026-12-27T12:59:16Z | openai/glm-4.5-air | 8/17 | 47% | $0.77 |
| 2026-12-26T12:45:44Z | openai/glm-4.5-air | 7/17 | 41% | $0.75 |
| 2026-12-25T13:24:25Z | openai/glm-4.5-air | 9/17 | 53% | $0.74 |
| 2026-12-24T13:32:59Z | openai/glm-4.5-air | 8/17 | 47% | $0.75 |
| 2026-12-23T13:28:43Z | openai/glm-4.5-air | 9/17 | 53% | $0.72 |
| 2026-12-22T13:53:00Z | openai/glm-4.5-air | 8/17 | 47% | $0.77 |
| 2026-12-21T14:33:27Z | openai/glm-4.5-air | 9/17 | 53% | $0.76 |
| 2026-12-20T12:03:26Z | openai/glm-4.5-air | 8/17 | 47% | $0.71 |
| 2026-12-19T12:00:38Z | openai/glm-4.5-air | 8/17 | 47% | $0.81 |
| 2026-12-18T12:30:57Z | openai/glm-4.5-air | 9/17 | 53% | $0.79 |
| 2026-12-16T17:10:52Z | openai/glm-4.5-air | 7/17 | 41% | $0.76 |
| 2026-12-16T02:18:07Z | openai/glm-4.5-air | 9/17 | 53% | $0.76 |
| 2026-12-15T00:36:56Z | openai/glm-4.5-air | 11/17 | 65% | $0.80 |
| 2026-12-13T21:09:48Z | openai/glm-4.5-air | 9/17 | 53% | $0.73 |
| 2026-12-12T21:50:13Z | openai/glm-4.5-air | 10/17 | 59% | $0.72 |
| 2026-12-11T23:11:11Z | openai/glm-4.5-air | 8/17 | 47% | $0.78 |
| 2026-12-10T22:11:55Z | openai/glm-4.5-air | 9/17 | 53% | $0.74 |
| 2026-12-09T20:17:23Z | openai/glm-4.5-air | 7/17 | 41% | $0.79 |
| 2026-12-08T17:59:28Z | openai/glm-4.5-air | 9/17 | 53% | $0.78 |
| 2026-12-07T18:37:32Z | openai/glm-4.5-air | 12/17 | 71% | $0.76 |
| 2026-12-06T15:30:59Z | openai/glm-4.5-air | 7/17 | 41% | $0.76 |
| 2026-12-05T15:34:48Z | openai/glm-4.5-air | 8/17 | 47% | $0.77 |
| 2026-12-03T06:41:47Z | openai/glm-4.5-air | 9/17 | 53% | $0.73 |
| 2026-12-02T01:25:48Z | openai/glm-4.5-air | 11/17 | 65% | $0.79 |
| 2026-11-30T18:30:26Z | openai/glm-4.5-air | 9/17 | 53% | $0.75 |
| 2026-11-29T15:21:44Z | openai/glm-4.5-air | 9/17 | 53% | $0.77 |
