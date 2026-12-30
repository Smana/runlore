# Multi-cluster 1/5 — Registry and clients Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A `clusters:` registry RunLore can build authenticated Kubernetes and AWS clients from,
usable by `lore investigate --cluster`, `lore status --cluster` and `lore clusters`; `serve` refuses
it until plan 3.

**Architecture:**

- A new package `internal/clusters` turns one `config.ClusterEntry` into a `*rest.Config`:
  - four auth types;
  - an in-process EKS token behind client-go's `TokenSourceWrapTransport`;
  - assumed-role AWS credentials cached per role ARN and region.
- `BuildModelAndTools` splits into shared tools and a per-cluster `investigate.ClusterScope`.
- Single-cluster mode becomes a registry of one, named `""`, with an unchanged tool set.

**Tech Stack:** Go 1.26, client-go v0.37.0, aws-sdk-go-v2 (`service/sts` and `credentials`, now
direct dependencies), smithy-go, `golang.org/x/oauth2` (`TokenSource`, already indirect).

**Spec:** `docs/superpowers/specs/2026-12-30-multi-cluster-serve-design.md` (§4–§6, §8, §11, §15,
§16 CLI).

## Global Constraints

- **Public repo.** No company names, account ids, cluster names or hostnames. Use `111122223333`,
  `prod-a`, `example.net`.
- **Single-cluster mode is byte-identical to v0.25.0:** same tool names in the same order, same keys.
- **No secret in config.** Tokens and kubeconfigs are file paths; `ca_data` is allowed inline (a CA
  is public).
- **Entry name pattern:** `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`.
- **EKS token** = `"k8s-aws-v1." + base64.RawURLEncoding(presigned GetCallerIdentity URL)`:
  - headers `x-k8s-aws-id: <cloud.cluster_name>` and `X-Amz-Expires: 60`;
  - cached 10 minutes.
- **Role session name:** `"runlore-" + $POD_NAME`, cut to 64 characters; `"runlore"` when unset.
- **Errors** wrap with `%w`; `context.Context` comes first on I/O functions; exported symbols have
  doc comments.
- **Commits** use the repo's configured identity (check `git config user.email` is the personal
  one) and carry **no** `Co-Authored-By` trailer.
- **Gate before every commit:**
  `go build ./... && go vet ./... && go test ./... && gofmt -l . && hack/lint.sh`. `gofmt` prints
  nothing; lint reports `0 issues`.

## Review Focus

- **A kubeconfig context using `exec` or `auth-provider`** must fail startup naming the context.
  Never fall back to in-cluster config. Task 4 pins it.
- **`server` is a proxy's in-cluster DNS name and `tls_server_name` names the real certificate.**
  TLS must verify against `tls_server_name` with the entry CA, and fail without it. Task 4 pins it.
- **Two entries share one role ARN and region.** They must make one `AssumeRole`. A different
  region must get its own credentials. Task 3 pins it.
- **An EKS token refresh fails.** The error must reach the caller, so it becomes a gap, rather than
  a stale token being reused. Task 2 pins it.
- **`--cluster` and `--kube-context` together** are a usage error, not a silent precedence. Task 8
  pins it.

## File Structure

| File | Responsibility |
|---|---|
| `internal/config/config_clusters.go` (new) | `Clusters`, `ClusterEntry` and children; defaults as methods; `validateClusters` |
| `internal/config/config_sources.go` | `Cloud` gains `RoleARN` |
| `internal/clusters/ekstoken.go` (new) | `EKSTokenSource`, `stsPresigner` |
| `internal/clusters/awscreds.go` (new) | `RoleCache`, `SessionName` |
| `internal/clusters/restconfig.go` (new) | `RestConfig(entry, sources)` for the four auth types |
| `internal/clusters/probe.go` (new) | `Probe`, `RequiredPermissions` |
| `internal/investigate/clusterscope.go` (new) | `ClusterScope`, `ClusterScopes` |
| `internal/app/clusterscope.go` (new) | `BuildClusterScope`, `clusterTarget`, the shared/cluster split |
| `internal/app/clusters_cmd.go` (new) | `lore clusters` |
| `internal/providers/cloud/aws/aws.go` | `NewWithConfig` |

---

### Task 1: The `clusters:` config block

