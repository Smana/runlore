#!/usr/bin/env bash
# End-to-end test of RunLore on a throwaway local cluster (k3d or kind).
#
# Exercises each feature against a REAL Kubernetes API server (informer, RBAC,
# deployment, config, webhook Service) with mock external backends (OpenAI model,
# Slack, Matrix) so the full chain executes: trigger -> policy -> workqueue ->
# ReAct loop (what_changed + kb_search) -> findings -> Slack/Matrix.
#
# Usage: hack/e2e-local.sh [--keep]   (--keep leaves the cluster up for inspection)
#        E2E_PROVIDER=kind hack/e2e-local.sh
#
# E2E_PROVIDER selects the cluster provider: k3d (the default — zero change for
# hack/e2e-k3d.sh users and CI) or kind. Every provider-specific touchpoint lives
# in the provider_* functions below; the test phases are identical on both.
set -euo pipefail

PROVIDER="${E2E_PROVIDER:-k3d}"
case "$PROVIDER" in
  k3d|kind) ;;
  *) printf 'unsupported E2E_PROVIDER %q (want k3d or kind)\n' "$PROVIDER" >&2; exit 2 ;;
esac

CLUSTER=runlore-e2e
NS=runlore
IMG=runlore:e2e
MOCK_PORT=9999
KEEP=0
[[ "${1:-}" == "--keep" ]] && KEEP=1

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
MOCK_PID=""

red()   { printf '\033[31m%s\033[0m\n' "$*"; }
green() { printf '\033[32m%s\033[0m\n' "$*"; }
step()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }

# free_port kills whatever listens on a TCP port (by PID — `go run`'s compiled
# child survives a parent kill, so we target the listener directly).
free_port() {
  local pid
  pid=$(ss -ltnp 2>/dev/null | grep ":$1 " | grep -oP 'pid=\K[0-9]+' | head -1) || true
  if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; fi
}

# ---------------------------------------------------------------------------
# Provider abstraction — the ONLY k3d/kind-specific code in this script.
# ---------------------------------------------------------------------------

provider_create_cluster() {
# wait_for_leader blocks until the runlore-leader Lease is held by a pod that
# currently exists AND is Running — i.e. leadership has settled on a live pod.
# Since #284 decoupled /readyz from leadership, `kubectl rollout status` returns
# as soon as the new pod is Ready, which is BEFORE it wins the Lease. In that
# takeover window a follower's leader-tracker still points at the previous
# (now-dead) pod, so a webhook posted immediately is proxied to a stale IP and
# shed (503 + Retry-After). Production senders (Alertmanager) retry on that 503
# until it settles; the e2e's one-shot curl does not — so we wait here, encoding
# the settling that sender retries buy in production. Bounded to ~60s; on
# timeout it returns anyway (never aborts) so the following assertion fails
# loudly with real diagnostics instead of a bare set -e crash here.
wait_for_leader() {
  local holder pod phase
  for _ in $(seq 1 30); do   # 30 * 2s = 60s
    holder=$(kubectl -n "$NS" get lease runlore-leader -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
    pod=${holder%%_*}   # identity is <podName>_<podIP> (#264); pod names carry no '_'
    if [[ -n "$pod" ]]; then
      phase=$(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.status.phase}' 2>/dev/null || true)
      [[ "$phase" == "Running" ]] && { green "leader settled on $pod ($holder)"; return 0; }
    fi
    sleep 2
  done
  red "wait_for_leader: no live leader after 60s (holder='${holder:-}')"
  return 0
}

  case "$PROVIDER" in
    k3d)
      k3d cluster create "$CLUSTER" --wait --timeout 120s --no-lb \
        --k3s-arg "--disable=traefik@server:0" \
        --k3s-arg "--kubelet-arg=eviction-hard=imagefs.available<1%,nodefs.available<1%@server:0"   # tolerate a near-full dev host (absolute free space is ample)
      ;;
    kind)
      # No k3d-flag equivalents needed: kind ships no traefik/LB to disable, the
      # suite maps no host ports (it uses `kubectl port-forward`), and kind's
      # default kubelet config already sets the disk-eviction thresholds to 0%
      # (more tolerant of a near-full dev host than the k3s override above).
      kind create cluster --name "$CLUSTER" --wait 120s
      ;;
  esac
}

provider_delete_cluster() {
  case "$PROVIDER" in
    k3d)  k3d cluster delete "$CLUSTER" >/dev/null 2>&1 || true ;;
    kind) kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true ;;
  esac
}

provider_delete_hint() {
  case "$PROVIDER" in
    k3d)  echo "k3d cluster delete $CLUSTER" ;;
    kind) echo "kind delete cluster --name $CLUSTER" ;;
  esac
}

provider_context() {
  # Both CLIs prefix the kubeconfig context with their own name.
  case "$PROVIDER" in
    k3d)  echo "k3d-$CLUSTER" ;;
    kind) echo "kind-$CLUSTER" ;;
  esac
}

provider_import_image() {
  case "$PROVIDER" in
    k3d)  k3d image import "$IMG" -c "$CLUSTER" ;;
    kind) kind load docker-image "$IMG" --name "$CLUSTER" ;;
  esac
}

# provider_host prints the address at which pods reach the HOST (where the mock
# backends listen). Call it only after the cluster exists.
provider_host() {
  case "$PROVIDER" in
    k3d)
      # k3d injects this alias into CoreDNS, pointing at the host gateway.
      echo "host.k3d.internal"
      ;;
    kind)
      # kind has no such alias on Linux (host.docker.internal is Docker
      # Desktop-only), but pod traffic to the docker "kind" network's gateway
      # lands on the host — so use the gateway IP directly (first IPv4).
      docker network inspect kind -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' \
        | grep -Em1 '^[0-9]+\.'
      ;;
  esac
}

# ---------------------------------------------------------------------------

cleanup() {
  if [[ -n "$MOCK_PID" ]]; then kill "$MOCK_PID" 2>/dev/null || true; fi
  free_port "$MOCK_PORT"; free_port 9998
  if [[ "$KEEP" == "0" ]]; then
    provider_delete_cluster
  else
    echo "kept cluster '$CLUSTER' and mock (pid $MOCK_PID); delete with: $(provider_delete_hint)"
  fi
}
trap cleanup EXIT

PASS=0; FAIL=0
check() { # check <desc> <logfile> <pattern>
  if grep -qE "$3" "$2"; then green "PASS: $1"; PASS=$((PASS+1)); else red "FAIL: $1 (pattern: $3)"; FAIL=$((FAIL+1)); fi
}

