# Multi-cluster 3/5 — Serve routing Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `lore serve` routes each alert to the registered cluster its labels name, investigates it
with that cluster's tools only, fails closed on anything unregistered, and never lets one cluster's
alert, action, silence or outage touch another.

**Architecture:**

- **Routing.** A step in `source.Pipeline` runs before the trigger policy:
  - it resolves `Request.Cluster` from `clusters.cluster_labels`;
  - it overwrites `Environment` from the registry;
  - it re-keys `TriggerKey` and the new `KnowledgeKey`;
  - it reports unroutable alerts through the existing missed-report path.
- **Scopes.** `serve` builds one `investigate.ClusterScope` per entry (plan 1), runs one GitOps
  watch per entry, and guards the executor by cluster.
- **Fairness and failure.** Queue and coalesce keys gain the cluster; a per-cluster cap and a
  per-cluster circuit breaker sit beside the global ones.

**Tech Stack:** Go 1.26, client-go v0.37.0 (`dynamicinformer`, `cache.SharedIndexInformer.SetTransform`
and `SetWatchErrorHandler`), OpenTelemetry metrics.

**Spec:** `docs/superpowers/specs/2026-12-30-multi-cluster-serve-design.md` (§7–§10, §12, §15, §18).

**Depends on:** plans 1 and 2.

## Global Constraints

- **Single-cluster mode (no `clusters.registry`) stays byte-identical:**
  - TriggerKey, the dedup keys and the coalesce key are unchanged;
  - no routing step runs;
  - `inv.Cluster` is still `Labels["cluster"]`.
- **Multi-cluster mode is fail-closed.** An alert reaches an investigation only when it resolves to
  a registered entry.
- **"Not investigated" reasons, exact text:**
  - `the alert carries none of the cluster labels (<label>, <label>)`
  - `cluster "<value>" is not configured`
- **Counter:** `runlore_alerts_unrouted_total` with `reason` (`no_label` or `not_configured`) and
  `reported` (`true` or `false`).
- **Gauges:** `runlore_cluster_up{cluster}` and `runlore_cluster_watch_up{cluster}`, each 1 or 0.
- **TriggerKey in multi-cluster mode:**
  - alert-like sources: `curator.IncidentKey(Title, Workload, <entry name>)`;
  - GitOps: `<entry name>/<ref>:<reason>`.
- **KnowledgeKey:** the same, with the environment in the cluster's place. `DupFingerprint` uses it
  when set.
- **Breaker:** opens after 3 consecutive transport errors, for 30 s, then lets one call through.
  Error text: `cluster "<name>" unreachable (circuit open after 3 failures: <last error>)`.
- **Probe interval:** 5 minutes. Pod readiness never depends on a remote cluster.
- **Watch transform drops:** `metadata.managedFields`, the
  `kubectl.kubernetes.io/last-applied-configuration` annotation, and `spec.values`.
- **Executor refusal text:** `actions are not enabled for cluster "<name>"`. `revert_pr` skips the
  guard.
- Public repo: no company names. Commits use the repo identity, with no `Co-Authored-By` trailer.
- Gate before every commit:
  `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`.

## Review Focus

- **A centrally evaluated alert** with `cluster=central` and `target_cluster=prod-a`, where
  `cluster_labels: [target_cluster, cluster]`:
  - it must route to `prod-a`;
  - it must key apart from the same alert about `prod-b`, so silencing one leaves the other.

  Task 1 pins it.
- **An alert whose `environment` label says `staging` on a cluster registered `production`.** It is
  investigated as production, so `environment: [production]` matches. Task 1 pins it.
- **The same alert and workload on two clusters, inside one coalesce window and one queue wait.**
  That is two investigations, never one. Task 3 pins it.
- **An approval** created for `prod-a` and approved after a restart, or replayed by ID: it must be
  refused unless `prod-a` is the actions-enabled entry. Task 6 pins it.
- **One entry's API server times out on every call.** The other entries' watches and investigations
  must proceed, and the investigation on it must still deliver, with gaps. Tasks 4 and 5 pin it.

## File Structure