**Files:**
- Create: `internal/config/config_clusters.go`, `internal/config/config_clusters_test.go`
- Modify: `internal/config/config.go:19-55` (field `Clusters Clusters `yaml:"clusters"``),
  `internal/config/config_validate.go:418-433` (append `c.validateClusters`),
  `internal/config/rules.go:107-120`, `internal/config/config_sources.go:230-236`
  (`RoleARN string `yaml:"role_arn"`` on `Cloud`)
- Regenerate: `deploy/helm/runlore/values.schema.json`

**Interfaces:**
- Produces:

```go
const (
	ClusterAuthInCluster       = "in_cluster"
	ClusterAuthEKS             = "eks"
	ClusterAuthBearerTokenFile = "bearer_token_file"
	ClusterAuthKubeconfig      = "kubeconfig"
)
type Clusters struct {
	ClusterLabels            []string       `yaml:"cluster_labels"`
	MaxInvestigationsPerHour int            `yaml:"max_investigations_per_hour"`
	Registry                 []ClusterEntry `yaml:"registry"`
}
func (c Clusters) Enabled() bool      // len(c.Registry) > 0
func (c Clusters) Labels() []string   // ClusterLabels, or []string{"cluster"} when empty
func (c Clusters) Entry(name string) (ClusterEntry, bool)

type ClusterEntry struct {
	Name          string            `yaml:"name"`
	Environment   string            `yaml:"environment"`
	Server        string            `yaml:"server"`
	TLSServerName string            `yaml:"tls_server_name"`
	CAFile        string            `yaml:"ca_file"`
	CAData        string            `yaml:"ca_data"`
	ProxyURL      string            `yaml:"proxy_url"`
	Auth          ClusterAuth       `yaml:"auth"`
	Cloud         *Cloud            `yaml:"cloud"`      // nil: no cloud tools (in_cluster inherits the top-level cloud)
	GitOps        ClusterGitOps     `yaml:"gitops"`
	Scope         ClusterScopeLabels `yaml:"scope"`
	Actions       ClusterActions    `yaml:"actions"`
	MaxInvestigationsPerHour int    `yaml:"max_investigations_per_hour"`
}
type ClusterAuth struct {
	Type       string            `yaml:"type"`
	TokenFile  string            `yaml:"token_file"`
	Kubeconfig ClusterKubeconfig `yaml:"kubeconfig"`
}
type ClusterKubeconfig struct{ Path, Context string } // yaml: path, context
type ClusterGitOps struct {
	Engine string `yaml:"engine"`
	Watch  *bool  `yaml:"watch"`
}
type ClusterScopeLabels struct {
	Metrics map[string]string `yaml:"metrics"`
	Logs    map[string]string `yaml:"logs"`
}
type ClusterActions struct{ Enabled bool `yaml:"enabled"` }

func (e ClusterEntry) MetricsScope() map[string]string // Scope.Metrics, or {"cluster": e.Name}
func (e ClusterEntry) LogsScope() map[string]string    // Scope.Logs, or {"cluster": e.Name}
func (e ClusterEntry) CloudFor(top Cloud) *Cloud       // e.Cloud; for in_cluster with nil Cloud, &top when top.Provider != ""
func (e ClusterEntry) Engine(top GitOps) string        // GitOps.Engine, or top's engine
func (e ClusterEntry) Cap(c Clusters) int              // MaxInvestigationsPerHour, or c.MaxInvestigationsPerHour
```

- [ ] **Step 1: Write the failing tests**

`TestClustersValidate` is table-driven over `loadString(t, yaml)` (helper in
`config_factory_test.go:24`). One valid base `eks` entry, then one mutation per row, each with the
expected error substring. The rows below are a sample: implement every rule of spec §5's validation
table except `metrics.scope: enforce` (plan 4, Task 1), with one row per rule:

