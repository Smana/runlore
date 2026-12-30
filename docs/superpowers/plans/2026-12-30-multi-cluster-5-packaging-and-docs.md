# Multi-cluster 5/5 — Packaging and docs Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An adopter can install multi-cluster RunLore from the published charts alone:

- the main chart carries the registry and opens egress to it;
- a new `runlore-reader` chart grants the read-only RBAC on each remote cluster;
- eval and the docs show the whole path.

**Architecture:**

- **Main chart.** `config.clusters` already passes through `toYaml` (plan 1). The chart's
  address helper learns the registry endpoints.
- **Reader chart.** A second chart, `deploy/helm/runlore-reader`, reuses the main chart's rule list,
  pinned by a docsguard test. It is released alongside the main chart.
- **Eval.** Cases gain labels and a cluster stub, and a replay case exercises routing.

**Tech Stack:** Helm 3, Go docsguard tests, Hugo (Hextra) docs.

**Spec:** `docs/superpowers/specs/2026-12-30-multi-cluster-serve-design.md` (§16, §17).

**Depends on:** plans 1–4.

## Global Constraints

- **Public repo.** No company names, account ids, cluster names or hostnames. Use `111122223333`,
  `prod-a`, `example.net`.
- **The reader chart's default rules equal the main chart's ClusterRole rules.** It grants no
  `secrets` and no `configmaps`.
- **`pods/log` is namespaced.** One Role per `podLogNamespaces` entry, default `[flux-system]`.
- **Default binding subject:** `{kind: Group, name: runlore-reader}`.
- **The reader chart version and appVersion move with the main chart's,** through release-please
  `extra-files`.
- **IAM wording, verbatim from spec §6.** The base role needs `sts:AssumeRole` and `sts:TagSession`
  on each reader role, and each reader role's trust policy allows both.
- Commits use the repo identity, with no `Co-Authored-By` trailer.
- Gate before every commit:
  `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`.

## Review Focus

- **Strict NetworkPolicy with a registry.** Nothing opens on its own. The docs and values comments
  must show the `extraEgress` rule, or every remote call is dropped. Task 1 pins the docs fence;
  `TestStrictOpensNothing` keeps the strict property.
- **A `server` without a port** (`https://api.example.net`) derives 443; `:6443` derives 6443. Task 1
  pins both.
- **`resourceSpecRules` set by an operator on one chart and not the other.** The equality test
  compares *default* rules only. The README says to set it on both. Task 2 pins the default
  equality.
- **The reader chart installed with `serviceAccount.create: true`, `tokenSecret.create: false`.** No
  token Secret renders, and the docs say a `bearer_token_file` then needs one. Task 2 pins the
  render.
- **An old eval case without `labels:` or `cluster:`** replays exactly as before. Task 3 pins it.

## File Structure

| File | Responsibility |
|---|---|
| `deploy/helm/runlore/templates/_helpers.tpl:321-372` | `runlore.addresses` reads `clusters.registry[].server` and `proxy_url` |
| `deploy/helm/runlore/values.yaml` | a commented `clusters` example; an `extraEgress` example for proxy pods |
| `deploy/helm/runlore-reader/**` (new) | `Chart.yaml`, `values.yaml`, `values.schema.json`, `README.md`, and templates for the ClusterRole, ClusterRoleBinding, pod-log Roles, ServiceAccount and token Secret |
| `internal/docsguard/reader_rbac_test.go` (new) | the reader rules equal the main rules; no secrets or configmaps |
| `release-please-config.json`, `.github/workflows/chart.yml`, `.github/workflows/release-chart.yml` | lint, render and release both charts |
| `internal/eval/case.go`, `internal/eval/eval.go`, `examples/eval/central-alert-routed.yaml` (new) | labels and the cluster stub |
| `website/content/docs/configuration/multi-cluster.md` (new) and the pages in Task 4 | docs |

---

### Task 1: Main chart: egress to the registry

**Files:**
- Modify: `deploy/helm/runlore/templates/_helpers.tpl:321-356`, `deploy/helm/runlore/values.yaml`
  (comments under `config:` and `networkPolicy.extraEgress`),
  `internal/config/chart_render_test.go:147-180`
- Test: `internal/config/chart_render_test.go`

- [ ] **Step 1: Write the failing tests**

- `TestEveryAddressIsConsidered` (existing) fails until `chartAddressSettings` lists
  `clusters.registry[].server` and `clusters.registry[].proxy_url`. Add both there.