| File | Responsibility |
|---|---|
| `internal/clusters/route.go` (new) | `Resolve(labels)`, `Unrouted` |
| `internal/clusters/breaker.go` (new) | the per-entry breaker `RoundTripper` |
| `internal/clusters/state.go` (new) | `Health`: probe and watch state per entry, read by the gauges |
| `internal/source/pipeline.go` | routing step, `WithClusters`, `WithUnrouted` |
| `internal/source/gitops/gitops.go`, `internal/source/registry.go`, `internal/source/watcher.go` | per-entry watcher sources and the cluster-qualified dedup |
| `internal/investigate/investigate.go`, `internal/investigate/queue.go` | `KnowledgeKey`, `GiveUp` values, the queue key, per-cluster caps |
| `internal/coalesce/coalescer.go` | cluster-prefixed key |
| `internal/curator/fingerprint.go` | `DupFingerprint` reads `KnowledgeKey` |
| `internal/app/serve_clusters.go` (new) | build every entry's scope, executor guard, watchers, probe loop |
| `internal/action/clusterguard.go` (new) | the executor guard |
| `internal/providers/gitops/{flux,argocd}/dynamic.go` | transform and watch-error hook |
| `internal/telemetry/metrics.go` | the counter and the gauges |

---

### Task 1: Route alerts to clusters in the pipeline

**Files:**
- Create: `internal/clusters/route.go`, `internal/clusters/route_test.go`,
  `internal/source/pipeline_clusters_test.go`
- Modify:
  - `internal/source/pipeline.go:40-130,204-228` — routing in `Ingest` before `admit`; the
    `dedupKey` fallback gains the cluster;
  - `internal/investigate/investigate.go:49-75` — `KnowledgeKey`;
  - `internal/investigate/queue.go:30-40` — `GiveUp` values;
  - `internal/app/missed.go:24-28,119-131` — the reason text;
  - `internal/telemetry/metrics.go` — the counter;
  - `internal/app/serve.go` — wire `WithClusters` and `WithUnrouted`.

**Interfaces:**
- Consumes: `config.Clusters`, `config.ClusterEntry` (plan 1).
- Produces:

```go
// package clusters
type Unrouted string
const (
	UnroutedNone          Unrouted = ""
	UnroutedNoLabel       Unrouted = "no_label"
	UnroutedNotConfigured Unrouted = "not_configured"
)
func Resolve(c config.Clusters, labels map[string]string) (entry config.ClusterEntry, value string, why Unrouted)

// package investigate
const (
	GaveUpNoClusterLabel       GiveUp = "no_cluster_label"
	GaveUpClusterNotConfigured GiveUp = "cluster_not_configured"
)
// Request gains:
KnowledgeKey string // identity a lesson is filed under; = TriggerKey in single-cluster mode

// package source
func (p *Pipeline) WithClusters(c config.Clusters) *Pipeline
func (p *Pipeline) WithUnrouted(f func(r investigate.Request, why investigate.GiveUp)) *Pipeline
func RouteKeys(r *investigate.Request) // re-key TriggerKey and KnowledgeKey from r.Cluster and r.Environment
```

- [ ] **Step 1: Write the failing tests**

`TestResolve` table, with `cluster_labels: [target_cluster, cluster]` and registry `prod-a`, `central`:

| Labels | Entry | Value | Why |
|---|---|---|---|
| `{cluster: central, target_cluster: prod-a}` | `prod-a` | `prod-a` | none |
| `{cluster: central}` | `central` | `central` | none |
| `{cluster: staging-b}` | — | `staging-b` | `not_configured` |
| `{}` | — | `""` | `no_label` |
| `{target_cluster: "", cluster: central}` | `central` | `central` | none (empty counts as absent) |
| `{cluster: Prod-A}` | — | `Prod-A` | `not_configured` (exact match) |

`internal/source/pipeline_clusters_test.go`:

- `TestPipelineRoutesAndOverridesEnvironment`: the alert `{alertname: X, cluster: central,
  target_cluster: prod-a, environment: staging}` with entry `prod-a` set to `environment:
  production` and the trigger `environment: [production]` is enqueued with:
  - `Cluster == "prod-a"`, `Environment == "production"`;
  - `TriggerKey == curator.IncidentKey("X", w, "prod-a")`;
  - `KnowledgeKey == curator.IncidentKey("X", w, "production")`.
- `TestPipelineKeysTwoClustersApart`: the same alert about `prod-a` and about `prod-b` gets two
  different `TriggerKey`s and an equal `KnowledgeKey` (both entries are `production`).
- `TestPipelineReportsUnroutableThatWouldMatch`: `cluster: staging-b` (unregistered) with alert
  label `environment: production` and the trigger `environment: [production]`:
  - nothing is enqueued;
  - the unrouted hook gets `GaveUpClusterNotConfigured`;
  - the counter records `reason=not_configured,reported=true`.
