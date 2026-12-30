# Multi-cluster 2/5 — Knowledge scope Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** KB entries can be scoped to environments and clusters. A scoped entry never answers an
incident outside its scope, and the ledger records which cluster and environment each outcome came
from.

**Architecture:**

- **Fields.** Two optional frontmatter lists, `environments:` and `clusters:`, flow through
  `okf.Render`, the catalog loader and `providers.KBEntry`.
- **Recall.** Instant recall and near-miss filter on `Request.Environment` and `Request.Cluster`.
  `kb_search` labels mismatched hits instead of hiding them.
- **Curator.** Writes `environments:` only when the `clusters:` registry is on.
- **Ledger.** Events gain `cluster` and `environment`; `Aggregate` gains a per-cluster breakdown.

**Tech Stack:** Go 1.26, bleve (unchanged), `gopkg.in/yaml.v3`.

**Spec:** `docs/superpowers/specs/2026-12-30-multi-cluster-serve-design.md` (§12 ledger and trust
rows, §14).

**Depends on:** plan 1 (`Request.Cluster`, `config.Clusters.Enabled`).

## Global Constraints

- **Absent `environments:` and `clusters:` mean "applies everywhere".** Every existing and seeded
  entry behaves exactly as in v0.25.0.
- **Scoped entries fail closed:** never fire when the incident's environment is unknown (`""`).
- **The curator writes `environments: [<inv.Environment>]` only when `cfg.Clusters.Enabled()`**, and
  never writes `clusters:`.
- **`kb_search` keeps mismatched entries,** labelled exactly
  `scope: environments=<list>; this incident: <env> (does not match)`.
- **Ledger JSON fields are `cluster` and `environment`, `omitempty`.** Old ledgers read back with
  them empty.
- **Trust (`Aggregate.Factor`) stays pooled per entry.** `ByCluster` is display only.
- Public repo: no company names. Commits use the repo identity, with no `Co-Authored-By` trailer.
- Gate before every commit:
  `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`.

## Review Focus

- **An entry scoped `environments: [production]`, an incident with no environment.** It must not
  fire. Task 2 pins it.
- **Environment names compared case-sensitively.** Registry values are operator-written, so exact
  match. Document it, and have `kbvalidate` warn on a value with surrounding whitespace. Task 1 pins
  the warning.
- **`clusters:` set but `environments:` absent.** The entry is cluster-scoped only, and fires on any
  environment of a listed cluster. Task 2 pins it.
- **An old ledger file** without the new fields must load, and every aggregate must be equal to
  before. Task 4 pins it.
- **A runner-up after outcome fallback.** It must be in scope too: the filter sits at the single
  candidate source (`recall.go:203-227`), not on the winner. Task 2 pins it.

## File Structure

| File | Change |
|---|---|
| `internal/catalog/entry.go`, `internal/catalog/load.go` | `Entry.Environments`, `Entry.Clusters`; `entryMeta` tags |
| `internal/providers/providers_forge.go` | `KBEntry.Environments`, `KBEntry.Clusters` |
| `internal/okf/okf.go` | `Render` writes them; `AsEntry` copies them |
| `internal/kbvalidate/kbvalidate.go` | type and whitespace checks |
| `internal/investigate/scope.go` (new) | `entryInScope`, `scopeNote` |
| `internal/investigate/recall.go`, `internal/investigate/kbsearch_tool.go` | the filter and the label |
| `internal/curator/draft.go`, `internal/curator/curator.go` | `Curator.ScopeEnvironments` |
| `internal/outcome/ledger.go` | `Event.Cluster`, `Event.Environment`, `Aggregate.ByCluster` |
| `internal/kbui/handler.go`, `internal/app/kb_cmd.go` | the breakdown |
| `plugins/kb-steward/skills/kb-steward/references/okf-format.md` | the two fields |

---

### Task 1: The `environments:` and `clusters:` frontmatter fields

**Files:**
- Modify: `internal/catalog/entry.go:50-66`, `internal/catalog/load.go:119-131`,
  `internal/providers/providers_forge.go:308-363`, `internal/okf/okf.go:31-108`,
  `internal/kbvalidate/kbvalidate.go:141-230`,
  `plugins/kb-steward/skills/kb-steward/references/okf-format.md:13-31`,
  `website/content/docs/concepts/reviewing-knowledge.md:180-237`
- Test: `internal/okf/okf_test.go`, `internal/catalog/load_test.go`,
  `internal/kbvalidate/kbvalidate_test.go`

**Interfaces:**
- Produces: `catalog.Entry.Environments []string`, `catalog.Entry.Clusters []string`, the same two on
  `providers.KBEntry`, and yaml tags `environments` and `clusters`.

