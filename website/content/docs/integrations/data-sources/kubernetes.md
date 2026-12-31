---
title: Kubernetes
weight: 306
integration: {kind: kubernetes, id: kubernetes}
---

**What it gives you** — `pod_status`, `kube_events`, `controller_logs`, `pod_logs` and
`resource_spec`: the baseline cluster-introspection tools every investigation can reach for, via
client-go. The same clientset backs `workload_ownership` and the Kubernetes events of
`incident_timeline`.

## How it's enabled

There is no config key for single-cluster installs. RunLore builds a read-only clientset
automatically — `rest.InClusterConfig()` first, falling back to the local kubeconfig (`$KUBECONFIG`,
then `~/.kube/config`) — and registers the cluster tools whenever that succeeds. No cluster
reachable (a local run with no kubeconfig) simply leaves them unregistered; nothing else changes.

For a **multi-cluster** install, configure `clusters.registry` instead: each entry declares a
cluster's endpoint, CA, and auth (`in_cluster`, `eks`, `bearer_token_file`, or `kubeconfig`), and
RunLore builds an isolated set of cluster tools per entry. Without `clusters.registry`, behaviour is
unchanged; with it, only listed clusters are ever read (fail-closed). See
[Multi-Cluster Architecture]({{< relref "/docs/concepts/multi-cluster/index.md" >}}) for the
hub-and-spoke isolation model and
[Multi-cluster]({{< relref "/docs/configuration/multi-cluster.md" >}}) for the registry schema,
routing rules, and per-auth setup.

`controller_logs` is additionally gated on `gitops.engine: flux` — it exists to surface why a Flux
controller failed to reconcile, so it isn't registered under `argocd`.

`resource_spec` needs a **dynamic** client plus **discovery** (the typed clientset cannot read a
CRD), and is left unregistered when either is unavailable — a tool that cannot answer must not
exist, or its unanswerable questions get answered with a misleading negative.

## Verify it locally

```bash
kubectl -n runlore logs deploy/runlore | grep -E 'tool=pod_status|tool=kube_events|tool=controller_logs|tool=pod_logs'
```

If the clientset itself fails to build, RunLore logs it instead of registering the tools silently:

```bash
kubectl -n runlore logs deploy/runlore | grep 'clientset unavailable'
```

## Notes

- **What could not be read is said, and listed under the finding's "Data gaps"**: a refused or
  failed read, a namespace `pod_logs` is not permitted to read, a list cut at its limit. A container
  that has not started, or has no previous run, simply has no log: that is not a gap.
- **`kube_events` groups events** by reason, type and kind of object: one line with the event count,
  the number of objects, the newest time and one example. Failures of pods, nodes, volumes and
  scheduling come first, then other warnings, then policy reports, then `Normal` events, so a noisy
  policy controller cannot push a crash off the list. Leaving out only healthy pods, policy reports or
  `Normal` events is not a gap. With `object` set, that object's events are
  listed one by one, newest first. At most 2,000 events are read per call; past that the output says
  that newer events may be missing.
- **`pod_status` says why a pod was evicted or cannot be scheduled.** A completed pod is not a
  failure.
- **`workload_ownership`'s drift line is one of four answers**:

  | Answer | Means |
  |---|---|
  | `DRIFTED` | Argo CD reports `OutOfSync`, or the live spec differs from the `kubectl` last-applied configuration |
  | `no drift found` | the owner reports `Ready` (Flux) or `Synced` (Argo CD); the text says whether a last-applied baseline was also compared |
  | `owner not Ready: <reason>` | a failed build or health check compared nothing with the live state |
  | `not assessed` | with why: no owner resolved, its status could not be read, or it is suspended |

  The `argocd.argoproj.io/tracking-id` annotation names the owner before any label.
  `app.kubernetes.io/instance` alone names an Argo CD Application only when that Application exists.
- **`pod_logs` and `controller_logs` keep the newest 50 distinct messages** and say how many older ones
  are left out.
- **`incident_timeline` keeps the newest 60 rows** and says how many older ones are left out. Rows
  carry the date when the window is longer than a day.
- **`pod_status` / `kube_events` are cluster-wide** — an investigation's incident namespace is
  arbitrary (e.g. `apps/payments`), so pod status and event reads need cluster scope. RunLore's
  ClusterRole grants `get`/`list` on `pods` and `get`/`list`/`watch` on `events` for exactly this,
  and **nothing else** — no `pods/log` at cluster scope.
- **`pod_logs` is namespace-restricted at two layers**, because raw log bodies can carry secrets/PII
  that would otherwise flow straight to the LLM: a namespaced RBAC Role scoped to
  `rbac.controllerLogNamespaces` (chart default `[flux-system]`), and a strict app-layer allowlist
  (`config.investigation.pod_log_namespaces`) enforced *before* the cluster is even queried — a
  request for any namespace outside the list is rejected at the app layer, not just denied by RBAC
  (setting `[]` omits the tool completely; omitting/`null` falls back to the incident namespace only).
  The chart auto-defaults the app-layer allowlist to `rbac.controllerLogNamespaces`, so the two stay in
  sync unless you override one (installs with out-of-band `pods/log` RBAC in other namespaces should
  add them to `config.investigation.pod_log_namespaces`).
