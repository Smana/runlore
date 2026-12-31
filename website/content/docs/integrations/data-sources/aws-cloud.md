---
title: AWS cloud control plane
weight: 310
integration: {kind: cloud, id: aws}
---

**What it gives you** — `cloud_*` tools: CloudTrail `LookupEvents` (a "what changed outside GitOps"
lens — who/what mutated infrastructure directly) plus EC2/ASG/EKS resource health. Read-only; auth is
in-cluster identity (EKS Pod Identity / IRSA) via the AWS SDK's default credential chain — no static
keys.

## Minimal config

```yaml
cloud:
  provider: aws
  region: eu-west-3
  cluster_name: prod-a-eks   # scopes nodegroup/ASG queries
```

## Cross-account / multi-cluster config

In multi-cluster mode, each entry in `clusters.registry` carries its own `cloud:` block with a
`role_arn` for cross-account EKS and AWS reads:

```yaml
clusters:
  registry:
    - name: prod-a
      environment: production
      server: https://prod-a.example.net
      ca_file: /etc/runlore/clusters/prod-a.crt
      auth:
        type: eks
      cloud:
        provider: aws
        region: eu-central-1
        cluster_name: prod-a-eks
        role_arn: arn:aws:iam::111122223333:role/runlore-reader
```

One AWS identity per entry serves both the in-process EKS Kubernetes token and the `cloud_*` AWS
reads. Assumed-role credentials are cached per `(role_arn, region)` with session name
`runlore-<pod name>`, and CloudTrail queries read the reader role's account and region rather than
the central cluster's.

**Cross-account IAM:** The base role needs `sts:AssumeRole` and `sts:TagSession` on each reader
role, and each reader role's trust policy allows both. (EKS Pod Identity sessions carry tags, so
`AssumeRole` without `sts:TagSession` is denied.)

## Verify it locally

```bash
kubectl -n runlore logs deploy/runlore | grep -E 'cloud provider enabled.*aws'
```

Fire a test incident where the root cause is outside GitOps (a manual console change, a scaling
event) and confirm a cloud tool was called:

```bash
kubectl -n runlore logs deploy/runlore | grep -E 'tool=cloud_'
```

## Notes

- **Opt-in** — `cloud.provider` is empty (disabled) by default; set it to `aws` to enable the cloud
  tools. `aws` and `gcp` are the supported values; see [GCP Cloud](gcp-cloud.md) for the latter.
- **Node groups are found by their cluster tag, not by their name**: `eks:cluster-name` for managed
  node groups (whose Auto Scaling Group is named `eks-<nodegroup>-<id>`) and
  `kubernetes.io/cluster/<cluster_name>` for self-managed ones. A group with neither tag is not
  listed. A failed query or unread scaling activities are said in the tool's output.
- `region` defaults to `AWS_REGION` / IMDS when unset. `cluster_name` scopes nodegroup/ASG queries to
  your EKS cluster — set it, or those queries have nothing to filter on.
- **Read-only IAM policy** — the Pod Identity / IRSA role needs: `cloudtrail:LookupEvents`,
  `ec2:DescribeInstances`, `ec2:DescribeInstanceStatus`, `autoscaling:DescribeAutoScalingGroups`,
  `autoscaling:DescribeScalingActivities`, `eks:DescribeNodegroup`, `eks:ListNodegroups`. No mutating
  action is ever called.
- CloudTrail results are capped (25 events by default) so a noisy account doesn't flood the model's
  context. On busy clusters where routine controller churn (for example Karpenter or load-balancer
  controllers) crowds out relevant events, configure `cloud.cloudtrail.exclude_event_names` and
  `cloud.cloudtrail.exclude_principals` (also supported per-cluster under
  `clusters.registry[].cloud.cloudtrail`) to page past excluded noise up to the 25-event / 20-page
  cap — see [Configuration → `cloud`]({{< relref "/docs/configuration/configuration.md#cloud--aws--gcp-control-plane" >}}).
- If the AWS client fails to build (bad region, no reachable credential chain), RunLore logs a warning
  and disables the cloud tools rather than failing startup — the investigation loop still runs without
  them.
- **Cilium clusters only — a known NetworkPolicy trap.** The EKS Pod Identity credential endpoint runs
  on the node **host network** (`169.254.170.23:80`), which Cilium classifies as the `host` entity. A
  plain Kubernetes `NetworkPolicy` **cannot** match that entity, so the SDK's credential fetch is
  silently dropped and the cloud tools just hang. Set `networkPolicy.awsPodIdentity: true` (chart
  value) to render a `CiliumNetworkPolicy` that allows it:
  <!-- docsguard:ignore Helm chart values, not a runlore.yaml -->
  ```yaml
  networkPolicy:
    enabled: true
    awsPodIdentity: true   # CiliumNetworkPolicy: egress to host:80 for the Pod Identity endpoint
  ```
  Confirm with Hubble if calls hang: `hubble observe --pod runlore/<pod> --verdict DROPPED` showing
  `169.254.170.23:80 (host) … DROPPED` is this exact issue.
- **Memory** — a thorough run (a "pro" model over the full step budget with the cloud tools enabled) is
  the memory peak; the chart default limit is `1.5Gi`. Lower it only if you use a smaller model / fewer
  tools.
- Complements, doesn't replace, [Source repos]({{< relref "source-repos.md" >}}) and GitOps
  `what_changed`: this is the layer for changes that happened **outside** your GitOps pipeline
  entirely.

## Reference

- [Multi-cluster]({{< relref "/docs/configuration/multi-cluster.md" >}}) — configuring
  `clusters.registry`, `auth.type: eks`, and cross-account `cloud.role_arn`.
- [Configuration → Other top-level keys]({{< relref "/docs/configuration/configuration.md#other-top-level-keys" >}})
  for the full `cloud` key reference.
- [Data sources]({{< relref "/docs/concepts/data-sources.md" >}}) — the provider table across every
  signal.