| Row | Mutation | Error contains |
|---|---|---|
| valid | — | no error |
| no environment | `environment: ""` | `clusters.registry[0].environment` |
| duplicate | two entries named `prod-a` | `duplicate cluster name "prod-a"` |
| bad name | `name: "prod|a"` | `clusters.registry[0].name` |
| two in_cluster | two `auth.type: in_cluster` entries | `at most one in_cluster entry` |
| in_cluster with server | `in_cluster` plus `server:` | `clusters.registry[0].server` |
| eks without role | delete `cloud.role_arn` | `clusters.registry[0].cloud.role_arn` |
| both CAs | `ca_file` and `ca_data` | `ca_file and ca_data` |
| kubeconfig with server | `type: kubeconfig`, `kubeconfig.path`, `server:` | `clusters.registry[0].server` |
| bad proxy | `proxy_url: ftp://p:1` | `clusters.registry[0].proxy_url` |
| remote actions | `actions.enabled: true` on the `eks` entry | `actions.enabled` |
| empty label | `cluster_labels: [""]` | `clusters.cluster_labels[0]` |
| unknown auth | `auth.type: exec` | `clusters.registry.*.auth.type`-style rule error from `checkRules` |

`TestClustersDefaults` asserts:

```go
c := Clusters{Registry: []ClusterEntry{{Name: "prod-a"}}}
require.Equal(t, []string{"cluster"}, c.Labels())
require.Equal(t, map[string]string{"cluster": "prod-a"}, c.Registry[0].MetricsScope())
top := Cloud{Provider: "aws", Region: "eu-west-1"}
require.Nil(t, ClusterEntry{Auth: ClusterAuth{Type: "eks"}}.CloudFor(top))
require.Equal(t, &top, ClusterEntry{Auth: ClusterAuth{Type: "in_cluster"}}.CloudFor(top))
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/config -run 'TestClusters' -v`
Expected: FAIL (undefined `Clusters`).

- [ ] **Step 3: Implement the types and `func (c *Config) validateClusters() error`**

- Use `errors.Join` of every problem, prefixing paths as in the table.
- Add rules to the `Rules()` table:
  - `oneOf("clusters.registry.*.auth.type", "in_cluster", "eks", "bearer_token_file", "kubeconfig")`
  - `oneOf("clusters.registry.*.cloud.provider", CloudAWS, CloudGCP)`
  - `oneOf("clusters.registry.*.gitops.engine", "flux", "argocd")`
- Empty values are accepted by `oneOf`, so `validateClusters` checks that `auth.type` is set.
- `Clusters` decodes with the strict loader, like every other block. Add a `knownKeys` call only if
  you write a custom `UnmarshalYAML` (`config_sources.go:349-352`).

- [ ] **Step 4: Regenerate the schema, then run the tests**

