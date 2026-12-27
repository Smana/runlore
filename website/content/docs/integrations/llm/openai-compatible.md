---
title: OpenAI-compatible
weight: 201
integration: {kind: llm, id: openai-compatible}
---

**What it gives you** — the investigation loop, driven by any endpoint that speaks the OpenAI
`/chat/completions` wire format: OpenAI itself, OpenRouter, or a self-hosted vLLM/Ollama endpoint
kept entirely in-cluster.

## What the endpoint must support

- **Tool calling** (`tools` in the request, `tool_calls` in the reply). The investigation reads your
  cluster through tools.
- **Streaming** (`stream: true`).

A forced `tool_choice` is **not** needed. For a structured answer (verify pass, recall reranker, eval
judge, semantic KB validation, `kb import --model`), RunLore offers one tool and asks the model to
call it. A reply holding the same JSON object as text is accepted too, and the model is asked a
second time when it gives neither.

### glm-4.6 on api.z.ai

**glm-4.6**, served from `https://api.z.ai/api/paas/v4`, stalls when it is given a forced
`tool_choice` ([issue #391](https://github.com/Smana/runlore/issues/391)). RunLore no longer forces
one. **glm-4.5-air** on the same endpoint is verified working.

## Minimal config

```yaml
model:
  base_url: https://api.z.ai/api/paas/v4    # any OpenAI-compatible endpoint
  model: glm-4.5-air                        # verified on this endpoint
  api_key_env: ZAI_API_KEY
```

In-cluster and keyless instead (vLLM/Ollama) — see [Local / keyless]({{< relref "local-keyless.md" >}}).

## Verify it locally

```bash
kubectl -n runlore create secret generic runlore-secrets \
  --from-literal=ZAI_API_KEY='<key>'
```

Fire a test incident (see [Alertmanager]({{< relref "alertmanager.md" >}}) or `hack/demo.sh`) and
confirm an investigation completes with a verdict — not a hang:

```bash
kubectl -n runlore logs deploy/runlore | grep -E 'msg=findings|msg=incident'
```

## Notes

- `provider: openai` is the default — omit it, or set it explicitly for clarity.
- `base_url` is **required** for this provider (unlike Anthropic/Gemini, there is no built-in
  default endpoint — any OpenAI-compatible host is valid).
- `api_key_env` names an env var; leave it unset for a keyless in-cluster endpoint. A cleartext key
  is rejected on a public `http://` host — use `https://` or a loopback/in-cluster address.
- `model.effort` (`minimal`/`low`/`medium`/`high`, sent as `reasoning_effort`) is supported on this
  provider; a model that doesn't understand the knob returns a 400 (classified permanent, not
  retried).
- When the host is `api.openai.com` (or a regional one, such as `eu.api.openai.com`), the output cap is sent as `max_completion_tokens` (OpenAI
  deprecates `max_tokens`, and its reasoning models reject it). Every other server gets `max_tokens`.
- An error reported inside the stream fails the request and shows the server's message.
- Some servers answer in prose instead of calling `submit_findings`. The investigation asks again,
  then delivers an inconclusive result rather than hanging.

## Reference

- [Configuration → `model`]({{< relref "/docs/configuration/configuration.md#model--the-llm-provider" >}})
  for the full key reference.
- [Anthropic]({{< relref "anthropic.md" >}}), [Gemini]({{< relref "gemini.md" >}}) and
  [Mistral]({{< relref "mistral.md" >}}) for the other providers.
