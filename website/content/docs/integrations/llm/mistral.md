---
title: Mistral
weight: 205
integration: {kind: llm, id: mistral}
---

**What it gives you** — the investigation loop driven by the Mistral API, through RunLore's
OpenAI-compatible client, reported as `mistral` in logs, investigation records and metrics.

## Minimal config

```yaml
model:
  provider: mistral
  model: mistral-large-latest
  api_key_env: MISTRAL_API_KEY   # base_url defaults to https://api.mistral.ai/v1
```

## Verify it locally

```bash
kubectl -n runlore create secret generic runlore-secrets \
  --from-literal=MISTRAL_API_KEY='<key>'
```

Fire a test incident (see [Alertmanager]({{< relref "alertmanager.md" >}}) or `hack/demo.sh`) and
confirm an investigation completes with a verdict:

```bash
kubectl -n runlore logs deploy/runlore | grep -E 'msg=findings|msg=incident'
```

## Notes

- **`base_url` is optional** — unset, it defaults to `https://api.mistral.ai/v1`.
- **`effort` is refused** for this provider: RunLore sends no reasoning setting to Mistral.
- `stream_options` is not sent, because the Mistral API rejects fields it does not list. Token usage
  comes with the last chunk of the stream.
- `model.verify` and `model.chat` inherit `provider: mistral` like any other provider.
- A cleartext API key is rejected on a public `http://` host.

## Reference

[Configuration → `model`]({{< relref "/docs/configuration/configuration.md#model--the-llm-provider" >}})
for the full key reference.