- [ ] **Step 1: Write the failing tests**

- `TestRenderWritesScopeLists` (`okf`): a `KBEntry` with `Environments: []string{"production"}`
  renders the frontmatter line `environments:` followed by `- production`. Empty lists render no key
  at all (byte-compare a scope-less entry against today's golden).
- `TestLoaderReadsScopeLists` (`catalog`): a fixture entry with both lists loads into
  `Entry.Environments` and `Entry.Clusters`.
- `TestAsEntryIsWhatTheLoaderWouldProduce` (existing): extend its fixture with both lists.
- `TestOKFFormatDocMatchesLoader` (existing, `internal/catalog/skillcontract_test.go:78`): fails
  until `okf-format.md` lists both keys.
- `TestValidateScopeLists` (`kbvalidate`):
  - `environments: production`, a scalar, is an error: `environments must be a list`;
  - `clusters: [""]` is an error;
  - `environments: [" production"]` is a warning: `surrounding whitespace`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/okf ./internal/catalog ./internal/kbvalidate -v`
Expected: FAIL on the new and extended tests.

- [ ] **Step 3: Implement the fields, the render, the loader and the validation**

- Document both keys in `okf-format.md` and in the "Anatomy of a proposed entry" section, using
  spec §14's wording.
- Add one sentence: values match the registry's `environment` and `name` exactly.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/okf/... ./internal/catalog/... ./internal/kbvalidate/... ./internal/docsguard/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/catalog internal/providers internal/okf internal/kbvalidate plugins/kb-steward website/content/docs/concepts/reviewing-knowledge.md
git commit -m "feat(okf): scope entries to environments and clusters"
```

### Task 2: Recall and near-miss honour scope

**Files:**
- Create: `internal/investigate/scope.go`, `internal/investigate/scope_test.go`
- Modify: `internal/investigate/recall.go:203-227` (instant-recall candidates) and `:491-504`
  (near-miss candidates)
- Test: `internal/investigate/recall_scope_test.go`

**Interfaces:**
- Produces:

```go
func entryInScope(e catalog.Entry, environment, cluster string) bool
// true when both lists are empty; otherwise every non-empty list must contain the value,
// and an empty value never matches a non-empty list.
```

- [ ] **Step 1: Write the failing tests**

`TestEntryInScope` table:

| Entry environments | Entry clusters | Incident env | Incident cluster | In scope |
|---|---|---|---|---|
| — | — | any | any | true |
| `[production]` | — | `production` | `prod-a` | true |
| `[production]` | — | `staging` | `stg-a` | false |
| `[production]` | — | `""` | `""` | false |
| — | `[prod-a]` | `staging` | `prod-a` | true |
| — | `[prod-a]` | `production` | `prod-b` | false |
| `[production]` | `[prod-a]` | `production` | `prod-b` | false |
| `[Production]` | — | `production` | — | false |

- `TestRecallSkipsOutOfScopeEntry`: the catalog has a staging-scoped entry that would fire for a
  `Request{Environment: "production"}`. `lookup` returns nil. Without scope it returns the entry.
- `TestRecallFallbackRunnerUpIsInScope`: two agreeing entries; the top one is out of scope and the
  runner-up in scope. The runner-up fires.
- `TestNearMissSkipsOutOfScopeEntry`: `nearMiss` never returns an out-of-scope entry.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/investigate -run 'TestEntryInScope|TestRecallSkipsOutOfScope|TestRecallFallbackRunnerUp|TestNearMissSkipsOutOfScope' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

Add `if !entryInScope(h.Entry, req.Environment, req.Cluster) { continue }` beside the `entryActive`
check in both candidate loops.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/investigate/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/investigate
git commit -m "feat(recall): never answer an incident outside an entry's scope"
```

### Task 3: `kb_search` labels mismatched entries

**Files:**
- Modify: `internal/investigate/kbsearch_tool.go:174-251`, `internal/investigate/loop.go:574-578`
  (bind the request's environment and cluster beside the enrichment)
- Test: `internal/investigate/kbsearch_scope_test.go`

**Interfaces:**
- Consumes: `entryInScope` (Task 2).
- Produces:

```go
func (t KBSearchTool) withScope(environment, cluster string) KBSearchTool
func scopeNote(e catalog.Entry, environment, cluster string) string
// "" when in scope or unscoped; else "scope: environments=staging; this incident: production (does not match)"
// (clusters=<list> included when the entry lists clusters)
```

- [ ] **Step 1: Write the failing test**

`TestKBSearchLabelsOutOfScopeHits`: a catalog holding a staging-scoped entry, and the tool bound
with `withScope("production", "prod-a")`. The output contains the entry, followed by the line
`scope: environments=staging; this incident: production (does not match)`. An unscoped entry's
output has no `scope:` line.

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./internal/investigate -run TestKBSearchLabelsOutOfScopeHits -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`renderHits` takes the bound scope and appends `scopeNote` under each hit's path line.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/investigate/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/investigate
git commit -m "feat(kb_search): label entries scoped to another environment"
```

### Task 4: Ledger cluster and environment, and the per-cluster breakdown

**Files:**
- Modify:
  - `internal/outcome/ledger.go:67-136` — `Event` fields;
  - `ledger.go:882-906` and the resolve pairing — `ByCluster`;
  - `ledger.go:1622-1638` — `Aggregate`;
  - `internal/app/investigate.go:1009-1035` — write `Cluster` and `Environment` from the finding;
  - `internal/kbui/handler.go:358`, `internal/app/kb_cmd.go:196-370`.
- Test: `internal/outcome/ledger_cluster_test.go`, `internal/kbui/handler_test.go`,
  `internal/app/kb_cmd_test.go`

**Interfaces:**
- Produces:

```go
// Event
Cluster     string `json:"cluster,omitempty"`
Environment string `json:"environment,omitempty"`
// Aggregate
ByCluster map[string]ClusterCounts `json:",omitempty"` // key: Event.Cluster of the recall open; "" omitted
type ClusterCounts struct{ Recalls, Resolved int }
```

- [ ] **Step 1: Write the failing tests**

- `TestLedgerReadsOldEventsUnchanged`: load a v0.25.0-shaped ledger fixture with no new fields.
  `OpenCounts()` deep-equals a fixture golden, and `ByCluster` is nil for every entry.
- `TestLedgerBreaksDownByCluster`: record:
  - a recall open of `incidents/a.md` on `prod-a` with a resolve;
  - a recall open on `prod-b` without one.

  The result is `ByCluster == {"prod-a": {1,1}, "prod-b": {1,0}}`, and `Recalls == 2`,
  `Resolved == 1` (pooled, unchanged).
- `TestFactorIgnoresByCluster`: `Factor` is equal with and without `ByCluster` populated.
- `TestKBUIShowsClusterBreakdown`: the outcome view of `a.md` renders `prod-a 1/1 · prod-b 0/1`.
- `TestKBCmdJSONHasByCluster`: `writeHitsJSON` emits `"by_cluster": {"prod-a": {"recalls": 1, "resolved": 1}, …}`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/outcome ./internal/kbui ./internal/app -run 'TestLedgerReadsOld|TestLedgerBreaksDown|TestFactorIgnores|TestKBUIShowsCluster|TestKBCmdJSONHasByCluster' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- `applyOpenLocked` increments `ByCluster[e.Cluster].Recalls` when the open is counted and
  `e.Cluster != ""`.
- The resolve pairing looks up the paired open's `Cluster` and increments `Resolved` there.
- The open writer sets `Cluster` and `Environment` from `found.Cluster` and `found.Environment`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/outcome/... ./internal/kbui/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/outcome internal/kbui internal/app
git commit -m "feat(outcome): record each outcome's cluster and environment"
```

### Task 5: The curator scopes learned entries in multi-cluster mode

**Files:**
- Modify: `internal/curator/curator.go:49-60` (field), `internal/curator/draft.go:116-135`,
  `internal/app/curator.go` (`BuildCurator` sets the field)
- Test: `internal/curator/draft_scope_test.go`

**Interfaces:**
- Produces: `Curator.ScopeEnvironments bool`. When true and `inv.Environment != ""`, the draft
  `KBEntry.Environments = []string{inv.Environment}`.

- [ ] **Step 1: Write the failing tests**

- `TestDraftScopesEnvironmentInMultiClusterMode`: `ScopeEnvironments: true` and
  `inv.Environment = "production"` give `Environments == []string{"production"}` and empty
  `Clusters`.
- `TestDraftLeavesSingleClusterEntriesUnscoped`: `ScopeEnvironments: false` with the same
  investigation gives empty `Environments`, and the rendered entry is byte-identical to today's
  golden.
- `TestDraftUnknownEnvironmentStaysUnscoped`: `ScopeEnvironments: true` with
  `inv.Environment = ""` gives empty `Environments`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/curator -run TestDraft.*Scope -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`BuildCurator` sets `cur.ScopeEnvironments = cfg.Clusters.Enabled()`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/curator/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/curator internal/app
git commit -m "feat(curator): scope learned entries to their environment"
```