- `TestPipelineDropsUnroutableThatWouldNot`: the same, with label `environment: sandbox`. Nothing is
  enqueued, the hook is not called, and the counter records `reported=false`.
- `TestPipelineNoLabel`: no cluster label gives `GaveUpNoClusterLabel` to the hook.
- `TestPipelineSingleClusterUnchanged`: no registry. The request is enqueued with its original
  `TriggerKey`, `Environment` and `Cluster == ""`, and `KnowledgeKey == TriggerKey`.
- `TestMissedReasonText` (`internal/app`):
  - `GaveUpNoClusterLabel` with labels `[target_cluster cluster]` renders
    `the alert carries none of the cluster labels (target_cluster, cluster)`;
  - `GaveUpClusterNotConfigured` with value `staging-b` renders `cluster "staging-b" is not configured`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/clusters ./internal/source ./internal/app -run 'TestResolve|TestPipeline|TestMissedReasonText' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- In `Ingest`, when `p.clusters.Enabled()`:
  - **Resolved:** set `Cluster` and `Environment` from the entry, call `RouteKeys`, then continue to
    `admit`.
  - **Unroutable:** call `admit` with the request as decoded. If admitted, call the unrouted hook;
    either way, count it.
- `RouteKeys` uses `curator.IncidentKey(r.Title, r.Workload, r.Cluster)` for every source except
  `SourceGitOpsFailure`, which gets `r.Cluster + "/" + ref + ":" + r.Reason`.
- In single-cluster mode, set `KnowledgeKey = TriggerKey` where `TriggerKey` is set today. The
  sources do it in `requestFrom`, `custom.go:145`, `pagerduty.go:144` and `FromFailureEvent`.
- `missedAlert(r, why, clusterLabels []string)` builds the reason text. For
  `GaveUpClusterNotConfigured` it names the value of the first `clusterLabels` entry present in
  `r.Labels`, the same rule as `Resolve`, so the request needs no new field.
- Log a debug line when the alert's own `environment`/`env` label disagrees with the registry.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/clusters/... ./internal/source/... ./internal/investigate/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/clusters internal/source internal/investigate internal/app internal/telemetry
git commit -m "feat(serve): route each alert to the cluster its labels name"
```

### Task 2: Lessons are keyed per environment

**Files:**
- Modify: `internal/curator/fingerprint.go:179-223`,
  `internal/investigate/loop.go:1727-1742` (stamp `inv.KnowledgeKey`),
  `internal/providers/providers_investigation.go` (field)
- Test: `internal/curator/fingerprint_knowledge_test.go`

**Interfaces:**
- Produces: `providers.Investigation.KnowledgeKey string`. `DupFingerprint` hashes
  `cmp.Or(inv.KnowledgeKey, inv.TriggerKey)` in the place `TriggerKey` takes today.

- [ ] **Step 1: Write the failing tests**

- `TestDupFingerprintUsesKnowledgeKey`: two investigations with the same resource and
  `KnowledgeKey`, but `TriggerKey`s naming `prod-a` and `prod-b`, have equal `DupFingerprint`s.
- `TestDupFingerprintSeparatesEnvironments`: `KnowledgeKey`s naming `production` and `staging`
  give different fingerprints.
- `TestDupFingerprintSingleClusterUnchanged`: `KnowledgeKey == TriggerKey` gives today's value,
  compared against a golden taken from `main`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/curator -run TestDupFingerprint -v`
Expected: FAIL.