# webhook_post posts an Alertmanager payload through a port-forward and prints
# the HTTP status, labelled so interleaved step output stays attributable.
webhook_post() { # webhook_post <label> <port> <json-payload>
  curl -s -o /dev/null -w "$1 webhook HTTP %{http_code}\n" \
    -XPOST "http://localhost:$2/webhook/alertmanager" \
    -H "Authorization: Bearer e2e-webhook" -H "Content-Type: application/json" \
    -d "$3" || true
}

# scrape_metric prints the integer value of a runlore_-prefixed metric from the
# OTel /metrics exposition. Capture-then-awk (never curl|awk directly): awk's
# early exit would SIGPIPE-kill curl (exit 23), which pipefail+set-e turn into a
# spurious abort when the matched metric lands early in the output. The prefix
# match tolerates the _total / _total_total suffix variants of the exporter.
scrape_metric() { # scrape_metric <port> <metric-name-without-runlore_>
  local b; b=$(curl -sf "http://localhost:$1/metrics" 2>/dev/null || true)
  # Herestring for the same reason as metric(): early-exit awk + pipe = SIGPIPE.
  awk -v p="^runlore_$2" '$0 ~ p {print int($NF); exit}' <<<"$b"
}

# slack_interact posts a signed Slack block-action interaction (HMAC over
# v0:ts:body with the chart-installed e2e-slack-secret) as user U_E2E.
slack_interact() { # slack_interact <port> <action_id> <value>
  python3 - "$1" "$2" "$3" <<'PY'
import sys, hmac, hashlib, time, json, urllib.parse, urllib.request
port, action_id, value = sys.argv[1], sys.argv[2], sys.argv[3]
payload = json.dumps({"user": {"id": "U_E2E", "username": "e2e"},
                      "actions": [{"action_id": action_id, "value": value}]})
body = "payload=" + urllib.parse.quote(payload)
ts = str(int(time.time()))
sig = "v0=" + hmac.new(b"e2e-slack-secret", f"v0:{ts}:{body}".encode(), hashlib.sha256).hexdigest()
req = urllib.request.Request(f"http://localhost:{port}/slack/interactions", data=body.encode(),
    headers={"X-Slack-Request-Timestamp": ts, "X-Slack-Signature": sig, "Content-Type": "application/x-www-form-urlencoded"})
try:
    print("slack interaction HTTP", urllib.request.urlopen(req).status)
except Exception as e:
    print("slack interaction error:", e)
PY
}

step "1/8 create $PROVIDER cluster"
provider_delete_cluster
provider_create_cluster
kubectl config use-context "$(provider_context)" >/dev/null

step "2/8 install minimal Flux CRDs (Kustomization + GitRepository)"
kubectl apply -f - <<'YAML'
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: { name: kustomizations.kustomize.toolkit.fluxcd.io }
spec:
  group: kustomize.toolkit.fluxcd.io
  scope: Namespaced
  names: { kind: Kustomization, plural: kustomizations, singular: kustomization, listKind: KustomizationList }
  versions:
    - name: v1
      served: true
      storage: true
      subresources: { status: {} }
      schema:
        openAPIV3Schema: { type: object, x-kubernetes-preserve-unknown-fields: true }
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: { name: gitrepositories.source.toolkit.fluxcd.io }
spec:
  group: source.toolkit.fluxcd.io
  scope: Namespaced
  names: { kind: GitRepository, plural: gitrepositories, singular: gitrepository, listKind: GitRepositoryList }
  versions:
    - name: v1
      served: true
      storage: true
      subresources: { status: {} }
      schema:
        openAPIV3Schema: { type: object, x-kubernetes-preserve-unknown-fields: true }
YAML
kubectl wait --for=condition=Established crd/kustomizations.kustomize.toolkit.fluxcd.io --timeout=30s
# A real Flux install owns flux-system; the chart namespaces its controller-logs
# Role + RoleBinding into it (rbac.controllerLogNamespaces), so it must pre-exist.
kubectl create namespace flux-system --dry-run=client -o yaml | kubectl apply -f -

step "3/8 build + import image"
docker build -t "$IMG" --build-arg VERSION=e2e .
provider_import_image

step "4/8 start mock backends on host :$MOCK_PORT"
free_port "$MOCK_PORT"; free_port 9998   # clear any stale mock from a prior run
go run -tags e2e ./hack/e2e/mock ":$MOCK_PORT" >/tmp/runlore-mock.log 2>&1 &
MOCK_PID=$!
sleep 2
curl -sf "http://127.0.0.1:$MOCK_PORT/healthz" >/dev/null 2>&1 || true  # 404 ok, just proves it's up
green "mock pid $MOCK_PID"

step "5/8 helm install runlore"
kubectl create ns "$NS" >/dev/null 2>&1 || true
kubectl -n "$NS" create configmap runlore-catalog --from-file=examples/runbooks/ \
  --dry-run=client -o yaml | kubectl apply -f -
HOST="$(provider_host)"   # where in-cluster pods reach the host-side mocks
# GitHub App key for the curator (mock GitHub API at the same host:port).
openssl genrsa -out /tmp/runlore-app-key.pem 2048 2>/dev/null
kubectl -n "$NS" create secret generic runlore-forge \
  --from-file=GITHUB_APP_PRIVATE_KEY=/tmp/runlore-app-key.pem \
  --dry-run=client -o yaml | kubectl apply -f -