- `TestRegistryPortsOpenInPermissiveMode`: render with two entries:
  - `server: https://a.example.net`;
  - `server: https://b.example.net:6443` with `proxy_url: http://proxy.example.net:3128`.

  The permissive egress rule lists ports 443, 6443 and 3128.
- `TestStrictOpensNothing` (existing) still passes with the same registry.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/config -run 'TestEveryAddressIsConsidered|TestRegistryPortsOpen|TestStrictOpensNothing' -v`
Expected: FAIL. (These need `helm` locally; they skip without it and are fatal in CI.)

- [ ] **Step 3: Implement**

- `runlore.addresses` appends `(list (printf "clusters.registry[%d].server" $i) $e.server "url")`
  and the same for `proxy_url`, over `($c.clusters | default dict).registry`.
- The values comments show one `eks` entry and an `extraEgress` rule selecting proxy pods by label,
  with their target port.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/config/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add deploy/helm/runlore internal/config
git commit -m "feat(chart): open egress to registered cluster endpoints"
```

### Task 2: The `runlore-reader` chart

**Files:**
- Create:
  - `deploy/helm/runlore-reader/Chart.yaml`, with the version equal to the main chart's;
  - `values.yaml`, `values.schema.json`, `README.md`;
  - `templates/_helpers.tpl`, `templates/clusterrole.yaml`, `templates/clusterrolebinding.yaml`,
    `templates/podlog-roles.yaml`, `templates/serviceaccount.yaml`, `templates/token-secret.yaml`;
  - `internal/docsguard/reader_rbac_test.go`.