- [ ] **Step 3: Implement the field, the stamp and the hash input**

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/curator/... ./internal/investigate/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/curator internal/investigate internal/providers
git commit -m "feat(curator): fold one lesson across the clusters of an environment"
```

### Task 3: Never merge across clusters; per-cluster caps

**Files:**
- Modify: `internal/coalesce/coalescer.go:131-152`, `internal/investigate/queue.go:17-26,122-130,295-320`,
  `internal/app/serve.go:285-310`
- Test: `internal/coalesce/coalescer_cluster_test.go`, `internal/investigate/queue_cluster_test.go`

**Interfaces:**
- Consumes: `config.ClusterEntry.Cap` (plan 1).
- Produces:

```go
// key gains Cluster string; keyOf copies r.Cluster.
func (q *Queue) ConfigureClusterLimits(perCluster map[string]*ratelimit.Window)
// coalesce: when r.Cluster != "", key = r.Cluster + "/" + today's key
```

- [ ] **Step 1: Write the failing tests**

- `TestCoalescerNeverMergesAcrossClusters`: two requests with the same `groupKey`, `Cluster` `a` and
  `b`, flush as two batches.
- `TestCoalescerSingleClusterKeyUnchanged`: with `Cluster == ""`, `key(r)` equals today's string.
- `TestQueueKeepsSameAlertOnTwoClusters`: enqueue the same `{Source, ns, name, title}` with clusters
  `a` and `b`; both run.
- `TestQueuePerClusterCapLeavesOthers`:
  - the `a` cap is 1 per hour, `b` has none;
  - enqueue `a`, `a`, `b`;
  - the first `a` and the `b` start; the second `a` waits, then gives up `GaveUpNoSlot` after
    `max_wait`.
- `TestQueueGlobalCapStillApplies`: a global cap of 1 with no per-cluster caps starts one request.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/coalesce ./internal/investigate -run 'TestCoalescer.*Cluster|TestQueue.*Cluster|TestQueueGlobalCap' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- In `step`, a request starts only when both the global window and its cluster's window (when
  present) `Allow()`.
- `serve` builds a window per entry whose `Cap(c) > 0`, over `investigation.rate_limit.window`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/coalesce/... ./internal/investigate/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/coalesce internal/investigate internal/app
git commit -m "feat(serve): keep clusters apart in coalescing, the queue and the hourly cap"
```

### Task 4: Every entry's scope in `serve`, with a breaker and probes

**Files:**
- Create: `internal/clusters/breaker.go`, `internal/clusters/breaker_test.go`,
  `internal/clusters/state.go`, `internal/app/serve_clusters.go`,
  `internal/app/serve_clusters_test.go`
- Modify:
  - `internal/app/serve.go:99-120` — remove `checkServeClusters` (plan 1) and its test; build the
    scopes;
  - `internal/app/investigate.go:597-605` — `BuildDeps` takes the scopes;
  - `internal/clusters/restconfig.go` — `RestConfig` wraps the transport with the entry's breaker;
  - `internal/telemetry/metrics.go` — `RegisterClusterGauges`;
  - `website/content/docs/configuration/configuration.md` — drop the "serve refuses" sentence.

**Interfaces:**
- Consumes: `clusters.RestConfig`, `clusters.Probe`, `clusters.RequiredPermissions`,
  `clusters.RoleCache`, `BuildClusterScope`, `investigate.ClusterScopes` (plan 1).
- Produces:

```go
// package clusters
type Breaker struct{ /* threshold 3, cooldown 30s, clock */ }
func NewBreaker(cluster string, now func() time.Time) *Breaker
func (b *Breaker) Wrap(rt http.RoundTripper) http.RoundTripper
func (b *Breaker) Reset() // called on a successful probe
type Health struct{ /* per-entry probe and watch state, mutex-guarded */ }
func (h *Health) SetProbe(r ProbeResult)
func (h *Health) SetWatch(cluster string, up bool)
func (h *Health) Snapshot() map[string]telemetry.ClusterHealth

// package app
type servedClusters struct {
	Scopes    investigate.ClusterScopes
	GitOps    map[string]providers.GitOpsProvider // per entry, nil when no dynamic client
	Executor  action.Executor                      // the in_cluster entry's, guarded (Task 6); nil when none
	LocalKube *kubernetes.Clientset                // leader election: always the in-cluster config
	Health    *clusters.Health
	Breakers  map[string]*clusters.Breaker
}
func buildServedClusters(ctx context.Context, cfg *config.Config, metrics *telemetry.Metrics, log *slog.Logger) (*servedClusters, error)
func runProbes(ctx context.Context, sc *servedClusters, every time.Duration, log *slog.Logger)
// telemetry
type ClusterHealth struct{ Up, WatchUp bool } // in telemetry, so telemetry imports nothing new
func RegisterClusterGauges(snapshot func() map[string]ClusterHealth) error
```

- [ ] **Step 1: Write the failing tests**

- `TestBreakerOpensAfterThreeTransportErrors`:
  - the inner `RoundTripper` returns `&net.OpError{}` three times;
  - the 4th call returns at once, without calling the inner one, with the error text from Global
    Constraints;
  - at `+30s` one call goes through.
- `TestBreakerIgnoresHTTPErrors`: three 403 responses do not open it.
- `TestBreakerResetClosesIt`: `Reset()` after opening lets the next call through.
- `TestBuildServedClustersFatalOnBadEntry`: an entry with an unreadable `ca_file` returns an error
  naming the entry. No partial result.