# apps ns must exist before install: the namespace-scoped action Role is created here.
kubectl create namespace apps --dry-run=client -o yaml | kubectl apply -f -
helm upgrade --install runlore deploy/helm/runlore -n "$NS" \
  --set image.repository=runlore --set image.tag=e2e --set image.pullPolicy=Never \
  --set replicaCount=1 \
  --set catalog.configMap=runlore-catalog \
  --set-string config.catalog.dir=/var/lib/runlore/catalog \
  --set-string config.outcome.ledger_path=/tmp/outcomes.jsonl \
  --set config.telemetry.metrics_enabled=true \
  --set-string config.model.base_url="http://$HOST:$MOCK_PORT/v1" \
  --set-string config.model.model=mock-model \
  --set-string config.model.api_key_env=OPENAI_API_KEY \
  --set-string config.notify.slack.webhook_url_env=SLACK_WEBHOOK_URL \
  --set-string config.notify.matrix.homeserver="http://$HOST:$MOCK_PORT" \
  --set-string config.notify.matrix.room_id='!test:mock' \
  --set-string config.notify.matrix.access_token_env=MATRIX_TOKEN \
  --set-string config.metrics.url="http://$HOST:$MOCK_PORT" \
  --set-string config.logs.url="http://$HOST:$MOCK_PORT" \
  --set-string config.network.url="$HOST:9998" \
  --set-string config.actions.mode=approve \
  --set-string config.actions.approval_token_env=APPROVAL_TOKEN \
  --set-string config.actions.audit_log_path=/tmp/runlore-audit.jsonl \
  --set-string config.notify.slack.signing_secret_env=SLACK_SIGNING_SECRET \
  --set rbac.allowActions=true \
  --set networkPolicy.enabled=false \
  --set "config.actions.allow.namespaces={apps}" \
  --set "rbac.actionNamespaces={apps}" \
  --set "config.notify.slack.approver_ids={U_E2E}" \
  --set "env[3].name=APPROVAL_TOKEN" --set-string "env[3].value=e2e-secret" \
  --set "env[4].name=SLACK_SIGNING_SECRET" --set-string "env[4].value=e2e-slack-secret" \
  --set "env[5].name=WEBHOOK_TOKEN" --set-string "env[5].value=e2e-webhook" \
  --set-string config.server.webhook_token_env=WEBHOOK_TOKEN \
  --set-string config.logging.format=text \
  --set-string config.triggers.gitops_failures.debounce=1s \
  --set-string config.forge.github_api_url="http://$HOST:$MOCK_PORT" \
  --set-string config.forge.kb_repo="mock/repo" \
  --set-string config.forge.base_branch="main" \
  --set config.forge.github_app.app_id=123 \
  --set config.forge.github_app.installation_id=42 \
  --set-string config.forge.github_app.private_key_env=GITHUB_APP_PRIVATE_KEY \
  --set "env[0].name=OPENAI_API_KEY" --set-string "env[0].value=mock" \
  --set "env[1].name=SLACK_WEBHOOK_URL" --set-string "env[1].value=http://$HOST:$MOCK_PORT/slack" \
  --set "env[2].name=MATRIX_TOKEN" --set-string "env[2].value=mocktoken" \
  --set "envFrom[0].secretRef.name=runlore-forge"
kubectl -n "$NS" rollout status deploy/runlore --timeout=90s
wait_for_leader   # gate traffic on leadership settling, not just pod-Ready (#284)

step "6/8 startup wiring (config, catalog, RBAC, watch)"
sleep 3
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "catalog loaded from ConfigMap" /tmp/runlore.log 'catalog loaded.*entries=[1-9]'
check "LLM investigator active"        /tmp/runlore.log 'using LLM investigator'
check "watching gitops failures"       /tmp/runlore.log 'watching gitops failures'
check "outcome ledger enabled"         /tmp/runlore.log 'outcome ledger enabled'
check "serving"                        /tmp/runlore.log 'runlore serving'

step "7/8 incident webhook -> investigate -> findings -> deliver -> curate"
# Post from inside the cluster (no host port-forward — avoids host port conflicts).
kubectl -n "$NS" create configmap am-payload \
  --from-file=alertmanager-webhook.json=examples/alertmanager-webhook.json \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$NS" delete pod curl --ignore-not-found >/dev/null 2>&1 || true
kubectl -n "$NS" run curl --image=curlimages/curl:8.11.1 --restart=Never --rm -i --quiet \
  --overrides='{"spec":{"containers":[{"name":"curl","image":"curlimages/curl:8.11.1","command":["curl","-s","-o","/dev/null","-w","webhook HTTP %{http_code}\n","-XPOST","-H","Authorization: Bearer e2e-webhook","http://runlore.runlore.svc:8080/webhook/alertmanager","--data","@/p/alertmanager-webhook.json"],"volumeMounts":[{"name":"p","mountPath":"/p"}]}],"volumes":[{"name":"p","configMap":{"name":"am-payload"}}]}}'
sleep 6
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "incident accepted + investigate=true" /tmp/runlore.log 'msg=incident.*investigate=true'
check "investigation completed (findings)"   /tmp/runlore.log 'msg=findings'
check "mock model received chat/completions"  /tmp/runlore-mock.log 'chat/completions'
check "mock model drove what_changed"         /tmp/runlore-mock.log '> what_changed'
check "mock model drove kb_search"            /tmp/runlore-mock.log '> kb_search'
check "mock model drove query_metrics"        /tmp/runlore-mock.log '> query_metrics'
check "mock model drove query_logs"           /tmp/runlore-mock.log '> query_logs'
check "mock model drove network_drops"        /tmp/runlore-mock.log '> network_drops'
check "metrics backend queried"               /tmp/runlore-mock.log 'MOCK METRICS'
check "logs backend queried"                  /tmp/runlore-mock.log 'MOCK LOGS'
check "hubble (network) queried"              /tmp/runlore-mock.log 'MOCK HUBBLE'
check "mock model drove submit_findings"      /tmp/runlore-mock.log '> submit_findings'
check "Slack delivery"                         /tmp/runlore-mock.log 'MOCK SLACK'
check "Matrix delivery"                        /tmp/runlore-mock.log 'MOCK MATRIX'
check "curator enabled"                        /tmp/runlore.log 'curator enabled'
check "GitHub App token exchange"              /tmp/runlore-mock.log 'MOCK GH-TOKEN'
check "curator opened a PR (confident)"        /tmp/runlore-mock.log 'MOCK GH-PR'
check "curated ref logged"                     /tmp/runlore.log 'msg=curated'
check "rung-2 approval-gated actions enabled"  /tmp/runlore.log 'approval-gated actions enabled'
check "action registered for approval"         /tmp/runlore.log 'actions registered for approval'

step "7b/13 LEARNING LOOP: outcome ledger capture (open) + resolve closes the loop"
# Scrape the OTel /metrics exposition (image is distroless — no shell to read the
# ledger file directly; the ledger emits counters instead).
LLPORT=18086; free_port "$LLPORT"
kubectl -n "$NS" port-forward svc/runlore "$LLPORT:8080" >/tmp/runlore-ll-pf.log 2>&1 &
LLPF=$!; sleep 3
OPENED=$(scrape_metric "$LLPORT" outcomes_opened); OPENED=${OPENED:-0}
if [[ "$OPENED" -ge 1 ]]; then green "PASS: outcome ledger recorded an investigation open (capture; opened=$OPENED)"; PASS=$((PASS+1))
else red "FAIL: no outcome 'open' recorded (capture; opened=$OPENED)"; FAIL=$((FAIL+1)); fi

