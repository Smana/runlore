# Multi-cluster 4/5 — Signal scope Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Metrics and logs queries in a multi-cluster investigation stay on the incident's cluster.
They are hinted always, flagged when results span clusters, and enforced server-side when the
operator opts in and the backend supports it.

**Architecture:**

- **Per-request scope.** The entry's scope maps travel on the request context, beside the existing
  `logs.WithIncidentNamespace`.
- **Hint.** The seed prompt gets a trusted scope line.
- **Flag.** The query tools append a note when results carry more than one value of a scope key.
- **Enforce.** The backend clients turn the scope into each backend's own server-side filter.

**Tech Stack:** Go 1.26; VictoriaMetrics `extra_label`; VictoriaLogs `extra_filters` (repeatable);
Loki stream selectors; Elasticsearch `bool.filter`.

**Spec:** `docs/superpowers/specs/2026-12-30-multi-cluster-serve-design.md` (§13).

**Depends on:** plans 1 and 3 (`ClusterScope`, `Request.Cluster`, routing).

## Global Constraints

- **Default `metrics.scope` and `logs.scope` is `hint`.** `enforce` is opt-in.
- **`metrics.scope: enforce` requires `metrics.flavor: victoriametrics`.** Validation error text:
  `metrics.scope: enforce needs metrics.flavor: victoriametrics (Prometheus ignores extra_label, so the scope would not apply)`.
- **Seed line, exact shape, outside the untrusted `alert` block:**

  ```text
  Cluster: <name> (environment: <env>). Filter every metrics query on {<k>="<v>",…} and every logs query on <k>="<v>" ….
  ```

  Keys are sorted. The line appears only when `Request.Cluster != ""`.
- **Flag, exact shape, last line of the tool result:**

  ```text
  Note: these results cover <k>=<v1>, <v2>; this incident is on <k>=<v>.
  ```

  It is emitted only when some scope key has a value other than the incident's.
- **VictoriaMetrics:** one `extra_label=<k>=<v>` per scope key, on every request `get` sends.
- **VictoriaLogs:** one `extra_filters` per scope, as the JSON object `{"<k>":"<v>",…}`. The
  namespace limit switches from `form.Set` to `form.Add`.
- **Single-cluster mode: no scope on the context.** No line, no flag, no filter. Byte-identical
  requests.
- Public repo: no company names. Commits use the repo identity, with no `Co-Authored-By` trailer.
- Gate before every commit:
  `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`.

## Review Focus

- **The namespace limit and the cluster scope together on VictoriaLogs.** Both filters must reach
  the server. Today's `form.Set` would make the second overwrite the first. Task 4 pins it.
- **A scope key with a value containing a quote or a backslash.** Every backend must quote it.
  Task 3 (metrics) and Task 4 (logs) pin it.
- **A metrics result with no series** gets no flag. A scalar result (`count(...)`) has no labels,
  so it gets no flag either. Task 3 pins it.
- **Loki `enforce` on a query with several stream selectors** (a binary `or`). Every selector gets
  the matchers, as the namespace limit already does. Task 4 pins it.
- **`alert_rule` and `discover_metrics` go through the same client,** so enforcement applies to
  `label/values` too. Task 3 pins it.

## File Structure

| File | Responsibility |
|---|---|
| `internal/config/config_sources.go` | `MetricsConfig.Scope`, `LogsConfig.Scope`; validation |
| `internal/signalscope/signalscope.go` (new) | `Scope`, `With`, `From`, `Flag` |
| `internal/investigate/clusterscope.go` | `ClusterScope.Signals signalscope.Scope` |
| `internal/investigate/loop.go` | context binding, seed line |
| `internal/metrics/prometheus/prometheus.go` | `extra_label` |
| `internal/investigate/query_tools.go` | the flag on metrics and logs results |
| `internal/logs/victorialogs/victorialogs.go`, `internal/logs/loki/limit.go`, `internal/logs/elasticsearch/limit.go` | enforcement |

---

### Task 1: The `scope` settings

**Files:**
- Modify: `internal/config/config_sources.go:60-133`, `internal/config/rules.go:115-116`,
  `internal/config/config_validate.go`, `deploy/helm/runlore/values.schema.json` (regenerated),
  `website/content/docs/configuration/configuration.md` (`metrics` and `logs` sections)
- Test: `internal/config/config_scope_test.go`

**Interfaces:**
- Produces: `MetricsConfig.Scope string `yaml:"scope"``, `LogsConfig.Scope string `yaml:"scope"``,
  and the constants `ScopeHint = "hint"`, `ScopeEnforce = "enforce"`.

