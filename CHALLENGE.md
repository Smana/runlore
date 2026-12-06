# RunLore SRE Workbench — NTT DATA Google Cloud Challenge

## 1. Problem Framing

- **Target User:** On-call SRE / Platform Engineer operating Kubernetes + GitOps (Flux / Argo CD) microservices (modeled on Google Cloud's [Online Boutique](https://github.com/GoogleCloudPlatform/microservices-demo) and Harbor workloads).
- **Chosen Direction:** **03 — Change-Aware Investigation** (linking incidents directly to deployments, Helm/Kustomize diffs, ConfigMaps, and Kubernetes events, with Slack & GitHub PR human-in-the-loop workflows).
- **Investigation Bottleneck:** During alert storms, engineers switch between Prometheus/VictoriaMetrics charts, VictoriaLogs, Hubble network drops, `kubectl events`, Slack threads, and Git commit logs while noisy symptom alerts obscure the upstream change or dependency fault (see [Google SRE Book — Managing Incidents](https://sre.google/sre-book/managing-incidents/)).
- **Measurable Outcomes:**
  1. **Root-Cause & Change-Attribution Accuracy** vs. a single raw-log Gemini prompt baseline across 12 documented fault-injection scenarios.
  2. **Evidence Grounding Ratio** (`Traced / Total` citations verified by an adversarial pass against the actual tool transcript).
  3. **Token, Latency & Cost Reduction on Recurrence** via merged OKF knowledge-base PRs firing **Instant Recall** (short-circuiting the full ReAct loop to a verified catalog match).
  4. **Zero Unapproved Mutations** via fail-closed `approve` mode, dry-run previews, and a hash-chained audit trail.

---

## 2. Our Contribution on Top of RunLore

We cloned [`Smana/runlore`](https://github.com/Smana/runlore) and built an interactive **Change-Aware SRE Workbench UI + API** exposing RunLore's Slack, PR curation, approval, and evaluation features in one place:

| Component | Path | What It Adds |
|---|---|---|
| **Workbench JSON & SSE API** | [`internal/uiapi/`](internal/uiapi/) | REST + Server-Sent Events (`/api/events`) streaming live ReAct tool steps, adversarial verify results, human diagnosis confirmation/correction/rejection, dry-run action previews, and baseline evaluation. |
| **Workbench CLI Command** | [`internal/app/workbench.go`](internal/app/workbench.go), [`cmd/lore/main.go`](cmd/lore/main.go) | `lore workbench` serves the API + built React UI (`ui/dist`), with live Gemini API when `GEMINI_API_KEY` is set and deterministic replay when offline. |
| **React + Vite + Tailwind UI** | [`ui/src/`](ui/src/) | Interactive workbench with Fault-Injection Launcher, Investigation & Evidence Trace, **Slack Block Kit Card Mirror & Thread Capture**, **OKF KB Pull Request Viewer & Merge**, **Baseline Comparison Dashboard**, and **KB Catalog & Audit Log**. |
| **Hybrid Slack & PR Simulator** | [`internal/uiapi/simforge.go`](internal/uiapi/simforge.go) | Uses RunLore's real `notify.SlackCardPayload`, `slackcard.Silenced`, `curator.DraftKBEntry`, `okf.Render`, `threatcheck.Check`, and `kbvalidate.ValidateStructural` so Slack & PR workflows work end-to-end both locally (for reviewers without live Slack/GitHub tokens) and with live webhooks/forges when configured. |
| **Loop Observability Hooks** | [`internal/investigate/loop.go`](internal/investigate/loop.go) | Nil-safe `OnToolResult` and `OnPreVerify` callbacks + `RecordObservedGitOpsChange` so UI timelines and `revert_pr` provenance work cleanly. |
| **12-Scenario Fault Suite & Eval** | [`internal/uiapi/scenarios.go`](internal/uiapi/scenarios.go), [`internal/uiapi/eval_baseline.go`](internal/uiapi/eval_baseline.go) | Reproducible fault-injection suite across 5 categories plus side-by-side comparison against a single raw-log Gemini prompt baseline. |

---

## 3. Where Gemini Is Used & Model Architecture

- **Provider Implementation:** [`internal/model/gemini/gemini.go`](internal/model/gemini/gemini.go) calling Google's Gemini API (`generativelanguage.googleapis.com`, `:streamGenerateContent?alt=sse`) with native `functionCall` / `functionResponse` tool calling and `thoughtSignature` preservation.
- **Default Model:** `gemini-2.5-flash` (configurable via `RUNLORE_GEMINI_MODEL` or `--model`).
- **Gemini Roles Inside the Product:**
  1. **ReAct Investigation Loop (`LoopInvestigator`):** Correlates `what_changed` GitOps diffs, `pod_status`, `kube_events`, `query_metrics`, `query_logs`, and `network_drops` before calling `submit_findings`.
  2. **Adversarial Verify Pass (`verifyFindings`):** Reviews proposed root causes against bounded tool transcripts, computes `EvidenceGrounding` (`Traced / Total`), and can only downgrade or reject unverified claims.
  3. **Instant Recall Reranker (`Reranker`):** Evaluates candidate OKF catalog entries on recurring incidents; recall still fails closed through the adversarial verify pass.
  4. **Baseline Arm (`eval_baseline.go`):** Single raw-log prompt sent to `gemini-2.5-flash` without `what_changed`, tool correlation, or verification — isolating the value of RunLore's architecture over naive log pasting.

---

## 4. Safety, Credentials, Rate Limits & Human Control

- **Server-Side Credentials Only:** `GEMINI_API_KEY`, `SLACK_WEBHOOK_URL`, and forge tokens are read exclusively on the Go server via environment variables — never embedded in the React bundle or sent to the browser.
- **Secret Redaction & Untrusted Input Boundaries:** Tool outputs and alert payloads pass through [`internal/redact`](internal/redact/) before leaving to Gemini and are wrapped in `<untrusted_data>` delimiters via [`internal/untrusted`](internal/untrusted/).
- **Prompt-Injection Gate (`threatcheck`):** Every drafted OKF PR is screened deterministically by [`internal/threatcheck`](internal/threatcheck/) and [`internal/kbvalidate`](internal/kbvalidate/) before it can be merged.
- **Bounded Retries & HTTP 429 Handling:** [`internal/model/clientcore/stream.go`](internal/model/clientcore/stream.go) uses `httpx.DoWithRetry` with bounded retries (`3` attempts), exponential backoff for HTTP `429` and `5xx`, an idle stream timeout (`2m`), and explicit failure states when exhausted.
- **Human-in-the-Loop Controls:**
  - Diagnoses remain **hypotheses** until an engineer clicks **Confirm**, **Correct**, or **Reject Diagnosis**.
  - Remediation actions (`revert_pr`, `suspend`, `resume`, `reconcile`) default to **fail-closed `approve` mode**: engineers inspect a **Dry-Run Preview** and must explicitly click **Approve & Execute** (or **Block Action**), with every decision recorded in a SHA-256 hash-chained audit trail.

---

## 5. Quickstart & Demo

### Prerequisites
- Go 1.26+ (or `1.27.4`), Node.js 20+ / npm 10+
- Optional: `GEMINI_API_KEY` for live Gemini API calls (without it, the workbench runs in clearly labeled `offline_replay` mode using the real `LoopInvestigator` over scripted model turns)
- Optional: `SLACK_WEBHOOK_URL` to also deliver Slack Block Kit cards to a real Slack channel

### Run the Workbench (Windows PowerShell)
```powershell
# Optional: enable live Gemini API calls
$env:GEMINI_API_KEY = "your-gemini-api-key"

# Build UI + Go binary and launch http://127.0.0.1:8080
.\hack\workbench-demo.ps1
```

### Run the Workbench (Linux / macOS)
```bash
export GEMINI_API_KEY="your-gemini-api-key"
./hack/workbench-demo.sh
```

### Run the Repeatable 12-Scenario Baseline Comparison
```powershell
.\hack\eval-compare.ps1          # Live Gemini if GEMINI_API_KEY is set, else offline replay
.\hack\eval-compare.ps1 -Offline # Force deterministic offline replay
```
The script saves the full JSON report to `eval/reports/workbench-compare.json` and prints per-scenario accuracy, evidence grounding, tokens, cost, and baseline miss reasons.

---

## 6. Documented Fault-Injection Suite (12 Scenarios, 5 Categories)

1. **GitOps Change (`gitops-change`):**
   - `gitops-bad-image-tag`: Non-existent `checkoutservice` container tag (`ImagePullBackOff`, 3 coalesced alerts)
   - `harbor-chart-bump`: Helm chart `1.14.2 -> 1.15.0` DB migration lock deadlock
   - `gitops-config-env-typo`: `paymentservice` ConfigMap key rename (`PAYMENT_GATEWAY_URL` -> `URI`)
   - `gitops-alert-rule-defect`: PrometheusRule threshold typo (`>= 0` firing false-positive alerts)
2. **Network Policy (`network-policy`):**
   - `network-policy-drop`: `CiliumNetworkPolicy` blocking `checkout-ui -> orders-api:8080` (3 coalesced alerts)
   - `dns-resolution-failure`: CoreDNS scaled to 1 replica + conntrack UDP:53 packet drops
3. **Resource Saturation (`resource-saturation`):**
   - `saturation-oom-kill`: `cartservice` memory limit lowered `512Mi -> 128Mi` (exit code 137 OOMKill)
   - `cpu-throttling-latency`: `frontend` CPU `100m` + HPA `maxReplicas=1` causing 96% CFS throttling
   - `pvc-storage-quota`: `redis-cart` 500Gi PVC exceeding 100Gi namespace `ResourceQuota`
4. **Dependency Outage (`dependency-outage`):**
   - `harbor-valkey-dependency-down`: `harbor-valkey-primary` scaled to 0 causing cascading `CrashLoopBackOff`
5. **Resilience & Failure Handling (`resilience`):**
   - `missing-telemetry-logs-down`: `query_logs` returns HTTP 503 (`data_gaps` populated honestly without blaming logging)
   - `gemini-429-rate-limit-recovery`: Simulates 2x HTTP 429 responses recovered via bounded retry/backoff

---

## 7. Data Provenance, Limitations & Scaling Estimates

- **Data Provenance:** All scenario manifests, logs, metrics, and diffs are synthetic team-generated fixtures modeled on Online Boutique, Harbor, and RunLore's open-source `eval/scenarios/` suite. Zero production or confidential data is sent to Gemini.
- **Limitations & Known Gaps:**
  - Local workbench scenarios replay deterministic cluster telemetry rather than requiring Docker/Kind on developer laptops; live cluster execution requires a reachable Kubernetes cluster and `actions.mode=approve` configuration (`deploy/helm/runlore`).
  - Baseline comparison evaluates against a single-turn raw-log prompt; multi-turn custom baselines could close part of the gap, though without `what_changed` GitOps diff isolation they still miss exact commit provenance.
  - Free-tier Gemini API requests are subject to per-minute RPM/TPM limits; when evaluating all 12 scenarios live in sequence, `clientcore` bounded retries handle transient 429 bursts, and exhausted quotas transition cleanly to a failed incident state with `api_error` surfaced in the UI.
- **Integration & Cost Scaling:**
  - RunLore bounds context size via `MaxToolOutputBytes` truncation and mid-loop history compaction (`internal/investigate/compact.go`), keeping fresh investigations around ~6k–15k tokens (~$\$0.002\text{–}\$0.005$ on `gemini-2.5-flash`) and merged-KB Instant Recalls around ~1.5k–6k tokens.
  - Integrating into an existing Kubernetes/GitOps environment takes a single Helm install (`deploy/helm/runlore`) wired to Alertmanager/Grafana webhooks, Prometheus/VictoriaMetrics, and a scoped GitHub App for the KB repo.