# Close the loop: the resolved alert for the investigated incident (fp1). A resolve
# that MATCHES an open increments incidents_resolved_total — proving open→resolve pairing.
RESOLVE_JSON='{"alerts":[{"status":"resolved","labels":{"alertname":"HarborProbeFailure","severity":"critical","namespace":"apps"},"startsAt":"2026-06-20T03:14:00Z","fingerprint":"fp1"}]}'
curl -s -o /dev/null -w "resolve webhook HTTP %{http_code}\n" -XPOST "http://localhost:$LLPORT/webhook/alertmanager" -H "Authorization: Bearer e2e-webhook" -H "Content-Type: application/json" -d "$RESOLVE_JSON" || true
sleep 4
RESOLVED=$(scrape_metric "$LLPORT" incidents_resolved); RESOLVED=${RESOLVED:-0}
kill "$LLPF" 2>/dev/null || true; free_port "$LLPORT"
if [[ "$RESOLVED" -ge 1 ]]; then green "PASS: open→resolve loop closed (a resolve matched an open; resolved=$RESOLVED)"; PASS=$((PASS+1))
else red "FAIL: resolve did not match an open (resolved=$RESOLVED)"; FAIL=$((FAIL+1)); fi

step "7c/13 LEARNING LOOP: lore curate wires the ledger-backed Queue + Recurrence passes"
# Exec the binary directly (distroless has no shell). With the ledger configured,
# runCurate enables Queue + Recurrence; the passes run against the mock forge.
kubectl -n "$NS" exec deploy/runlore -- /usr/local/bin/lore curate --config /etc/runlore/runlore.yaml > /tmp/runlore-curate.log 2>&1 || true
check "curate wired Queue + Recurrence (ledger-backed)" /tmp/runlore-curate.log 'Queue . Recurrence enabled'
check "curate grooming the backlog"                     /tmp/runlore-curate.log 'grooming KB backlog'

step "8/13 storm: 40 same-groupKey alerts coalesce into 1 investigation"
# Enable coalescing (MaxBatch=40 flushes synchronously) + OTel metrics exposition.
# The short debounce and feedback_buttons serve step 8b (one rollout for both
# steps): the storm flushes on MaxBatch, so debounce doesn't affect step 8.
helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
  --set "config.investigation.coalesce.enabled=true" \
  --set "config.investigation.coalesce.max_batch=40" \
  --set-string "config.investigation.coalesce.debounce=5s" \
  --set "config.notify.slack.feedback_buttons=true" \
  --set "config.telemetry.metrics_enabled=true" \
  --set replicaCount=1 >/dev/null
kubectl -n "$NS" rollout status deploy/runlore --timeout=90s >/dev/null
wait_for_leader   # gate the storm webhook on leadership settling (#284)
sleep 3

STORM_PORT=18085; free_port "$STORM_PORT"
kubectl -n "$NS" port-forward svc/runlore "$STORM_PORT:8080" >/tmp/runlore-storm-pf.log 2>&1 &
STORM_PF=$!; sleep 3