- [ ] **Step 1: Write the failing tests**

`TestScopeValidation` table via `loadString`:

| YAML | Result |
|---|---|
| `metrics: {url: http://vm:8428, scope: enforce, flavor: victoriametrics}` | ok |
| `metrics: {url: http://p:9090, scope: enforce}` | error, exact text from Global Constraints |
| `metrics: {url: http://p:9090, scope: enforce, flavor: prometheus}` | the same error |
| `logs: {url: http://vl:9428, scope: enforce}` | ok |
| `metrics: {scope: strict}` | rule error naming `metrics.scope` |
| nothing set | ok, and `Scope` reads `""`, meaning hint |

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/config -run TestScopeValidation -v`
Expected: FAIL.

- [ ] **Step 3: Implement the fields, the rules and the check**

Add `oneOf("metrics.scope", "hint", "enforce")` and `oneOf("logs.scope", …)`. The flavor check goes
in `validateLogs`'s sibling for metrics, or a new `validateMetrics` added to `Validate`.

- [ ] **Step 4: Regenerate the schema and run the tests**

Run: `go test ./internal/config -run TestSchemaIsUpToDate -update && go test ./internal/config/... ./internal/docsguard/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/config deploy/helm/runlore/values.schema.json website/content/docs/configuration/configuration.md
git commit -m "feat(config): add metrics.scope and logs.scope"
```

### Task 2: The scope on the context, and the seed line

**Files:**
- Create: `internal/signalscope/signalscope.go`, `internal/signalscope/signalscope_test.go`
- Modify: `internal/investigate/clusterscope.go` (field `Signals`), `internal/app/clusterscope.go`
  (fill it from `entry.MetricsScope()` and `entry.LogsScope()` when the registry is on),
  `internal/investigate/loop.go:396` (bind it) and `:1884-1925` (the seed line)
- Test: `internal/investigate/seed_scope_test.go`

**Interfaces:**
- Produces:

```go
package signalscope
type Scope struct {
	Cluster, Environment string
	Metrics, Logs        map[string]string
}
func (s Scope) Empty() bool
func With(ctx context.Context, s Scope) context.Context
func From(ctx context.Context) (Scope, bool)
func MetricsSelector(m map[string]string) string // {a="x",b="y"}, keys sorted, values strconv.Quote'd
func LogsFilter(m map[string]string) string      // a="x" b="y", keys sorted
func Flag(key string, seen []string, want string) string // the Note line; "" when seen ⊆ {want}
```

- [ ] **Step 1: Write the failing tests**

- `TestMetricsSelector`: `{cluster: prod-a, env: prd}` gives `{cluster="prod-a",env="prd"}`, and
  `{cluster: a"b}` gives `{cluster="a\"b"}`.
- `TestFlag`:

| `seen` | `want` | Result |
|---|---|---|
| `["prod-a"]` | `prod-a` | `""` |
| `["prod-a","prod-b"]` | `prod-a` | `Note: these results cover cluster=prod-a, prod-b; this incident is on cluster=prod-a.` |
| `["prod-b"]` | `prod-a` | `Note: these results cover cluster=prod-b; this incident is on cluster=prod-a.` |
| `[]` | `prod-a` | `""` |

- `TestSeedScopeLine`:
  - a request on `prod-a` (`production`) with metrics scope `{cluster: prod-a}` gets the exact line
    from Global Constraints;
  - the line sits after the closing untrusted delimiter;
  - a request with `Cluster == ""` gets no `Cluster:` line, and its seed is byte-identical to the
    golden from `main`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/signalscope ./internal/investigate -run 'TestMetricsSelector|TestFlag|TestSeedScopeLine' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

The loop binds `signalscope.With(ctx, scope.Signals)` beside `logs.WithIncidentNamespace`, only when
`!scope.Signals.Empty()`. `seedPrompt` takes the scope through `seedContext`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/signalscope/... ./internal/investigate/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/signalscope internal/investigate internal/app
git commit -m "feat(investigate): tell the model which cluster to filter on"
```

### Task 3: Metrics: flag mixed results, enforce with `extra_label`

**Files:**
- Modify: `internal/metrics/prometheus/prometheus.go:286-295` (`get`), its constructor
  (`WithScopeEnforcement(bool)`), `internal/app/investigate.go` (wire it when
  `cfg.Metrics.Scope == "enforce"`), `internal/investigate/query_tools.go:121-260` (the flag)