- Modify: `release-please-config.json` (two `extra-files` rows for the reader's `Chart.yaml`),
  `.github/workflows/chart.yml` (a matrix over both charts), `.github/workflows/release-chart.yml`
  (package, push and sign both)

Values, with defaults:

```yaml
subjects:
  - kind: Group
    name: runlore-reader
podLogNamespaces: [flux-system]
skipMissingPodLogNamespaces: true   # same lookup guard as the main chart
resourceSpecRules: []               # set the same value as on the runlore chart
serviceAccount:
  create: false                     # for bearer_token_file users
  name: runlore-reader
tokenSecret:
  create: false                     # a long-lived ServiceAccount token Secret
```

- [ ] **Step 1: Write the failing tests**

- `TestReaderRulesEqualMainRules`:
  - parse `rules:` from `deploy/helm/runlore/templates/rbac.yaml`, the first ClusterRole only;
  - parse the reader's `clusterrole.yaml` the same way, reusing the template-parsing helper in
    `gitops_rbac_test.go:20`;
  - the two rule sets are equal, ignoring order.
- `TestReaderGrantsNoSecretsOrConfigMaps`: no rule in either chart's default ClusterRole names
  `secrets` or `configmaps`, nor `*` for resources.
- `TestReaderPodLogsAreNamespaced`: `podlog-roles.yaml` is a namespaced `Role` granting `get` and
  `list` on `pods` and `pods/log`, ranging over `podLogNamespaces`.
- `TestReleaseConfigBumpsReaderChart` (extend `internal/docsguard/release_config_test.go`):
  `release-please-config.json` lists `deploy/helm/runlore-reader/Chart.yaml` for both `$.version`
  and `$.appVersion`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/docsguard -run 'TestReader|TestReleaseConfigBumpsReaderChart' -v`
Expected: FAIL.

- [ ] **Step 3: Implement the chart and the workflow changes**

- `helm lint deploy/helm/runlore-reader` and
  `helm template deploy/helm/runlore-reader | kubeconform -strict` run in the chart matrix.
- The README documents:
  - the EKS access entry: type STANDARD, `kubernetes_groups: [runlore-reader]`, no access policy;
  - the IAM sentence from Global Constraints;
  - that `resourceSpecRules` belongs on both charts.

- [ ] **Step 4: Run the tests and render locally**

Run: `go test ./internal/docsguard/... && helm lint deploy/helm/runlore-reader && helm template deploy/helm/runlore-reader --set tokenSecret.create=true --set serviceAccount.create=true`
Expected: PASS. The render shows a ClusterRole, a ClusterRoleBinding, one `flux-system` Role, a
ServiceAccount and a token Secret.

- [ ] **Step 5: Gate and commit**

```bash
git add deploy/helm/runlore-reader internal/docsguard release-please-config.json .github/workflows
git commit -m "feat(chart): add runlore-reader for remote clusters"
```

### Task 3: Eval cases carry labels and a cluster

**Files:**
- Modify: `internal/eval/case.go:20-120`, `internal/eval/eval.go:150-160`,
  `internal/eval/compare_run.go:106`
- Create: `examples/eval/central-alert-routed.yaml`, `internal/eval/case_cluster_test.go`

**Interfaces:**
- Produces:

```go
// Case gains
Labels  map[string]string `yaml:"labels,omitempty"`
Cluster *CaseCluster      `yaml:"cluster,omitempty"`
type CaseCluster struct {
	Name        string            `yaml:"name"`
	Environment string            `yaml:"environment"`
	Labels      []string          `yaml:"cluster_labels,omitempty"` // default [cluster]
	Metrics     map[string]string `yaml:"metrics_scope,omitempty"`
	Logs        map[string]string `yaml:"logs_scope,omitempty"`
}
```

- [ ] **Step 1: Write the failing tests**

- `TestCaseWithClusterRoutesAndScopes`:
  - the case has `labels: {cluster: central, target_cluster: prod-a}` and
    `cluster: {name: prod-a, environment: production, cluster_labels: [target_cluster, cluster]}`;
  - a recording scripted model captures the seed;
  - the seed contains `Cluster: prod-a (environment: production).`;
  - the finding has `Cluster == "prod-a"` and `Environment == "production"`.
- `TestCaseWithUnroutableClusterIsAnError`: `labels: {cluster: other}` with the same stub. `Run`
  returns a `Result` whose `Missing` contains `cluster "other" is not configured`.
- `TestOldCaseReplaysUnchanged`: an existing case under `examples/eval` produces the same request as
  `main`: no labels, `Cluster == ""`.
- `examples/eval/central-alert-routed.yaml` loads and passes in
  `go test ./internal/eval -run TestExamples`, or whichever existing test replays `examples/eval`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/eval -run 'TestCaseWith|TestOldCaseReplays' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- The replay builds a one-entry `config.Clusters` from the stub.
- It calls `clusters.Resolve` on the case labels and builds the request through
  `source.RouteKeys`.
- It binds a `ClusterScope` named after the entry over the case's recorded tools, with `Signals`
  from the stub.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/eval/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/eval examples/eval
git commit -m "feat(eval): replay cases routed through cluster labels"
```

### Task 4: Docs

**Files:**
- Create: `website/content/docs/configuration/multi-cluster.md`
- Modify:
  - `website/content/docs/configuration/_index.md` — link;
  - `website/content/docs/integrations/data-sources/kubernetes.md:15-17,67-82` — the registry, the
    reader chart;
  - `website/content/docs/integrations/data-sources/aws-cloud.md:12-71` — `role_arn`, the IAM
    sentence;
  - `website/content/docs/security/security-model.md:144-210` — fail-closed routing, remote RBAC,
    the executor guard;
  - `website/content/docs/concepts/design.md` §9, Safety: one bullet;
  - `website/content/docs/operations/upgrade-uninstall.md` — release notes, nothing changes without
    `clusters:`;
  - `website/content/docs/operations/troubleshooting.md` — the "Not investigated" reasons and
    `lore clusters`;
  - `README.md` — only if `TestReadmeListsAllIntegrationPages` requires it.
- Test: the existing docsguard suite

The multi-cluster page, in this order:

1. **One paragraph:** what the registry does, and that nothing changes without it.
2. **Routing:** the `cluster_labels` rule, the two unroutable reasons, and the environment override.
3. **The decision table from spec §1**, columns *Default* and *Convention followed* only.
4. **A full example:** one `in_cluster` entry, one `eks` entry behind a proxy with
   `tls_server_name`, one `bearer_token_file` entry. Every fence loads (`TestDocsYAMLFencesLoadAsConfig`).
5. **Per auth type:** the remote setup (reader chart, access entry, IAM).
6. **Network:** permissive derivation, and the `extraEgress` rule for strict mode and for proxies
   whose pods listen on another port.
7. **Scope:** `metrics.scope` and `logs.scope`, with the backend table from spec §13.
8. **Knowledge:** `environments:` and `clusters:`, and what the curator writes.
9. **Observability:** the three metrics and `lore clusters`.

- [ ] **Step 1: Write the pages**

Use the spec's wording. Keep a sentence in only when it says something no table says.

- [ ] **Step 2: Run the docsguard suite and the site build**

Run: `go test ./internal/docsguard/... && (cd website && hugo --gc --minify --quiet)`
Expected: PASS, and Hugo exits 0.

- [ ] **Step 3: Gate and commit**

```bash
git add website README.md
git commit -m "docs: run one RunLore across many clusters"
```
