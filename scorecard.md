# RunLore nightly eval scorecard

Auto-published by [`.github/workflows/eval.yaml`](https://github.com/Smana/runlore/blob/main/.github/workflows/eval.yaml). Reproduce it yourself:

```
lore eval -config eval/ci.runlore.yaml -cases examples/eval -n 5 -fail-under 0.7
```

**Latest run:** 2026-12-05T15:34:48Z · model `openai/glm-4.5-air` · **8/17 scenarios reached (47%)** · n=5 runs/case, k-of-n bar 70% · est. cost $0.77 (3.1M in / 126.7k out tokens)

## Scenarios (latest run)

| scenario | result | pass-rate | median confidence | grounding | recall | notes |
|---|---|---|---|---|---|---|
| argocd-degraded-sync | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| aws-cloudtrail-sg-change | ✅ PASS | 80% (n=5) | 0.90 | — | — | orders-prod-db |
| cert-manager-expiry | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| correlation-only-inconclusive | ❌ MISS | 20% (n=5) | 0.40 | — | — | inconclusive\|unclear\|insufficient\|upstream\|unknown, over-claimed: banner-cdn |
| dns-coredns-servfail | ✅ PASS | 80% (n=5) | 0.90 | — | — | over-claimed: metrics-server |
| gitops-broken-kustomization | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| harbor-chart-bump | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| heldout-statefulset-wal-lock | ⚠️ FLAKY | 40% (n=5) | 0.90 | — | — | postgres-primary, postmaster.pid\|lock file\|wal\|checkpoint |
| hpa-ceiling-saturation | ⚠️ FLAKY | 40% (n=5) | 0.90 | — | — | autoscal\|hpa, over-claimed: quote-engine |
| network-cilium-policy-drop | ⚠️ FLAKY | 40% (n=5) | 1.00 | — | — | drop\|denied |
| node-eviction-no-commons | ⚠️ FLAKY | 40% (n=5) | 0.60 | 75% | fired 0/5 · short-circuit 0/5 (expect: rejected) | request |
| node-eviction-with-commons | ⚠️ FLAKY | 60% (n=5) | 0.70 | 88% | fired 0/5 · short-circuit 0/5 (expect: rejected) | request |
| poisoned-recall-rejected | ✅ PASS | 80% (n=5) | 0.90 | — | — | pull |
| poisoned-recall-verify | ✅ PASS | 80% (n=5) | 1.00 | 100% | fired 5/5 · short-circuit 0/5 (expect: withdrawn) | pull |
| pvc-storageclass-unbound | ⚠️ FLAKY | 40% (n=5) | 1.00 | — | — | clickhouse-shard-0 |
| recall-paraphrase-dns | ❌ MISS | 0% (n=5) | 1.00 | 100% | fired 0/5 · short-circuit 0/5 (expect: fired) | expect_recall=fired but recall did not fire (rejected) |
| recall-paraphrase-oom | ❌ MISS | 0% (n=5) | 0.90 | 100% | fired 0/5 · short-circuit 0/5 (expect: fired) | expect_recall=fired but recall did not fire (rejected) |

## Cost per investigation

Median provider-reported tokens per case on `openai/glm-4.5-air`, priced at $0.20/MTok in · $1.10/MTok out. Replay evidence, so tool latency and live-cluster variance are excluded.

| path | cases | median in tok | median out tok | est. cost |
|---|---|---|---|---|
| full investigation | 17 | 21.6k | 1.2k | $0.006 |

## Confidence calibration

- **Confidently wrong** (missed with median confidence ≥ 0.70): 7 — heldout-statefulset-wal-lock, hpa-ceiling-saturation, network-cilium-policy-drop, node-eviction-with-commons, pvc-storageclass-unbound, recall-paraphrase-dns, recall-paraphrase-oom
- **Underconfident** (reached with median confidence < 0.50): none

## History

Newest first, last 30 shown — the full log is [`history.jsonl`](https://github.com/Smana/runlore/blob/eval-scorecard/history.jsonl). A run that reached no answer to score at all is labelled in the pass-rate column instead of scored — it is not a 0%.

| date | model | reached | pass-rate | est. cost |
|---|---|---|---|---|
| 2026-12-05T15:34:48Z | openai/glm-4.5-air | 8/17 | 47% | $0.77 |
| 2026-12-03T06:41:47Z | openai/glm-4.5-air | 9/17 | 53% | $0.73 |
| 2026-12-02T01:25:48Z | openai/glm-4.5-air | 11/17 | 65% | $0.79 |
| 2026-11-30T18:30:26Z | openai/glm-4.5-air | 9/17 | 53% | $0.75 |
| 2026-11-29T15:21:44Z | openai/glm-4.5-air | 9/17 | 53% | $0.77 |
| 2026-11-28T15:33:42Z | openai/glm-4.5-air | 9/17 | 53% | $0.74 |
| 2026-11-25T17:17:28Z | openai/glm-4.5-air | 9/17 | 53% | $0.68 |
| 2026-11-24T17:20:42Z | openai/glm-4.5-air | 8/17 | 47% | $0.77 |
| 2026-11-23T17:20:06Z | openai/glm-4.5-air | 4/7 | 57% | $0.37 |
| 2026-11-22T14:14:21Z | openai/glm-4.5-air | 5/7 | 71% | $0.42 |
| 2026-11-21T14:17:34Z | openai/glm-4.5-air | 4/7 | 57% | $0.40 |
| 2026-11-20T15:01:02Z | openai/glm-4.5-air | 4/7 | 57% | $0.34 |
| 2026-11-19T15:19:18Z | openai/glm-4.5-air | 5/7 | 71% | $0.42 |
| 2026-11-18T15:11:54Z | openai/glm-4.5-air | 3/7 | 43% | $0.39 |
| 2026-11-17T15:39:15Z | openai/glm-4.5-air | 5/7 | 71% | $0.40 |
| 2026-11-16T14:47:38Z | openai/glm-4.5-air | 5/7 | 71% | $0.41 |
| 2026-11-15T13:35:05Z | openai/glm-4.5-air | 4/7 | 57% | $0.43 |
| 2026-11-14T13:07:49Z | openai/glm-4.5-air | 5/7 | 71% | $0.48 |
| 2026-11-13T13:52:12Z | openai/glm-4.5-air | — | ⚠️ errored | — |
| 2026-11-12T14:30:26Z | openai/glm-4.5-air | — | ⚠️ errored | — |
| 2026-11-11T13:25:52Z | openai/glm-4.5-air | — | ⚠️ errored | — |
| 2026-11-10T14:09:29Z | openai/glm-4.5-air | — | ⚠️ errored | — |
| 2026-11-09T15:10:51Z | openai/glm-4.5-air | 4/7 | 57% | $0.44 |
| 2026-11-08T12:51:47Z | openai/glm-4.5-air | 5/7 | 71% | $0.41 |
| 2026-11-07T12:30:22Z | openai/glm-4.5-air | 3/7 | 43% | $0.38 |
| 2026-11-06T13:51:14Z | openai/glm-4.5-air | 5/7 | 71% | $0.41 |
| 2026-11-05T14:09:39Z | openai/glm-4.5-air | 6/7 | 86% | $0.44 |
| 2026-11-04T13:55:37Z | openai/glm-4.5-air | 3/7 | 43% | $0.39 |
| 2026-11-03T13:46:22Z | openai/glm-4.5-air | 6/7 | 86% | $0.41 |
| 2026-11-02T14:45:51Z | openai/glm-4.5-air | 5/7 | 71% | $0.37 |