- Test: `internal/metrics/prometheus/scope_test.go`, `internal/investigate/query_scope_test.go`

**Interfaces:**
- Consumes: `signalscope.From`, `signalscope.Flag` (Task 2).
- Produces: `func (c *Client) WithScopeEnforcement(on bool) *Client`.

- [ ] **Step 1: Write the failing tests**

- `TestExtraLabelOnEveryRequest`: an `httptest` server records query strings. With enforcement on
  and the scope `{cluster: prod-a, env: prd}` on the context, `Query`, `QueryRange` and
  `LabelValues` each send `extra_label=cluster=prod-a` and `extra_label=env=prd`.
- `TestNoExtraLabelWithoutScopeOrEnforcement`: enforcement off sends none, and so does a context
  without scope.
- `TestExtraLabelQuotesNothingButEncodes`: a value `a"b` arrives URL-decoded as
  `extra_label=cluster=a"b`.
- `TestQueryMetricsFlagsMixedClusters`: a fake provider returns series with `cluster` values
  `prod-a` and `prod-b`. With the scope `{cluster: prod-a}`, the tool output ends with the Note line.
- `TestQueryMetricsNoFlagForScalar`: a scalar result gets no Note.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/metrics/... ./internal/investigate -run 'TestExtraLabel|TestNoExtraLabel|TestQueryMetrics.*Flag|TestQueryMetricsNoFlag' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- `get` adds `v.Add("extra_label", k+"="+val)` per sorted key when enforcement is on and a scope is
  present.
- The tools gather each metrics scope key's distinct values from the result series' labels and
  append `Flag` per key.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/metrics/... ./internal/investigate/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/metrics internal/investigate internal/app
git commit -m "feat(metrics): flag results from other clusters, and enforce the scope on VictoriaMetrics"
```

### Task 4: Logs: flag mixed results, enforce on three backends

**Files:**
- Modify:
  - `internal/logs/victorialogs/victorialogs.go:304-320` — `Set` becomes `Add`, plus the scope
    `extra_filters`;
  - `internal/logs/loki/limit.go:28-69` — scope matchers;
  - `internal/logs/elasticsearch/limit.go:23-43` — `term` filters;
  - each client's constructor — `WithScopeEnforcement(bool)`;
  - `internal/app/investigate.go:190-240` — wiring;
  - `internal/investigate/query_tools.go:567-600` — the flag over `LogLine.Fields`.
- Test: `internal/logs/victorialogs/scope_test.go`, `internal/logs/loki/scope_test.go`,
  `internal/logs/elasticsearch/scope_test.go`, `internal/investigate/query_logs_scope_test.go`

**Interfaces:**
- Consumes: `signalscope.From`, `signalscope.Flag`.
- Produces: `WithScopeEnforcement(on bool)` on each of the three logs clients.

- [ ] **Step 1: Write the failing tests**

- `TestVictoriaLogsSendsBothFilters`:
  - namespace limit `["apps"]` and scope `{cluster: prod-a}`;
  - the form has two `extra_filters` values: `"namespace":in("apps")` and `{"cluster":"prod-a"}`.
- `TestVictoriaLogsNamespaceOnlyUnchanged`: without scope, the form encodes byte-identically to
  `main`.
- `TestLokiAddsScopeToEverySelector`: `{app="x"} or {app="y"}` with the scope `{cluster: prod-a}`
  becomes `{app="x",cluster="prod-a"} or {app="y",cluster="prod-a"}`.
- `TestElasticsearchAddsScopeTerms`: the body's `bool.filter` holds
  `{"term": {"cluster": "prod-a"}}` beside the namespace `terms`.
- `TestQueryLogsFlagsMixedClusters`: lines whose `Fields["cluster"]` are `prod-a` and `prod-b`, with
  the scope `{cluster: prod-a}`, end with the Note line.
- `TestLogsScopeQuoting`: a value `a"b` is escaped correctly by every backend: JSON in VictoriaLogs,
  `strconv.Quote` in Loki, JSON in Elasticsearch.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/logs/... ./internal/investigate -run 'Scope|TestQueryLogsFlags' -v`
Expected: FAIL.

- [ ] **Step 3: Implement each backend beside its namespace limit**

Reuse `addMatcher` for Loki. For Elasticsearch, use the `exactField` resolution for `keyword`
sub-fields.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/logs/... ./internal/investigate/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/logs internal/investigate internal/app
git commit -m "feat(logs): flag lines from other clusters, and enforce the scope"
```