- `TestBuildServedClustersToleratesUnreachable`: an entry whose `server` is
  `https://127.0.0.1:1` builds successfully; its scope exists.
- `TestServedScopeToolsAreBoundToTheirCluster`:
  - two `bearer_token_file` entries behind two `httptest` API servers that record request paths;
  - calling `pod_status` from scope `a` hits only server `a`.
- `TestUnreachableClusterBecomesGap`:
  - a loop investigation on a scope whose server is closed;
  - a scripted model calls `pod_status` four times;
  - the finding's gaps contain `cluster "a" unreachable`, and the investigation delivers.
- `TestProbeLoopSetsHealth`: a fake probe returning reachable sets `Snapshot()["a"].Up == true`,
  and an unreachable one sets `false`. Pod readiness (`/readyz`) is 200 throughout.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/clusters ./internal/app -run 'TestBreaker|TestBuildServedClusters|TestServedScope|TestUnreachableClusterBecomesGap|TestProbeLoop' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- `buildServedClusters` creates one `RoleCache` from `config.LoadDefaultConfig` and
  `clusters.SessionName(os.Getenv("POD_NAME"))`.
- For each entry it builds:
  - a `RestConfig` with the breaker wrapping the transport (via `WrapTransport` composition);
  - `BuildClusterScope` with `Network = (auth.type == in_cluster)`, which also returns the entry's
    GitOps provider;
  - for the entry with `actions.enabled`, `BuildExecutor` over a dynamic client from the same
    `RestConfig`.
- `LocalKube` stays `RestConfig()` (in-cluster) for leader election, as today.
- `runProbes` runs at start and every 5 minutes:
  - it logs once per state change, `msg="cluster state" cluster=… up=… missing=…`;
  - `Reset()` follows a successful probe.
- Single-cluster mode: `buildServedClusters` returns the scope `""` built from today's
  `RestConfig()`, with no probes and no gauges.

- [ ] **Step 4: Document the gauges**

Add `runlore_cluster_up` and `runlore_cluster_watch_up` (the latter is set in Task 5) to
`website/content/docs/operations/observability.md`. Add the counter from Task 1 too.

Run: `go test ./internal/docsguard -run TestMetric -v`
Expected: PASS.

- [ ] **Step 5: Run everything to verify it passes**

Run: `go test ./internal/clusters/... ./internal/app/... ./internal/telemetry/... ./internal/docsguard/...`
Expected: PASS.

- [ ] **Step 6: Gate and commit**

```bash
git add internal/clusters internal/app internal/telemetry website/content/docs
git commit -m "feat(serve): investigate each alert with its own cluster's tools"
```

### Task 5: One trimmed, isolated GitOps watch per cluster

**Files:**
- Modify:
  - `internal/providers/gitops/flux/dynamic.go:320-360` and
    `internal/providers/gitops/argocd/dynamic.go:200-230` — transform and watch-error hook;
  - `internal/source/registry.go:69-74` — `Deps.Cluster`, `Deps.Environment`;
  - `internal/source/gitops/gitops.go:21-49` — stamp them;
  - `internal/source/watcher.go:44` — the dedup key;
  - `internal/app/investigate.go:1111` — `BuildFailureDebouncer` per entry;
  - `internal/app/serve.go:453-466` — one watcher source per entry with `watch` on.
- Test: `internal/providers/gitops/flux/transform_test.go`, `internal/source/gitops/gitops_cluster_test.go`,
  `internal/source/watcher_cluster_test.go`

**Interfaces:**
- Produces:

```go
// flux and argocd packages
func trimForCache(obj any) (any, error)          // the transform; set with informer.SetTransform
type WatchState func(up bool)                    // called by SetWatchErrorHandler (false) and on any event (true)
// Provider constructors take an optional WatchState (nil-safe).
// source.Deps gains: Cluster, Environment string
```

- [ ] **Step 1: Write the failing tests**

- `TestTrimForCacheKeepsWhatTheConverterReads`: for fixture Kustomization and HelmRelease objects
  (the HelmRelease has 200 KB of `spec.values`), the converter's output is deep-equal before and
  after `trimForCache`. The trimmed object has no `spec.values`, no `managedFields` and no
  last-applied annotation.
- `TestGitOpsSourceStampsCluster`: a failure event from a source built with
  `Deps{Cluster: "prod-a", Environment: "production"}` gives:
  - `Cluster == "prod-a"`, `Environment == "production"`;
  - `TriggerKey == "prod-a/apps/web:ReconciliationFailed"`;
  - `KnowledgeKey == "production/apps/web:ReconciliationFailed"`.
