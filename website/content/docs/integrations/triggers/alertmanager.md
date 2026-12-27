---
title: Alertmanager
weight: 101
integration: {kind: source, id: alertmanager}
---

**What it gives you** — the primary trigger: Prometheus/VMAlert `firing`/`resolved` webhooks turn into
investigations, filtered by your trigger policy.

## Minimal config

```yaml
sources:
  alertmanager: {}           # enable the Alertmanager/VMAlert webhook source
triggers:
  incidents:
    match:
      severity: [critical, warning]   # match against the alert's labels
    dedup: { window: 30m }
```

Point Alertmanager at the mounted webhook:

<!-- docsguard:ignore Alertmanager receiver config, not a runlore.yaml -->
```yaml
# alertmanager config
receivers:
  - name: runlore
    webhook_configs:
      - url: http://runlore.runlore.svc:8080/webhook/alertmanager
route:
  routes:
    - receiver: runlore
      continue: true        # keep your existing routing too
```

## Pick up after a restart

Alertmanager does not send an alert again until its `repeat_interval`. So RunLore can ask what is
firing when it starts, and when a replica takes the lead:

```yaml
sources:
  alertmanager:
    url: http://alertmanager.monitoring.svc.cluster.local:9093
    receiver: runlore        # the receiver name in your Alertmanager route
```

- RunLore asks for alerts that are active, not silenced and not inhibited.
- They go through the same path as a webhook: policy, dedup, coalescing and hourly limit.
- An alert is skipped when the outcome ledger holds a look at the same trigger made after the alert
  started firing. Without `outcome.ledger_path`, every firing alert is submitted again.
- `url` is optional. When empty, `factory.verify.alertmanager_url` is used. With neither, nothing is
  asked and one log line says so.
- `receiver` is optional. Set it so that alerts you never route to RunLore are not picked up.
- If Alertmanager does not answer, RunLore tries 5 times, one minute apart, then logs a warning.
- Keep `triggers.incidents.dedup.window` above `0`. It stops an alert that arrives by webhook at the
  same moment from being submitted twice.
- With the Helm chart, the NetworkPolicy opens the port written in the URL. Under
  `networkPolicy.strict: true`, or when the Service forwards to another pod port, allow the port
  yourself:

<!-- docsguard:ignore Helm values, not a runlore.yaml -->
```yaml
# Helm values
networkPolicy:
  extraEgress:
    - to:
        - namespaceSelector:
            matchLabels: { kubernetes.io/metadata.name: monitoring }
      ports:
        - { protocol: TCP, port: 9093 }
```

Flux and Argo CD failures need nothing: their watchers list what is failing at start.
PagerDuty, Grafana and custom webhooks are not covered.

## Verify it locally

`hack/demo.sh` runs `lore serve` locally with a keyless config and fires the mocked alerts in
`examples/alertmanager-webhook.json` through the trigger policy — no cluster, no LLM, no credentials
(just Go + `curl`):

```bash
hack/demo.sh
```

Or by hand, against a running server:

```bash
curl -s -o /dev/null -w 'webhook HTTP %{http_code}\n' \
  -XPOST "http://localhost:8080/webhook/alertmanager" \
  --data @examples/alertmanager-webhook.json
```

## Notes

- **Presence enables it** — `sources.alertmanager: {}` is all it takes; there is no separate
  `enabled: true` flag.
- The **trigger policy** (`triggers.incidents.match`/`.ignore`/`.dedup`/`.debounce`) is the real filter —
  Alertmanager routing is just the firehose.
- **Auth is server-level**, not per-source: set `server.webhook_token_env` to a bearer token and send it
  as `Authorization: Bearer …` from Alertmanager. This is **mandatory once a model is configured** — the
  `serve` path fails closed rather than start with an anonymous, LLM-billing webhook open.
- With 2+ replicas, every warm replica is `Ready` and may receive the webhook; a non-leader replica
  transparently proxies it to the elected leader, so only the leader's queue investigates.
  During a leader change a delivery can get `503` with `Retry-After`; Alertmanager retries it.
  Wrong tokens count against the client that sent them, not against the replica that proxied them
  (see [Security model]({{< relref "/docs/security/security-model.md" >}})).

## Reference

- [Configuration → `sources`]({{< relref "/docs/configuration/configuration.md#sources--what-wakes-runlore" >}})
  and [`triggers`]({{< relref "/docs/configuration/configuration.md#triggers--which-incidents-to-investigate" >}})
  for the full key reference.
- [Security model]({{< relref "/docs/security/security-model.md" >}}) for the webhook auth posture.