# 40 critical alerts, unique fingerprints, same groupKey. The first flushes
# immediately (critical fast-path); the other 39 fall inside the cooldown and are
# suppressed → one investigation, not 40.
STORM_PAYLOAD=$(python3 -c "
import json
alerts = [
    {'status': 'firing',
     'labels': {'alertname': 'HighLatency', 'severity': 'critical', 'namespace': 'prod'},
     'fingerprint': 'storm-fp-%d' % i,
     'startsAt': '2026-01-01T00:00:00Z'}
    for i in range(1, 41)
]
print(json.dumps({'groupKey': 'storm-group-key', 'alerts': alerts}))
")
webhook_post storm "$STORM_PORT" "$STORM_PAYLOAD"
sleep 6   # allow MaxBatch flush + investigation to start

METRICS=$(curl -sf "http://localhost:$STORM_PORT/metrics" 2>/dev/null || true)
kill "$STORM_PF" 2>/dev/null || true; free_port "$STORM_PORT"

# Parse metric values. Metrics are runlore_-prefixed by the OTel Prometheus exporter;
# prefix-match also tolerates _total vs _total_total suffix variants. awk never fails
# the pipeline, so a missing metric → 0 (a clean FAIL, not a set -e crash).
# Herestring, NOT `echo | awk`: awk's early exit SIGPIPE-kills the echo whenever
# the exposition outgrows the pipe buffer (which Linux shrinks to 4KiB under
# pipe-user-pages pressure), and pipefail+set-e turn that 141 into a silent
# abort. A herestring feeds awk without a pipe, so early exit is always safe.
metric() { awk -v p="^runlore_$1" '$0 ~ p {print int($NF); exit}' <<<"$METRICS"; }
RECEIVED=$(metric alerts_received);       RECEIVED=${RECEIVED:-0}
STARTED=$(metric investigations_started); STARTED=${STARTED:-0}
SUPPRESSED=$(metric alerts_suppressed);   SUPPRESSED=${SUPPRESSED:-0}
COALESCED=$(metric alerts_coalesced);     COALESCED=${COALESCED:-0}
ABSORBED=$((SUPPRESSED + COALESCED))

if [[ "$STARTED" -ge 1 && "$STARTED" -le 3 ]]; then
  green "PASS: storm bounded to one investigation (investigations_started_total=$STARTED, want 1-3)"
  PASS=$((PASS+1))
else
  red "FAIL: storm investigations out of bounds (investigations_started_total=$STARTED, want 1-3)"
  FAIL=$((FAIL+1))
fi
if [[ "$ABSORBED" -ge 1 ]]; then
  green "PASS: storm absorbed ($ABSORBED of $RECEIVED — suppressed=$SUPPRESSED, coalesced=$COALESCED)"
  PASS=$((PASS+1))
else
  red "FAIL: storm not absorbed (received=$RECEIVED, suppressed=$SUPPRESSED, coalesced=$COALESCED)"
  FAIL=$((FAIL+1))
fi

step "8b/13 LEARNING LOOP: standing 👎 re-arms through the coalesce cooldown (#288)"
# The suppression layers stack dedup -> coalescer -> recurrence gate, and only the
# innermost consults the ledger; #288 saw a standing 👎's documented immediate
# re-arm silently absorbed by the coalescer's cooldown for up to 10m, with no log
# line. Prove the fixed contract end-to-end: an uncontested re-fire inside the
# cooldown is absorbed (and VISIBLY — an INFO line, not just a metric), a 👎
# recorded via the signed Slack interaction endpoint re-arms the next re-fire
# through the buffer path (contested repeats batch on the 5s debounce set at the
# step-8 install — a contested storm still collapses to ONE re-investigation),
# and the bypass itself is log-visible. Same pod as step 8, so every log grep is
# scoped to this step's correlation key (rearm-gk) — the storm's own suppression
# lines are in the same log.
REARM_PORT=18087; free_port "$REARM_PORT"
kubectl -n "$NS" port-forward svc/runlore "$REARM_PORT:8080" >/tmp/runlore-rearm-pf.log 2>&1 &
REARM_PF=$!; sleep 3

# Fresh fingerprints per fire clear the chart's 30m fingerprint dedup — this step
# tests the COALESCER layer, whose key (same groupKey) and alertname stay constant.
rearm_fire() { # rearm_fire <fingerprint>
  webhook_post rearm "$REARM_PORT" \
    "{\"groupKey\":\"rearm-gk\",\"alerts\":[{\"status\":\"firing\",\"labels\":{\"alertname\":\"RearmTest\",\"severity\":\"critical\",\"namespace\":\"prod\"},\"startsAt\":\"2026-01-01T00:00:00Z\",\"fingerprint\":\"$1\"}]}"
}

# (1) First fire: critical fast-path flushes -> investigation arms the cooldown.
rearm_fire rearm-fp-1
sleep 6
S0=$(scrape_metric "$REARM_PORT" investigations_started); S0=${S0:-0}

# (2) Uncontested re-fire inside the cooldown: absorbed, and log-visible (#288 B).
rearm_fire rearm-fp-2
sleep 4
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "coalesce cooldown suppression is log-visible" /tmp/runlore.log 'coalesce cooldown: suppressing alert.*rearm-gk'
S1=$(scrape_metric "$REARM_PORT" investigations_started); S1=${S1:-0}
if [[ "$S1" == "$S0" && "$S0" -ge 1 ]]; then
  green "PASS: uncontested re-fire absorbed by the coalesce cooldown (started stays $S0)"; PASS=$((PASS+1))
else red "FAIL: uncontested re-fire not absorbed (started $S0 -> $S1)"; FAIL=$((FAIL+1)); fi

# (3) Standing 👎 on the trigger: signed Slack interaction, value = the TriggerKey
# (curator.IncidentKey(alertname, ns, kind, name, cluster), lowercased — the same
# value the delivered message's feedback buttons carry).
slack_interact "$REARM_PORT" runlore_feedback_down "rearmtest|prod|||"
sleep 2
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "👎 recorded in the outcome ledger" /tmp/runlore.log 'slack feedback recorded.*rating=down'

# (4) Same re-fire again: the standing 👎 must bypass the cooldown (#288 A) into
# the buffer path — flushed by the sweep after the 5s debounce, investigated
# after that. Poll: debounce + sweep tick + a possibly busy single-worker queue.
rearm_fire rearm-fp-3
for _ in $(seq 1 15); do
  S2=$(scrape_metric "$REARM_PORT" investigations_started); S2=${S2:-0}
  [[ "$S2" -gt "$S1" ]] && break
  sleep 2
done
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
kill "$REARM_PF" 2>/dev/null || true; free_port "$REARM_PORT"
check "👎 bypass is log-visible" /tmp/runlore.log 'standing 👎 bypasses coalesce cooldown.*rearm-gk'
if [[ "$S2" -gt "$S1" ]]; then
  green "PASS: standing 👎 re-armed through the coalesce cooldown (started $S1 -> $S2)"; PASS=$((PASS+1))
else red "FAIL: standing 👎 did not re-arm investigation (started stuck at $S2)"; FAIL=$((FAIL+1)); fi

step "9/13 GitOps failure trigger (informer on a real API server)"
kubectl create ns apps >/dev/null 2>&1 || true
kubectl apply -f - <<'YAML'
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: { name: broken-app, namespace: apps }
spec: { path: ./apps, interval: 1m }
YAML
kubectl patch kustomization broken-app -n apps --subresource=status --type=merge -p \
  '{"status":{"conditions":[{"type":"Ready","status":"False","reason":"BuildFailed","message":"mock build failure","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}'
sleep 6
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "gitops failure -> investigate" /tmp/runlore.log 'source=gitops-failure|Kustomization/broken-app'

# Rung 2: approve a pending suspend action and verify it executes on the cluster.
PORT=18090; free_port "$PORT"
kubectl -n "$NS" port-forward svc/runlore "$PORT:8080" >/tmp/runlore-pf.log 2>&1 &
PF=$!; sleep 3
# first_action_id extracts the first pending action ID from the /actions JSON.
# python3 (already a script dependency), not `grep -oP` — BSD grep on macOS has
# no -P, which silently yielded an empty ID and failed the approval assertions.
first_action_id() {
  python3 -c 'import sys, re; m = re.search(r"\"ID\":\"([^\"]+)\"", sys.stdin.read()); print(m.group(1) if m else "")'
}
# (a) Token endpoint → execute (suspends broken-app).
ID=$(curl -s -H "X-Approval-Token: e2e-secret" "localhost:$PORT/actions" | first_action_id) || true
curl -s -o /dev/null -w "token approve HTTP %{http_code}\n" -X POST -H "X-Approval-Token: e2e-secret" "localhost:$PORT/actions/$ID/approve" || true
# (b) Signed Slack interaction → approve another pending action (HMAC over v0:ts:body).
ID2=$(curl -s -H "X-Approval-Token: e2e-secret" "localhost:$PORT/actions" | first_action_id) || true
if [[ -n "$ID2" ]]; then
  slack_interact "$PORT" runlore_approve "$ID2"
fi
kill "$PF" 2>/dev/null || true; free_port "$PORT"
sleep 3
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
SUSPENDED=$(kubectl get kustomization broken-app -n apps -o jsonpath='{.spec.suspend}' 2>/dev/null || true)
if [[ "$SUSPENDED" == "true" ]]; then green "PASS: approved action executed (broken-app suspended)"; PASS=$((PASS+1))
else red "FAIL: broken-app not suspended (spec.suspend=$SUSPENDED)"; FAIL=$((FAIL+1)); fi
check "execution audit-logged"          /tmp/runlore.log 'action approved and executed'
check "slack button approval executed"  /tmp/runlore.log 'slack approval executed'

step "9/11 rung-3 auto-execution + kill-switch"
# Reconfigure to auto mode: reversible actions execute WITHOUT human approval, gated
# by confidence + rate-limit + the kill-switch.
helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
  --set-string config.actions.mode=auto \
  --set-json config.actions.auto.min_confidence=0.5 \
  --set-json config.actions.auto.max_per_window=5 \
  --set-string config.actions.audit_log_path=/tmp/runlore-audit.jsonl \
  --set-string config.server.webhook_token_env=WEBHOOK_TOKEN \
  --set replicaCount=1 >/dev/null
kubectl -n "$NS" rollout status deploy/runlore --timeout=120s >/dev/null
wait_for_leader   # gate the rung-3 auto webhooks on leadership settling (#284)
PORT=18091; free_port "$PORT"
kubectl -n "$NS" port-forward svc/runlore "$PORT:8080" >/tmp/runlore-pf.log 2>&1 &
PF=$!; sleep 3
# Auto starts paused (fail-closed cold start); resume before exercising execution.
curl -s -o /dev/null -XPOST -H "X-Approval-Token: e2e-secret" "localhost:$PORT/actions/resume"
sleep 1
# (a) Auto executes: un-suspend broken-app, fire a fresh critical incident, expect auto
# to re-suspend it with no human in the loop.
kubectl patch kustomization broken-app -n apps --type=merge -p '{"spec":{"suspend":false}}' >/dev/null
curl -s -o /dev/null -XPOST -H "Authorization: Bearer e2e-webhook" "localhost:$PORT/webhook/alertmanager" \
  -d '{"alerts":[{"status":"firing","labels":{"alertname":"AutoTest1","severity":"critical","namespace":"apps","workload":"broken-app","workload_type":"Kustomization"},"startsAt":"2026-06-20T03:14:00Z","fingerprint":"auto-fp-1"}]}'
sleep 6
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "rung-3 auto enabled"            /tmp/runlore.log 'AUTO execution ENABLED'
check "auto-executed (no approval)"    /tmp/runlore.log 'auto-executed'
SUSP=$(kubectl get kustomization broken-app -n apps -o jsonpath='{.spec.suspend}' 2>/dev/null || true)
if [[ "$SUSP" == "true" ]]; then green "PASS: auto-execution suspended broken-app without human approval"; PASS=$((PASS+1))
else red "FAIL: auto did not suspend broken-app (spec.suspend=$SUSP)"; FAIL=$((FAIL+1)); fi
# (b) Kill-switch: pause, un-suspend, fire again, expect NO execution. The alert
# names the workload (like AutoTest1) so the action would be fully executable —
# proving it is the kill-switch, not the F2 target guard, that blocks it.
curl -s -o /dev/null -XPOST -H "X-Approval-Token: e2e-secret" "localhost:$PORT/actions/pause"
kubectl patch kustomization broken-app -n apps --type=merge -p '{"spec":{"suspend":false}}' >/dev/null
curl -s -o /dev/null -XPOST -H "Authorization: Bearer e2e-webhook" "localhost:$PORT/webhook/alertmanager" \
  -d '{"alerts":[{"status":"firing","labels":{"alertname":"AutoTest2","severity":"critical","namespace":"apps","workload":"broken-app","workload_type":"Kustomization"},"startsAt":"2026-06-20T03:14:00Z","fingerprint":"auto-fp-2"}]}'
sleep 6
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
kill "$PF" 2>/dev/null || true; free_port "$PORT"
check "kill-switch paused auto"        /tmp/runlore.log 'auto paused'
SUSP2=$(kubectl get kustomization broken-app -n apps -o jsonpath='{.spec.suspend}' 2>/dev/null || true)
if [[ "$SUSP2" != "true" ]]; then green "PASS: kill-switch blocked auto-execution (broken-app left un-suspended)"; PASS=$((PASS+1))
else red "FAIL: auto executed while paused (spec.suspend=$SUSP2)"; FAIL=$((FAIL+1)); fi

step "10/11 leader election + failover (scale to 2)"
# Scale via helm, not `kubectl scale`: Helm 4 applies server-side, and kubectl
# scale hands .spec.replicas to the "kubectl" field manager, which makes the
# next `helm upgrade` fail with a field-ownership conflict on that field.
helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
  --set replicaCount=2 >/dev/null
TOTAL=0; READY=0
for _ in $(seq 1 30); do
  TOTAL=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore --no-headers 2>/dev/null | wc -l | tr -d ' ')
  READY=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore \
    -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' 2>/dev/null | grep -c True || true)
  # Since #264 readiness is catalog warmth, not leadership: BOTH replicas must be
  # Ready (this is what lets `helm upgrade --wait` / Flux kstatus succeed in HA).
  [[ "$TOTAL" == "2" && "$READY" == "2" ]] && break
  sleep 2
