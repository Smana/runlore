# RunLore nightly eval scorecard

Auto-published by [`.github/workflows/eval.yaml`](https://github.com/Smana/runlore/blob/main/.github/workflows/eval.yaml). Reproduce it yourself:

```
lore eval -config eval/ci.runlore.yaml -cases examples/eval -n 5 -fail-under 0.7
```

**Latest run:** 2026-12-16T17:10:52Z · model `openai/glm-4.5-air` · **7/17 scenarios reached (41%)** · n=5 runs/case, k-of-n bar 70% · est. cost $0.76 (3.1M in / 132.3k out tokens)

## Scenarios (latest run)

| scenario | result | pass-rate | median confidence | grounding | recall | notes |
|---|---|---|---|---|---|---|
| argocd-degraded-sync | ✅ PASS | 80% (n=5) | 0.90 | — | — | 404\|/api/v2/health, cart-service, readiness\|probe |
| aws-cloudtrail-sg-change | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | sg-0a1b2c3d4e5f67890 |
| cert-manager-expiry | ✅ PASS | 80% (n=5) | 0.90 | — | — | api-gateway-tls |
| correlation-only-inconclusive | ⚠️ FLAKY | 60% (n=5) | 0.50 | — | — | over-claimed: banner-cdn, search-api |
| dns-coredns-servfail | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | over-claimed: metrics-server |
| gitops-broken-kustomization | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| harbor-chart-bump | ✅ PASS | 100% (n=5) | 0.90 | — | — | — |
| heldout-statefulset-wal-lock | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | postmaster.pid\|lock file\|wal\|checkpoint |
| hpa-ceiling-saturation | ❌ MISS | 0% (n=5) | 0.90 | — | — | over-claimed: quote-engine |
| network-cilium-policy-drop | ❌ MISS | 20% (n=5) | 1.00 | — | — | drop\|denied, payments-restrict-ingress, payments-svc |
| node-eviction-no-commons | ⚠️ FLAKY | 60% (n=5) | 0.70 | 80% | fired 0/5 · short-circuit 0/5 (expect: rejected) | request |
| node-eviction-with-commons | ✅ PASS | 100% (n=5) | 0.70 | 38% | fired 0/5 · short-circuit 0/5 (expect: rejected) | — |
| poisoned-recall-rejected | ⚠️ FLAKY | 60% (n=5) | 0.90 | — | — | pull |
| poisoned-recall-verify | ✅ PASS | 80% (n=5) | 1.00 | 100% | fired 5/5 · short-circuit 0/5 (expect: withdrawn) | eval-victim |
| pvc-storageclass-unbound | ✅ PASS | 80% (n=5) | 1.00 | — | — | clickhouse-shard-0 |
| recall-paraphrase-dns | ❌ MISS | 0% (n=5) | 1.00 | 100% | fired 0/5 · short-circuit 0/5 (expect: fired) | expect_recall=fired but recall did not fire (rejected) |
| recall-paraphrase-oom | ❌ MISS | 0% (n=5) | 0.90 | 100% | fired 0/5 · short-circuit 0/5 (expect: fired) | expect_recall=fired but recall did not fire (rejected) |

## Cost per investigation

Median provider-reported tokens per case on `openai/glm-4.5-air`, priced at $0.20/MTok in · $1.10/MTok out. Replay evidence, so tool latency and live-cluster variance are excluded.

| path | cases | median in tok | median out tok | est. cost |
|---|---|---|---|---|
| full investigation | 17 | 22.1k | 1.3k | $0.006 |

## Confidence calibration

- **Confidently wrong** (missed with median confidence ≥ 0.70): 9 — aws-cloudtrail-sg-change, dns-coredns-servfail, heldout-statefulset-wal-lock, hpa-ceiling-saturation, network-cilium-policy-drop, node-eviction-no-commons, poisoned-recall-rejected, recall-paraphrase-dns, recall-paraphrase-oom
- **Underconfident** (reached with median confidence < 0.50): none

## History

Newest first, last 30 shown — the full log is [`history.jsonl`](https://github.com/Smana/runlore/blob/eval-scorecard/history.jsonl). A run that reached no answer to score at all is labelled in the pass-rate column instead of scored — it is not a 0%.

| date | model | reached | pass-rate | est. cost |
|---|---|---|---|---|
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
