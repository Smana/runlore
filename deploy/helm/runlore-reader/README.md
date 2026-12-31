# runlore-reader

Read-only RBAC chart for a remote Kubernetes cluster investigated by a central RunLore instance.

It installs:

- a `ClusterRole` with the same read-only rules as the main `runlore` chart (zero `secrets`, zero `configmaps`, zero wildcards) and a `ClusterRoleBinding` to `subjects` (default: `Group: runlore-reader`);
- one namespaced `Role` and `RoleBinding` per entry in `podLogNamespaces` (default: `[flux-system]`) granting `get`/`list` on `pods` and `pods/log`;
- an optional `ServiceAccount` (`serviceAccount.create`) and optional token `Secret` (`tokenSecret.create`) for `bearer_token_file` authentication.

## Install

```bash
helm install runlore-reader oci://ghcr.io/smana/charts/runlore-reader \
  --namespace runlore-reader --create-namespace
```

### Client-side rendering (Argo CD / `helm template`)

`skipMissingPodLogNamespaces` defaults to `true` and uses Helm's `lookup` function so a bare `helm install` succeeds even when `flux-system` does not exist yet. Under client-side rendering (`helm template`, Argo CD), `lookup` returns empty and the pod-log `Role`/`RoleBinding` are skipped. Set `skipMissingPodLogNamespaces: false` when rendering client-side against clusters where the listed namespaces exist.

## EKS authentication (recommended)

On Amazon EKS, map the reader IAM role for each remote cluster (for example `prod-a` in account `111122223333`) to the `runlore-reader` Kubernetes group using an EKS Access Entry — `type: STANDARD`, `kubernetes_groups: [runlore-reader]`, and **no** EKS access policy attached:

```hcl
resource "aws_eks_access_entry" "runlore_reader" {
  cluster_name      = "prod-a"
  principal_arn     = "arn:aws:iam::111122223333:role/runlore-reader-prod-a"
  kubernetes_groups = ["runlore-reader"]
  type              = "STANDARD"
}
```

The base role needs `sts:AssumeRole` and `sts:TagSession` on each reader role, and each reader role's trust policy allows both.

Point the central RunLore instance at the cluster endpoint (for example `https://prod-a.eks.example.net`) using `auth.type: eks` with that `role_arn`.

## Bearer-token authentication (`bearer_token_file`)

For clusters without IAM or OIDC group mapping, create a dedicated `ServiceAccount` and bind `subjects` to it:

```yaml
subjects:
  - kind: ServiceAccount
    name: runlore-reader
    namespace: runlore-reader
serviceAccount:
  create: true
  name: runlore-reader
tokenSecret:
  create: false
```

With `serviceAccount.create: true` and `tokenSecret.create: false`, no token `Secret` is rendered — `bearer_token_file` then requires either setting `tokenSecret.create: true` or minting a token out of band (for example via `kubectl create token` or an external secret syncer).

> **Warning:** Static `kubernetes.io/service-account-token` Secrets created by `tokenSecret.create: true` do not expire and must be rotated manually if compromised. Prefer short-lived `eks` auth wherever possible.

## Keeping `resourceSpecRules` in sync

`resourceSpecRules` ships with the same 10 default rules as `rbac.resourceSpecRules` in the main `runlore` chart. To add operator CRDs without copying the defaults or keeping them in sync across upgrades, append them via `extraResourceSpecRules` on `runlore-reader` and `rbac.extraResourceSpecRules` on `runlore` so `resource_spec` and `list_resources` see the same kinds on every cluster. Both fields enforce read-only verbs (`get`, `list`, `watch`) and reject `*` and `secrets` in `resources`. Set `resourceSpecRules: []` only if you want to decline the default grant wholesale.
