---
title: LLM providers
weight: 20
---

What runs the investigation loop. Exactly one is configured at a time, under `model`. The model must
support **tool calling**: the loop reads your cluster through tools. It does not need to support a
*forced* tool call (`tool_choice`): where RunLore wants a structured answer, it asks for one.