- **Remote-cluster RBAC uses the `runlore-reader` Helm chart** (`deploy/helm/runlore-reader`). It
  installs the same read-only `ClusterRole` rules as the main chart (no `secrets`, no `configmaps`),
  a `ClusterRoleBinding` (default subject: `Group` `runlore-reader`), namespaced `pods/log` `Role`s
  over `podLogNamespaces` (default `[flux-system]`), and an optional `ServiceAccount` + token Secret
  for `bearer_token_file` auth. To add custom kinds, set `rbac.extraResourceSpecRules` on the main
  chart and the matching `extraResourceSpecRules` on `runlore-reader` so remote `resource_spec`
  reads match (or mirror `rbac.resourceSpecRules` / `resourceSpecRules` if you replace the
  defaults).
- **`resource_spec` reads one object's `.spec`/`.status` for any kind the cluster serves**, CRDs
  included, resolving a bare `Kind` through discovery rather than a compiled-in table. Its **six**
  endings are kept apart deliberately — `found`, `absent`, `forbidden`, `kind_unknown`, `refused`
  and `kind_ambiguous`; **only `absent` is evidence that an object does not exist**. A
  kind served by several API groups (`Event` everywhere, `NetworkPolicy` on a Calico cluster) reads
  nothing and names the candidates; pass `group` to pick one.
- **`resource_spec` is bounded by an RBAC allowlist, not by a wildcard.** `rbac.resourceSpecRules`
  (chart values) grants `get` and `list` on the spec-bearing kinds it reads. **It ships populated**,
  so a stock `helm install` already grants those kinds cluster-wide; use
  `rbac.extraResourceSpecRules` (`extraResourceSpecRules` on `runlore-reader`) to append custom
  kinds without replacing the defaults, or set `rbac.resourceSpecRules: []` to decline the whole
  grant (which costs you this tool alone). `Secret` is refused by the tool outright — before and
  after kind resolution — and both charts' schemas restrict `verbs` to `get`/`list`/`watch` and
  reject `*` or `secrets` in `resources`, because the ClusterRole is the real boundary. A kind you
  have not granted comes back as a *denial*, never as a missing object.
- **A recalled answer reads the paused state** with `resource_spec` before it is reviewed:
  `spec.suspend`, `crossplane.io/paused` and `spec.replicas` of the workload, of what manages it,
  and of the resources the knowledge-base entry names. The chart already grants `get` on
  Deployments, StatefulSets, Flux `Kustomization`s and `HelmRelease`s. **Crossplane objects need a
  rule of your own** (`get` and `list` on your composite kinds via `rbac.extraResourceSpecRules`),
  for example:

  <!-- docsguard:ignore Helm chart values, not a runlore.yaml -->
  ```yaml
  rbac:
    extraResourceSpecRules:
      - apiGroups: ["cloud.example.com"]   # your composite's API group
        resources: ["apps"]
        verbs: ["get", "list"]
  ```

  Without it the object is reported as not checked. A composite is found as the owner of the
  workload. An entry can also name any object with its kind, as in
  `resource: accesskey.iam.aws.upbound.io://my-key` or `app.cloud.example.com://apps/web`. A plain
  `namespace/name` is looked up as a Deployment, StatefulSet, `Kustomization` or `HelmRelease`.
- **A container's env values are masked structurally** on the way out (`name: POSTGRES_PASSWORD` /
  `value: …`), because the secret-shaped-key ruleset cannot see a shape that puts the sensitive word
  in the *value* of `name:`. `valueFrom` references are kept — the model still needs to see which
  Secret a workload consumes.
- Every pod's log fetch is bounded: up to 5 matching pods, 300 tail lines each, and every container is
  read explicitly (a pod with 2+ containers — an istio/linkerd/cloudsql sidecar, say — rejects a log
  request with no container named, so RunLore always names one). Init containers are read too, first
  while the pod is not initialised. A line over 8 KiB is cut and the lines after it are still read.
- `pod_logs` can also read a **previously-terminated** container's logs (the crash output of a
  `CrashLoopBackOff`) instead of the running one.
- The ServiceAccount's RBAC grants **no write verbs** by default — see [Security model → Least-privilege
  RBAC]({{< relref "/docs/security/security-model.md#least-privilege-rbac" >}}) for the full
  ClusterRole and the write-verb ladder `actions.mode` climbs.

## Reference

- [Multi-cluster]({{< relref "/docs/configuration/multi-cluster.md" >}}) — configuring
  `clusters.registry`, per-cluster auth, and remote RBAC with `runlore-reader`.
- [Security model → Least-privilege RBAC]({{< relref "/docs/security/security-model.md#least-privilege-rbac" >}})
  for the full RBAC rules and the namespace-scoping model.
- [Data sources]({{< relref "/docs/concepts/data-sources.md" >}}) — the provider table across every
  signal.