Run: `go test ./internal/config -run TestSchemaIsUpToDate -update && go test ./internal/config/...`
Expected: PASS, and `values.schema.json` gains `config.clusters`.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/config deploy/helm/runlore/values.schema.json
git commit -m "feat(config): add the clusters registry block"
```

### Task 2: In-process EKS token

**Files:**
- Create: `internal/clusters/doc.go` (package comment: what a registry entry becomes),
  `internal/clusters/ekstoken.go`, `internal/clusters/ekstoken_test.go`
- Modify: `go.mod` (`service/sts`, `credentials`, `golang.org/x/oauth2` become direct)

**Interfaces:**
- Produces:

```go
type Presigner interface {
	PresignGetCallerIdentity(ctx context.Context, clusterName string) (url string, err error)
}
func NewSTSPresigner(cfg aws.Config) Presigner
func NewEKSTokenSource(p Presigner, clusterName string, now func() time.Time) *EKSTokenSource
func (s *EKSTokenSource) Token() (*oauth2.Token, error) // satisfies oauth2.TokenSource
const EKSTokenTTL = 10 * time.Minute
```

- [ ] **Step 1: Write the failing tests**

```go
func TestEKSTokenFormat(t *testing.T) {
	p := &fakePresigner{url: "https://sts.eu-central-1.amazonaws.com/?Action=GetCallerIdentity&X-Amz-Signature=x"}
	tok, err := NewEKSTokenSource(p, "prod-a-eks", time.Now).Token()
	require.NoError(t, err)
	require.Equal(t, "k8s-aws-v1."+base64.RawURLEncoding.EncodeToString([]byte(p.url)), tok.AccessToken)
	require.Equal(t, "prod-a-eks", p.lastCluster)
}
```

- `TestEKSTokenCachedTenMinutes`: with a fake clock, a token at `t0` and at `t0+9m59s` presigns
  once (`p.calls == 1`); at `t0+10m` it presigns again (`p.calls == 2`).
- `TestEKSTokenRefreshFailureIsReturned`: after a successful token at `t0`, the presigner fails. At
  `t0+10m`, `Token()` returns an error wrapping the presigner's (`errors.Is`) and no token.
- `TestSTSPresignerSignsClusterHeader`: `NewSTSPresigner` over
  `aws.Config{Region: "eu-central-1", Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")}`.
  The returned URL's host is `sts.eu-central-1.amazonaws.com`, its `Action` is
  `GetCallerIdentity`, and its `X-Amz-SignedHeaders` contains `x-k8s-aws-id`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/clusters -run 'TestEKSToken|TestSTSPresigner' -v`
Expected: FAIL (package does not exist).

- [ ] **Step 3: Implement**

- `stsPresigner` wraps `sts.NewPresignClient(sts.NewFromConfig(cfg))` and calls
  `PresignGetCallerIdentity`. Its `PresignOptions.ClientOptions` append `APIOptions`
  `smithyhttp.SetHeaderValue("x-k8s-aws-id", clusterName)` and
  `smithyhttp.SetHeaderValue("X-Amz-Expires", "60")`.
- `Token()` presigns under a 10 s context.
- Guard the cache with a mutex. The returned `oauth2.Token` has `TokenType: "Bearer"` and
  `Expiry: issued + EKSTokenTTL`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/clusters -v`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add go.mod go.sum internal/clusters
git commit -m "feat(clusters): mint EKS tokens in process"
```

### Task 3: Assumed-role credentials, cached per role and region

**Files:**
- Create: `internal/clusters/awscreds.go`, `internal/clusters/awscreds_test.go`

**Interfaces:**
- Produces:

```go
func SessionName(podName string) string
func NewRoleCache(base aws.Config, sessionName string, newSTS func(aws.Config) stscreds.AssumeRoleAPIClient) *RoleCache
func (c *RoleCache) Config(roleARN, region string) aws.Config // Region set; Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(...)); memoised per (roleARN, region)
```

- [ ] **Step 1: Write the failing tests**

- `TestRoleCacheSharesOneAssumeRole`: `Config("arn:aws:iam::111122223333:role/r", "eu-central-1")`
  twice, then `Retrieve` on both configs' `Credentials`. The fake `AssumeRole` is called once, with
  `RoleArn` equal to the ARN and `RoleSessionName == "runlore-pod-0"`.
- `TestRoleCacheSeparatesRegions`: the same ARN in `eu-central-1` and `eu-west-1` calls the fake
  twice, and each config carries its own `Region`.
- `TestSessionName` cases:

| Input | Output |
|---|---|
| `""` | `"runlore"` |
| `"pod-0"` | `"runlore-pod-0"` |
| 70 × `"a"` | a 64-character string prefixed `"runlore-"` |

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/clusters -run 'TestRoleCache|TestSessionName' -v`
Expected: FAIL.

- [ ] **Step 3: Implement with a mutex-guarded `map[[2]string]aws.Config`**

`newSTS` defaults to `func(c aws.Config) stscreds.AssumeRoleAPIClient { return sts.NewFromConfig(c) }`
when nil. The base config's region is overridden by `region`, so STS is called regionally.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/clusters -v`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/clusters
git commit -m "feat(clusters): cache assumed-role credentials per role and region"
```

### Task 4: A `rest.Config` for each auth type

**Files:**
- Create: `internal/clusters/restconfig.go`, `internal/clusters/restconfig_test.go`,
  `internal/clusters/testcert_test.go` (helper: a test CA and a leaf certificate for a given DNS
  name, from `crypto/x509`)

**Interfaces:**
- Consumes: `NewEKSTokenSource`, `NewSTSPresigner` (Task 2); `RoleCache` (Task 3); `config.ClusterEntry` (Task 1).
- Produces:

```go
type Sources struct {
	InCluster func() (*rest.Config, error) // rest.InClusterConfig in production
	Roles     *RoleCache                    // required for eks entries
	UserAgent string                        // "runlore/<version>"
	Presign   func(aws.Config) Presigner    // NewSTSPresigner in production; a fake in tests
}
func RestConfig(e config.ClusterEntry, s Sources) (*rest.Config, error)
```

- [ ] **Step 1: Write the failing tests**

Each test starts an `httptest.NewUnstartedServer` that answers `/version` with
`{"major":"1","minor":"35"}`. Its TLS uses a leaf for `api.example.net` signed by the test CA, and
it records the `Authorization` header.

| Test | Entry | Expectation |
|---|---|---|
| `TestRestConfigVerifiesAgainstTLSServerName` | `bearer_token_file` (temp file `t0k3n`), `server: srv.URL`, `tls_server_name: api.example.net`, `ca_data: <test CA PEM>` | `kubernetes.NewForConfig(cfg)` then `Discovery().ServerVersion()` succeeds; the server saw `Bearer t0k3n` |
| `TestRestConfigFailsWithoutTLSServerName` | same, no `tls_server_name` | `ServerVersion()` errors with an x509 hostname error |
| `TestRestConfigEKSSendsToken` | `eks` with a fake `Presign` | the server saw a header prefixed `Bearer k8s-aws-v1.` |
| `TestRestConfigRefusesExecKubeconfig` | `kubeconfig` file whose user has `exec:` | error contains `context "ctx" uses exec`; no config returned |
| `TestRestConfigRefusesAuthProvider` | `kubeconfig` user with `auth-provider:` | error contains `uses auth-provider` |
| `TestRestConfigRefusesMissingContext` | `kubeconfig.context: nope` | error contains `context "nope" not found` |
| `TestRestConfigUnreadableCA` | `ca_file: /nonexistent` | error wraps `fs.ErrNotExist` |
| `TestRestConfigProxy` | `proxy_url: http://127.0.0.1:3128` | `cfg.Proxy(req)` returns that URL |
| `TestRestConfigUserAgent` | any | `cfg.UserAgent == "runlore/test (cluster prod-a)"` |

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/clusters -run TestRestConfig -v`
Expected: FAIL.

- [ ] **Step 3: Implement `RestConfig`**

- `in_cluster` → `s.InCluster()`.
- `kubeconfig` → `clientcmd.LoadFromFile`, look up the context and its `AuthInfo`, refuse `Exec` or
  `AuthProvider`, then build with `clientcmd.NewNonInteractiveClientConfig(...).ClientConfig()`.
- `eks` and `bearer_token_file`:
  - set `Host`, plus `TLSClientConfig{ServerName, CAFile or CAData}`;
  - `eks` adds `WrapTransport = transport.TokenSourceWrapTransport(NewEKSTokenSource(s.Presign(s.Roles.Config(roleARN, region)), clusterName, time.Now))`;
  - `bearer_token_file` sets `BearerTokenFile` after an `os.Stat`.
- All types: `Proxy = http.ProxyURL(u)` when `proxy_url` is set, and `UserAgent`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/clusters -v`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/clusters
git commit -m "feat(clusters): build a client config for each auth type"
```

### Task 5: Shared tools and per-cluster scopes

**Files:**
- Create: `internal/investigate/clusterscope.go`, `internal/investigate/clusterscope_test.go`,
  `internal/app/clusterscope.go`, `internal/app/clusterscope_test.go`
- Modify:
  - `internal/app/investigate.go:44-370` — split `BuildModelAndTools`; `Deps` gains `Scopes`;
    `BuildInvestigator` sets `li.Scopes`.
  - `internal/investigate/loop.go:203-229` — `LoopInvestigator.Scopes` replaces `KindScope`.
  - `loop.go:550-585` — tools = shared + scope.
  - `loop.go:1727-1742` — `inv.Cluster = cmp.Or(req.Cluster, req.Labels["cluster"])`.
  - `internal/investigate/investigate.go:49-75` — `Request.Cluster`, documented as the resolved
    registry name, `""` in single-cluster mode.
  - `internal/app/investigate_cmd.go`, `internal/app/curator.go:265` and `internal/eval/eval.go`
    callers.

**Interfaces:**
- Produces:

```go
// package investigate
type ClusterScope struct {
	Name        string
	Environment string
	Tools       []Tool             // the cluster-bound tools of spec §8, in today's registration order
	Culprit     CulpritChecker     // nil without a cluster reader
	KindScope   providers.KindScoper
}
type ClusterScopes map[string]ClusterScope
func (s ClusterScopes) For(name string) (ClusterScope, bool)
func SingleScope(sc ClusterScope) ClusterScopes // {"": sc}

// package app
type clusterTarget struct {
	Entry   config.ClusterEntry // Name "" in single-cluster mode
	Rest    *rest.Config        // nil: no cluster access (no cluster tools)
	Network bool                // bind cfg.Network (in_cluster entry, or single-cluster mode)
}
func BuildClusterScope(ctx context.Context, cfg *config.Config, t clusterTarget, roles *clusters.RoleCache, metrics *telemetry.Metrics, log *slog.Logger) (investigate.ClusterScope, providers.GitOpsProvider)
// BuildModelAndTools keeps its signature and its result: shared tools followed by the "" scope's tools.
```

- [ ] **Step 1: Write the characterisation test first, against today's code**

`TestSingleClusterToolNamesUnchanged` in `internal/app/clusterscope_test.go`:

- `KUBECONFIG` points at a temp kubeconfig with server `https://127.0.0.1:1`, so clients build
  without dialling.
- The config sets `metrics.url`, `logs.url`, `cloud.provider: ""` and `gitops.engine: flux`.
- It collects the `Name()` of every tool `BuildModelAndTools` returns and asserts the exact list,
  copied from a run on `main` before the refactor.

Run it now:

Run: `go test ./internal/app -run TestSingleClusterToolNamesUnchanged -v`
Expected: PASS (it pins today's behaviour).

- [ ] **Step 2: Write the failing scope tests**

- `TestClusterScopesFor`: `SingleScope(sc).For("")` returns `sc, true`; `For("x")` returns `false`.
- `TestLoopUsesTheRequestsScope` (`internal/investigate`):
  - two scopes, `a` with a fake tool `ta` and `b` with `tb`, plus one shared tool `s`;
  - a scripted model records the tool specs it is offered;
  - `Request{Cluster: "b"}` is offered `s` and `tb`, never `ta`.
- `TestLoopGivesUpOnAnUnknownScope`: `Request{Cluster: "zzz"}` makes no model call and returns
  `ErrClusterNotConfigured`, which `errors.Is` matches.
- `TestStampRequestFactsPrefersResolvedCluster`:
  `Request{Cluster: "prod-a", Labels: {"cluster": "central"}}` stamps `inv.Cluster == "prod-a"`; an
  empty `Cluster` keeps `"central"`.

- [ ] **Step 3: Run them to verify they fail**

Run: `go test ./internal/investigate -run 'TestClusterScopes|TestLoopUses|TestLoopGivesUp|TestStampRequestFactsPrefers' -v`
Expected: FAIL.

- [ ] **Step 4: Implement the split**

- **`buildSharedTools`:** catalog and `kb_search`, recall, metrics, logs, `source_diff`, MCP.
- **`BuildClusterScope`:** what `BuildModelAndTools` did from the GitOps tools through
  `workload_ownership`, plus `network_drops` when `t.Network`. Clients are built from `t.Rest`, not
  `RestConfigForContext`.
- **Recall:** `tryRecall` uses a shallow copy of `li.Recall` with `Culprit = scope.Culprit`.
- **`KindScope`:** read from the scope; `kindScoperFromTools` runs on `scope.Tools`.
- **Engine:** on this path, read `t.Entry.Engine(cfg.GitOps)` wherever `GitopsEngine(cfg)` is read
  today: `BuildGitOps` (it gains an `engine string` parameter), `clusterTools` (the
  `controller_logs` gate) and `WiredGitopsEngine`. `BuildClusterScope` builds the entry's GitOps
  provider from `t.Rest` and returns it.
- **Errors:** export `var ErrClusterNotConfigured = errors.New("cluster not configured")` from
  `investigate`.

- [ ] **Step 5: Run the new tests and the characterisation test**

Run: `go test ./internal/investigate/... ./internal/app/... ./internal/eval/...`
Expected: PASS, with `TestSingleClusterToolNamesUnchanged` unchanged.

- [ ] **Step 6: Gate and commit**

```bash
git add internal/investigate internal/app internal/eval
git commit -m "refactor(investigate): split shared tools from per-cluster scopes"
```

### Task 6: Cloud context per entry

**Files:**
- Modify: `internal/providers/cloud/aws/aws.go:56-75` (`NewWithConfig`; `New` calls it),
  `internal/app/investigate.go:1192-1218` (`wireCloudProvider` takes a `config.Cloud` and the
  `RoleCache`)
- Test: `internal/app/cloud_entry_test.go`

**Interfaces:**
- Consumes: `RoleCache.Config` (Task 3); `ClusterEntry.CloudFor` (Task 1).
- Produces:

```go
func NewWithConfig(cfg aws.Config, clusterName string) *Client // package aws (cloud)
func cloudAWSConfig(ctx context.Context, c config.Cloud, roles *clusters.RoleCache) (aws.Config, error)
// RoleARN set → roles.Config(c.RoleARN, c.Region); else config.LoadDefaultConfig(ctx, WithRegion when set)
```

- [ ] **Step 1: Write the failing tests**

- `TestCloudAWSConfigAssumesTheEntryRole`: a `RoleCache` over a fake STS, and
  `config.Cloud{Provider: "aws", Region: "eu-central-1", RoleARN: "arn:aws:iam::111122223333:role/runlore-reader"}`.
  The returned config has `Region == "eu-central-1"`, and `Credentials.Retrieve` calls the fake with
  that `RoleArn`.
- `TestCloudAWSConfigWithoutRoleUsesDefaultChain`: no `RoleARN`; the fake STS is never called and
  `Region` is set.
- `TestEntryWithoutCloudHasNoCloudTools`: `BuildClusterScope` for an `eks` entry with `Cloud == nil`
  registers neither `cloud_what_changed` nor `cloud_resource_health`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/app -run 'TestCloudAWSConfig|TestEntryWithoutCloud' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`wireCloudProvider(ctx, c config.Cloud, roles, &tools, log, clusterReader)`; the AWS factory calls
`awscloud.NewWithConfig(cloudAWSConfig(...), c.ClusterName)`. A top-level `cloud.role_arn` now works
in single-cluster mode too.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/app/... ./internal/providers/cloud/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/app internal/providers/cloud/aws
git commit -m "feat(cloud): read AWS through the entry's assumed role"
```

### Task 7: Probe reachability and permissions

**Files:**
- Create: `internal/clusters/probe.go`, `internal/clusters/probe_test.go`

**Interfaces:**
- Produces:

```go
type Permission struct{ Verb, Group, Resource, Subresource, Namespace string }
func (p Permission) String() string // "list pods", "get pods/log in flux-system", "watch kustomizations.kustomize.toolkit.fluxcd.io"
type ProbeResult struct {
	Cluster   string
	Reachable bool
	Version   string
	Missing   []Permission
	Err       error
}
func RequiredPermissions(engine string, podLogNamespaces []string) []Permission
func Probe(ctx context.Context, cs kubernetes.Interface, cluster string, need []Permission) ProbeResult
```

- [ ] **Step 1: Write the failing tests**

- `TestRequiredPermissionsFlux`: the result contains:
  - `list pods`, `list events`, `list nodes`;
  - `watch kustomizations.kustomize.toolkit.fluxcd.io`, `watch helmreleases.helm.toolkit.fluxcd.io`;
  - `get pods/log in flux-system` for `podLogNamespaces = ["flux-system"]`;
  - nothing on `secrets` or `configmaps`.
- `TestRequiredPermissionsArgo`: contains `watch applications.argoproj.io`, and no Flux kinds.
- `TestProbeReportsMissingPermissions`: a `fake.NewSimpleClientset()` whose
  `selfsubjectaccessreviews` reactor allows everything but `pods/log`, with
  `FakedServerVersion = &version.Info{GitVersion: "v1.35.0"}`. The result is reachable, version
  `v1.35.0`, and `Missing` is the one `pods/log` permission.
- `TestProbeUnreachable`: a reactor errors on every create, and discovery is set to fail. The
  result is `Reachable == false` with `Err` set.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/clusters -run 'TestRequiredPermissions|TestProbe' -v`
Expected: FAIL.

- [ ] **Step 3: Implement with `Discovery().ServerVersion()`, then one `SelfSubjectAccessReview` per permission**

Stop at the first transport error and report it as unreachable. A denial is a missing permission,
not an error.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/clusters -v`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/clusters
git commit -m "feat(clusters): probe reachability and permissions"
```

### Task 8: `--cluster` on the CLI, and `lore clusters`

**Files:**
- Create: `internal/app/clusters_cmd.go`, `internal/app/clusters_cmd_test.go`
- Modify:
  - `internal/app/investigate_cmd.go:60-80,180-232` — the `--cluster` flag; the request gets
    `Cluster` and `Environment` from the entry.
  - `internal/app/status_cmd.go:90-130` — the `--cluster` flag.
  - `cmd/lore/main.go:60-121` — `case "clusters"` and the help line.
  - `website/content/docs/reference/cli.md` — both flags and the command.

**Interfaces:**
- Consumes: `clusters.RestConfig`, `clusters.Probe`, `clusters.RequiredPermissions`; `BuildClusterScope` (Task 5).
- Produces:

```go
func resolveCLICluster(cfg *config.Config, name, kubeContext string) (config.ClusterEntry, error)
func RunClusters(args []string) error // flags: --config, --json, --exit-code
func renderClusters(w io.Writer, rows []clusters.ProbeResult, entries []config.ClusterEntry, jsonOut bool) error
```

- [ ] **Step 1: Write the failing tests**

| Test | Input | Expectation |
|---|---|---|
| `TestResolveCLIClusterExcludesKubeContext` | `name: "prod-a"`, `kubeContext: "x"` | error `--cluster and --kube-context cannot be combined` |
| `TestResolveCLIClusterUnknownListsNames` | registry `prod-a`, `prod-b`; `name: "zzz"` | error `cluster "zzz" is not in clusters.registry (registered: prod-a, prod-b)` |
| `TestResolveCLIClusterWithoutRegistry` | no registry, `name: "prod-a"` | error `--cluster needs a clusters.registry in the config` |
| `TestRenderClustersTable` | one reachable row and one row missing `get pods/log in flux-system` | golden text: columns `CLUSTER ENVIRONMENT AUTH REACHABLE MISSING` |
| `TestRenderClustersJSON` | the same | JSON array whose objects have `cluster`, `environment`, `auth`, `reachable`, `version`, `missing`, `error` |

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/app -run 'TestResolveCLICluster|TestRenderClusters' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- `RunClusters` builds each entry's `RestConfig` and probes the entries concurrently, with a 10 s
  timeout each.
- An entry whose `RestConfig` fails prints its error in the row. The command exits 0 unless
  `--exit-code` is given; then any unreachable entry or missing permission exits 1.
- `lore investigate --cluster` builds only that entry's scope.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/app/... ./cmd/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/app cmd/lore website/content/docs/reference/cli.md
git commit -m "feat(cli): read a cluster from the registry, and list the registry"
```

### Task 9: `serve` refuses the registry until routing lands; config docs

**Files:**
- Modify: `internal/app/serve.go` (before the kube clients are built, around `:99`),
  `website/content/docs/configuration/configuration.md` (a `clusters` section after `cloud`, at
  `:1520`)
- Test: `internal/app/serve_clusters_test.go`

- [ ] **Step 1: Write the failing test**

`TestServeRefusesRegistryUntilRouting`: `checkServeClusters(&config.Config{Clusters: <one entry>})`
returns an error containing `lore serve does not route alerts across clusters yet`. With no
registry it returns nil.

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./internal/app -run TestServeRefusesRegistryUntilRouting -v`
Expected: FAIL.

- [ ] **Step 3: Implement `checkServeClusters(cfg *config.Config) error` and call it first in `RunServe`**

Message:

```text
clusters.registry is set, but lore serve does not route alerts across clusters yet: it would read only the local cluster. Remove clusters: from the serve config; lore investigate --cluster and lore clusters read it
```

- [ ] **Step 4: Document `clusters`**

- Fields: the spec §5 table and example. The fence must load: `TestDocsYAMLFencesLoadAsConfig`.
- The four auth types and the IAM note from spec §6.
- One sentence: `serve` refuses the block for now.

Run: `go test ./internal/docsguard/... ./internal/app/...`
Expected: PASS.

- [ ] **Step 5: Gate and commit**

```bash
git add internal/app website/content/docs/configuration/configuration.md
git commit -m "feat(serve): refuse the clusters registry until alerts are routed"
```