done
if [[ "$TOTAL" == "2" && "$READY" == "2" ]]; then
  green "PASS: 2 replicas, BOTH Ready (readiness decoupled from leadership); leader is the Lease holder"; PASS=$((PASS+1))
else red "FAIL: replicas=$TOTAL ready=$READY (want 2 / 2)"; FAIL=$((FAIL+1)); fi

HOLDER=$(kubectl -n "$NS" get lease runlore-leader -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
# The holder identity is now ROUTABLE — <podName>_<podIP> (#264) — so a standby
# can proxy incoming work to the leader. Pod names are DNS-1123 (no '_' allowed),
# so stripping from the first underscore always recovers the pod name.
HOLDER_POD=${HOLDER%%_*}
if [[ "$HOLDER" == *_* && -n "$HOLDER_POD" ]]; then green "PASS: Lease held by $HOLDER (routable identity)"; PASS=$((PASS+1))
else red "FAIL: Lease holder '$HOLDER' lacks the routable <pod>_<ip> identity"; FAIL=$((FAIL+1)); fi

# Failover: delete the leader; a standby must acquire the Lease.
kubectl -n "$NS" delete pod "$HOLDER_POD" --wait=false >/dev/null 2>&1 || true
NEW=""
for _ in $(seq 1 30); do
  NEW=$(kubectl -n "$NS" get lease runlore-leader -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
  [[ -n "$NEW" && "$NEW" != "$HOLDER" ]] && break
  sleep 2
done
if [[ -n "$NEW" && "$NEW" != "$HOLDER" ]]; then green "PASS: failover — new leader $NEW"; PASS=$((PASS+1))
else red "FAIL: no failover (holder still '$NEW')"; FAIL=$((FAIL+1)); fi

step "10b/11 StatefulSet mode: per-replica persistence + failover"
# The Deployment path above shares ONE PVC across replicas via a hardcoded claimName
# — harmless here (single-node cluster, no cross-node attach conflict) but unsafe on a
# real multi-node cluster with an RWO StorageClass. Prove the StatefulSet path gives
# each replica its OWN volume and that leader election/failover still hold.
# accessModes=[ReadWriteOnce]: both k3d and kind default to a local-path-provisioner
# StorageClass, and local-path doesn't support RWX.
helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
  --set workloadKind=StatefulSet \
  --set persistence.enabled=true \
  --set persistence.accessModes='{ReadWriteOnce}' \
  --set replicaCount=2 >/dev/null
TOTAL=0; READY=0
for _ in $(seq 1 30); do
  TOTAL=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore --no-headers 2>/dev/null | wc -l | tr -d ' ')
  READY=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore \
    -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' 2>/dev/null | grep -c True || true)
  [[ "$TOTAL" == "2" && "$READY" == "2" ]] && break
  sleep 2
done
if [[ "$TOTAL" == "2" && "$READY" == "2" ]]; then
  green "PASS: StatefulSet — 2 replicas, BOTH Ready (readiness decoupled from leadership)"; PASS=$((PASS+1))
else red "FAIL: StatefulSet replicas=$TOTAL ready=$READY (want 2 / 2)"; FAIL=$((FAIL+1)); fi

BOUND=$(kubectl -n "$NS" get pvc -l app.kubernetes.io/name=runlore -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}' 2>/dev/null | grep -c Bound || true)
PVC_COUNT=$(kubectl -n "$NS" get pvc -l app.kubernetes.io/name=runlore --no-headers 2>/dev/null | wc -l | tr -d ' ')
if [[ "$PVC_COUNT" == "2" && "$BOUND" == "2" ]]; then
  green "PASS: 2 independent PVCs, both Bound (one per replica)"; PASS=$((PASS+1))
else red "FAIL: pvcs=$PVC_COUNT bound=$BOUND (want 2 / 2)"; FAIL=$((FAIL+1)); fi

# StatefulSet pod identities are STABLE ordinals (runlore-0, runlore-1): unlike the
# Deployment check above (a replacement pod always gets a fresh random suffix), a
# pod-delete (as opposed to a real node failure) lets the deleted replica's fast
# local restart legitimately race the standby for the freed lease and win it back
# under the SAME identity string — confirmed live: client-go's own "successfully
# acquired lease" log fired ~6s after deletion, for the SAME ordinal, and comparing
# the Lease object's holderIdentity/acquireTime via kubectl proved unreliable at
# distinguishing that from "no failover happened" (root cause not fully pinned
# down — plausibly a race between the read and the record update — but the
# leader's OWN log is authoritative and unambiguous, so use that instead: assert
# exactly one Ready pod again post-delete, and that whichever pod is leading now
# logged "acquired leadership" AFTER the deletion timestamp).
# A Terminating-but-not-yet-exited pod can still report Ready (its drain can take
# up to drainGracePeriod=25s if a GitOps-failure reinvestigation is in flight — the
# still-broken "broken-app" Kustomization from step 9 above keeps re-firing), so a
# "2 replicas / 1 ready" snapshot can be trivially true from the OLD leader's own
# steady state before it has even started terminating. Poll for the actual proof —
# a fresh "acquired leadership" log line after the deletion — inside the SAME loop,
# not as a separate check after breaking out early on a superficial ready-count.
SS_HOLDER=$(kubectl -n "$NS" get lease runlore-leader -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
SS_HOLDER_POD=${SS_HOLDER%%_*}   # identity is <podName>_<podIP> (#264)
DELETE_AT=$(date -u +%Y-%m-%dT%H:%M:%SZ)
kubectl -n "$NS" delete pod "$SS_HOLDER_POD" --wait=false >/dev/null 2>&1 || true
TOTAL=0; READY=0; NEW_LEADER=""; REACQUIRED=0
for _ in $(seq 1 60); do
  TOTAL=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore --no-headers 2>/dev/null | wc -l | tr -d ' ')
  READY=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore \
    -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' 2>/dev/null | grep -c True || true)
  NEW_LEADER=$(kubectl -n "$NS" get lease runlore-leader -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
  NEW_LEADER_POD=${NEW_LEADER%%_*}   # identity is <podName>_<podIP> (#264)
  REACQUIRED=0
  if [[ -n "$NEW_LEADER_POD" ]]; then
    REACQUIRED=$(kubectl -n "$NS" logs "$NEW_LEADER_POD" --since-time="$DELETE_AT" 2>/dev/null | grep -c "acquired leadership" || true)
  fi
  # Post-recovery steady state is BOTH pods Ready again (#264) + a fresh
  # acquisition logged after the deletion timestamp (the authoritative proof).
  [[ "$TOTAL" == "2" && "$READY" == "2" && "$REACQUIRED" -gt 0 ]] && break
  sleep 2
done
if [[ "$TOTAL" == "2" && "$READY" == "2" && -n "$NEW_LEADER" && "$REACQUIRED" -gt 0 ]]; then
  green "PASS: StatefulSet failover — $NEW_LEADER logged a fresh acquisition after deletion"; PASS=$((PASS+1))
else
  red "FAIL: StatefulSet failover (replicas=$TOTAL ready=$READY leader='$NEW_LEADER' fresh_acquisitions=$REACQUIRED)"
  FAIL=$((FAIL+1))
  echo "--- diagnostics: lease object ---"; kubectl -n "$NS" get lease runlore-leader -o yaml 2>&1
  echo "--- diagnostics: pods ---"; kubectl -n "$NS" get pods -l app.kubernetes.io/name=runlore -o wide 2>&1
  [[ -n "$NEW_LEADER_POD" ]] && { echo "--- diagnostics: $NEW_LEADER_POD logs ---"; kubectl -n "$NS" logs "$NEW_LEADER_POD" --tail=40 2>&1; }
fi

# Revert to Deployment mode / replicaCount=1: step 11 below assumes `deploy/runlore`.
helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
  --set workloadKind=Deployment \
  --set persistence.enabled=false \
  --set replicaCount=1 >/dev/null
for _ in $(seq 1 30); do
  kubectl -n "$NS" rollout status deployment/runlore --timeout=5s >/dev/null 2>&1 && break
  sleep 2
done
if kubectl -n "$NS" get deployment/runlore >/dev/null 2>&1; then
  green "PASS: reverted to Deployment mode cleanly"; PASS=$((PASS+1))
else red "FAIL: Deployment did not come back after reverting workloadKind"; FAIL=$((FAIL+1)); fi

step "11/11 ArgoCD engine (reconfigure + Application Degraded)"
kubectl apply -f - <<'YAML'
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: { name: applications.argoproj.io }
spec:
  group: argoproj.io
  scope: Namespaced
  names: { kind: Application, plural: applications, singular: application, listKind: ApplicationList }
  versions:
    - name: v1alpha1
      served: true
      storage: true
      subresources: { status: {} }
      schema:
        openAPIV3Schema: { type: object, x-kubernetes-preserve-unknown-fields: true }
YAML
kubectl wait --for=condition=Established crd/applications.argoproj.io --timeout=30s
# Switch the engine to argocd (reuse prior values; back to 1 replica for a quick roll).
# Reconfigure to the argocd engine. The chart's Recreate strategy makes this
# in-place update roll cleanly under leader election (old pods terminate first).
helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
  --set replicaCount=1 --set-string config.gitops.engine=argocd \
  --set-string config.actions.mode=approve >/dev/null
kubectl -n "$NS" rollout status deploy/runlore --timeout=120s
wait_for_leader   # gate the argocd Application trigger on leadership settling (#284)
sleep 3
kubectl apply -f - <<'YAML'
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: { name: broken-argo, namespace: apps }
spec:
  source: { repoURL: "https://github.com/org/repo", path: apps }
  syncPolicy: { automated: { prune: true, selfHeal: true } }
YAML
kubectl patch application broken-argo -n apps --subresource=status --type=merge -p \
  '{"status":{"health":{"status":"Degraded"},"sync":{"revision":"deadbeef","status":"OutOfSync"},"operationState":{"message":"image pull backoff"}}}'
sleep 6
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "argocd engine active"          /tmp/runlore.log 'engine=argocd'
check "argocd failure -> investigate" /tmp/runlore.log 'Application/broken-argo'

# Rung 2 parity (M3): the mock proposed pausing auto-sync on the Application;
# approve it via the token endpoint and verify the executor (a) removed
# spec.syncPolicy.automated and (b) preserved the prior policy in the
# runlore.io/paused-sync-automated annotation — the reversibility contract.
check "argocd action queued for approval" /tmp/runlore.log 'actions registered for approval'
APORT=18092; free_port "$APORT"
kubectl -n "$NS" port-forward svc/runlore "$APORT:8080" >/tmp/runlore-argo-pf.log 2>&1 &
APF=$!; sleep 3
AID=$(curl -s -H "X-Approval-Token: e2e-secret" "localhost:$APORT/actions" | first_action_id) || true
curl -s -o /dev/null -w "argo approve HTTP %{http_code}\n" -X POST \
  -H "X-Approval-Token: e2e-secret" "localhost:$APORT/actions/$AID/approve" || true
kill "$APF" 2>/dev/null || true; free_port "$APORT"
sleep 3
AUTOMATED=$(kubectl get application broken-argo -n apps -o jsonpath='{.spec.syncPolicy.automated}' 2>/dev/null || true)
SAVED=$(kubectl get application broken-argo -n apps -o jsonpath='{.metadata.annotations.runlore\.io/paused-sync-automated}' 2>/dev/null || true)
if [[ -z "$AUTOMATED" && "$SAVED" == *'"prune":true'* ]]; then
  green "PASS: approved argocd action paused auto-sync and preserved the prior policy ($SAVED)"; PASS=$((PASS+1))
else
  red "FAIL: argocd pause (automated='$AUTOMATED' saved='$SAVED'; want automated removed + policy saved)"; FAIL=$((FAIL+1))
fi
kubectl -n "$NS" logs deploy/runlore > /tmp/runlore.log 2>&1
check "argocd execution audit-logged" /tmp/runlore.log 'action approved and executed'

# The chart's network rule is off above, so nothing has shown that it lets RunLore work.
# Turned on with no extraEgress, the mocks' ports (model, Slack, metrics, logs on
# $MOCK_PORT) are reachable only because the chart opens the ports of the addresses in
# `config`. k3d only: k3s enforces NetworkPolicy, other providers may not.
if [[ "$PROVIDER" == "k3d" ]]; then
  step "12 network rule on: the configured ports are open"
  helm upgrade runlore deploy/helm/runlore -n "$NS" --reuse-values \
    --set networkPolicy.enabled=true >/dev/null
  # A new pod: a connection opened before the rule could otherwise outlive it.
  kubectl -n "$NS" rollout restart deploy/runlore >/dev/null
  kubectl -n "$NS" rollout status deploy/runlore --timeout=120s
  wait_for_leader
  before=$(grep -c 'MOCK chat/completions' /tmp/runlore-mock.log || true)
  NPORT=18093; free_port "$NPORT"
  kubectl -n "$NS" port-forward svc/runlore "$NPORT:8080" >/tmp/runlore-netpol-pf.log 2>&1 &
  NPF=$!; sleep 3
  webhook_post netpol "$NPORT" '{"alerts":[{"status":"firing","labels":{"alertname":"E2ENetworkRule","severity":"critical","namespace":"apps"},"annotations":{"summary":"network rule check"},"startsAt":"2026-01-01T00:00:00Z"}]}'
  after=$before
  for _ in $(seq 1 45); do
    after=$(grep -c 'MOCK chat/completions' /tmp/runlore-mock.log || true)
    [[ "$after" -gt "$before" ]] && break
    sleep 2
  done
  kill "$NPF" 2>/dev/null || true; free_port "$NPORT"
  if [[ "$after" -gt "$before" ]]; then
    green "PASS: with the network rule on, RunLore reaches the model on port $MOCK_PORT"; PASS=$((PASS+1))
  else
    red "FAIL: with the network rule on, the model was never called on port $MOCK_PORT"; FAIL=$((FAIL+1))
    kubectl -n "$NS" get networkpolicy runlore -o yaml
    kubectl -n "$NS" logs deploy/runlore --tail=40
  fi
fi

step "RESULTS"
echo "PASS=$PASS FAIL=$FAIL"
echo "--- runlore.log (tail) ---"; tail -n 15 /tmp/runlore.log
echo "--- mock.log (tail) ---";   tail -n 15 /tmp/runlore-mock.log
if [[ "$FAIL" == "0" ]]; then
  green "ALL FEATURES VERIFIED"
else
  red "$FAIL CHECK(S) FAILED"
  exit 1
fi