- `TestGitOpsSourceSingleClusterUnchanged`: an empty `Deps.Cluster` gives today's `TriggerKey`.
- `TestWatcherDedupKeyIncludesCluster`: the same `ns/name` failing on `a` and `b` are both enqueued.
- `TestWatchStateReportsErrors`: a dynamic fake whose watch fails calls `WatchState(false)`; a
  successful event calls `WatchState(true)`.
- `TestOneClusterWatchFailureLeavesOthers`: two providers, one failing on every list. The other
  delivers its failure event within 2 s.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/providers/gitops/... ./internal/source/... -run 'TestTrimForCache|TestGitOpsSource|TestWatcherDedup|TestWatchState|TestOneClusterWatch' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- `informer.SetTransform(trimForCache)` goes before `factory.Start`.
- `informer.SetWatchErrorHandler` calls `WatchState(false)` and then
  `cache.DefaultWatchErrorHandler`.
- Each entry's watch runs on its own factory. `serve` wires `WatchState` to
  `Health.SetWatch(entry.Name, …)`.
- A watch is started for an entry when `entry.GitOps.Watch` is nil and `sources.gitops` is
  enabled, or when `Watch` is explicitly true.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/providers/gitops/... ./internal/source/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/providers/gitops internal/source internal/app
git commit -m "feat(gitops): watch every registered cluster, trimmed and isolated"
```

### Task 6: Actions only where the registry allows them

**Files:**
- Create: `internal/action/clusterguard.go`, `internal/action/clusterguard_test.go`
- Modify:
  - `internal/providers/providers_gitops.go:94-114` — `Action.Cluster`;
  - `internal/investigate/tools.go:296` — never read from the model; the loop stamps it;
  - `internal/investigate/loop.go` — stamp `Action.Cluster = req.Cluster` on every proposed action;
    the effective mode drops to `suggest` when the request's cluster has no actions;
  - `internal/action/approvals.go:43-46` — `Pending.Cluster`;
  - `internal/audit/audit.go:68-77` — `Record.Cluster` (`json:"cluster,omitempty"`);
  - `internal/action/auto.go:193-202` — fill it;
  - `internal/notify/slack.go` — the approval card names the cluster.
- Test: `internal/audit/audit_cluster_test.go`, `internal/investigate/loop_actions_cluster_test.go`

**Interfaces:**
- Produces:

```go
func NewClusterGuard(inner Executor, actionsCluster string) Executor
// refuses Op != "revert_pr" when a.Cluster != actionsCluster: fmt.Errorf("actions are not enabled for cluster %q", a.Cluster)
```

- [ ] **Step 1: Write the failing tests**

- `TestClusterGuardRefusesOtherClusters`: a guard over a fake executor with `actionsCluster`
  `platform`:
  - `{Op: suspend, Cluster: prod-a}` errors with the exact text, and the inner executor is never
    called;
  - `{Op: suspend, Cluster: platform}` runs;
  - `{Op: revert_pr, Cluster: prod-a}` runs.
- `TestClusterGuardWithoutActionsCluster`: `actionsCluster: ""` in multi-cluster mode refuses every
  cluster op.
- `TestModelCannotSetActionCluster`: a `submit_findings` payload whose action carries
  `"cluster": "platform"`, in a request on `prod-a`, stamps `prod-a`.
- `TestRemoteFindingActionsAreSuggestions`: `actions.mode: approve`, and a request on `prod-a`
  without actions. The delivered actions have no `ApprovalID`, so there is no Approve button.
- `TestAuditRecordHashUnchangedWithoutCluster`: a record with an empty `Cluster` hashes exactly as
  a golden from `main` (the field is omitted).

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/action ./internal/audit ./internal/investigate -run 'TestClusterGuard|TestModelCannotSetActionCluster|TestRemoteFindingActions|TestAuditRecordHashUnchanged' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- In multi-cluster mode, `serve` wraps the executor with
  `NewClusterGuard(exec, <name of the entry with actions.enabled>)`. In single-cluster mode it adds
  no guard.
- `LoopInvestigator` gets `ActionsCluster func(cluster string) bool`, which decides the effective
  mode per request.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/action/... ./internal/audit/... ./internal/investigate/... ./internal/notify/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/action internal/audit internal/investigate internal/providers internal/notify internal/app
git commit -m "feat(actions): stamp the cluster server-side and refuse remote cluster ops"
```
