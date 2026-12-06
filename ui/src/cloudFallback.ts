import type {
  ActionView,
  AuditEntry,
  CatalogEntryView,
  ComposioConnectResult,
  ComposioStatus,
  ConnectorView,
  DiagnosisReviewStatus,
  EvalCompareReport,
  IncidentRecord,
  MCPCallResult,
  MCPServerView,
  ScenarioSpec,
  SystemState,
} from './types';

const nowIso = () => new Date().toISOString();

const SCENARIOS: ScenarioSpec[] = [
  {
    id: 'gitops-bad-rollout',
    name: 'GitOps Bad Rollout (Nonexistent Image)',
    category: 'gitops-change',
    severity: 'critical',
    environment: 'prod',
    namespace: 'boutique',
    workload: 'checkoutservice',
    alert_name: 'KubePodCrashLooping',
    prompt: 'Investigate checkoutservice ImagePullBackOff / CrashLoopBackOff after GitOps rollout.',
    fault_injection_cmd: 'kubectl -n boutique set image deploy/checkoutservice server=gcr.io/demo/checkout:v9.9.9-missing',
    known_root_cause: 'PR #482 bumped checkoutservice image tag to non-existent v9.9.9-missing.',
    expected_change_ref: 'PR #482 (aaa111..bbb222)',
  },
  {
    id: 'cilium-egress-deny',
    name: 'Cilium NetworkPolicy Blocking Payment Egress',
    category: 'network-policy',
    severity: 'critical',
    environment: 'prod',
    namespace: 'boutique',
    workload: 'paymentservice',
    alert_name: 'PaymentGatewayErrors',
    prompt: 'Diagnose sudden TLS dial timeouts from paymentservice to Stripe gateway.',
    fault_injection_cmd: 'kubectl -n boutique apply -f hack/faults/payment-egress-deny.yaml',
    known_root_cause: 'CiliumNetworkPolicy payment-egress-deny dropped TCP/443 egress.',
    expected_change_ref: 'CiliumNetworkPolicy/payment-egress-deny',
  },
  {
    id: 'redis-oomkill',
    name: 'Helm Bump Lowered Redis Memory Limit (OOMKilled)',
    category: 'resource-saturation',
    severity: 'critical',
    environment: 'prod',
    namespace: 'boutique',
    workload: 'cartservice',
    alert_name: 'KubeContainerOOMKilled',
    prompt: 'cartservice pods terminating with exitCode=137 under peak checkout load.',
    fault_injection_cmd: 'helm upgrade cartservice --set resources.limits.memory=128Mi',
    known_root_cause: 'Helm rev 19 reduced memory limit from 512Mi to 128Mi causing OOMKilled.',
    expected_change_ref: 'Helm rev 19 (88f10b)',
  },
  {
    id: 'missing-telemetry-logs-down',
    name: 'Missing Logs Backend (503 Resilience)',
    category: 'resilience',
    severity: 'warning',
    environment: 'prod',
    namespace: 'boutique',
    workload: 'shippingservice',
    alert_name: 'ShippingServiceHigh5xx',
    prompt: 'Investigate elevated 5xx on shippingservice while VictoriaLogs returns 503.',
    fault_injection_cmd: 'kubectl -n monitoring scale deploy/victorialogs --replicas=0',
    known_root_cause: 'GitOps PR #419 lowered worker concurrency; VictoriaLogs outage logged in data_gaps.',
    expected_change_ref: '55d21a',
    has_missing_data: true,
  },
];

const DEFAULT_CONNECTORS: ConnectorView[] = [
  { id: 'composio', name: 'Composio Managed Auth', category: 'AI & Control', status: 'ready', detail: 'Managed OAuth & 250+ MCP toolkits (Slack, GitHub, PagerDuty, Jira, Datadog, Sentry)', config_hint: 'COMPOSIO_API_KEY=...' },
  { id: 'gemini', name: 'Google Gemini API', category: 'AI & Control', status: 'simulated', detail: 'Deterministic replay active on static Vercel preview (connect live backend for Gemini streaming)', config_hint: 'GEMINI_API_KEY=...', icon_path: '/logos/google.svg' },
  { id: 'mcp-server', name: 'Fulcrum MCP Server (/mcp)', category: 'AI & Control', status: 'connected', detail: 'Exposes kb_search, kb_get, gitops_what_changed, and runlore_incidents over Streamable HTTP', config_hint: 'POST /mcp', endpoint: '/mcp' },
  { id: 'kubectl', name: 'Kubernetes & GitOps', category: 'Infrastructure', status: 'connected', detail: 'Deep pod, Deployment, Event, and Flux/ArgoCD GitOps diff inspection', config_hint: 'gitops.engine: flux | argocd', icon_path: '/logos/kubernetes.svg' },
  { id: 'gcp', name: 'Google Cloud', category: 'Infrastructure', status: 'ready', detail: 'GKE clusters, Cloud Logging (via Composio), Cloud Monitoring, and Vertex AI', config_hint: 'Composio google_cloud_logging', icon_path: '/logos/gcp.svg', composio_slug: 'google_cloud_logging' },
  { id: 'aws', name: 'AWS & CloudWatch', category: 'Infrastructure', status: 'ready', detail: 'EKS clusters, CloudWatch SNS alarms, and IAM change tracking', config_hint: 'AWS_ROLE_ARN', icon_path: '/logos/aws.ico' },
  { id: 'azure', name: 'Microsoft Azure', category: 'Infrastructure', status: 'ready', detail: 'AKS clusters and Azure Monitor alerts', config_hint: 'AZURE_TENANT_ID', icon_path: '/logos/azure.ico' },
  { id: 'cloudflare', name: 'Cloudflare', category: 'Infrastructure', status: 'ready', detail: 'WAF events, DNS records, and origin 502 triage', config_hint: 'CF_API_TOKEN', icon_path: '/logos/cloudflare.svg' },
  { id: 'tailscale', name: 'Tailscale', category: 'Infrastructure', status: 'ready', detail: 'Tailnet reachability and ACL diffs', config_hint: 'TAILSCALE_OAUTH_CLIENT_ID', icon_path: '/logos/tailscale.svg' },
  { id: 'grafana', name: 'Grafana & Prometheus', category: 'Monitoring', status: 'connected', detail: 'PromQL time-series anomaly queries, Tempo traces, and alert rules', config_hint: 'GRAFANA_URL', icon_path: '/logos/grafana.svg' },
  { id: 'datadog', name: 'Datadog', category: 'Monitoring', status: 'ready', detail: 'Datadog logs, APM flamegraphs, and monitor alerts', config_hint: 'DD_API_KEY + DD_APP_KEY', icon_path: '/logos/datadog.svg', composio_slug: 'datadog' },
  { id: 'elastic', name: 'Elastic Cloud', category: 'Monitoring', status: 'ready', detail: 'Elasticsearch logs and Kibana alerting rules', config_hint: 'ELASTIC_CLOUD_ID', icon_path: '/logos/elastic.svg' },
  { id: 'splunk', name: 'Splunk', category: 'Monitoring', status: 'ready', detail: 'SPL log search and saved correlation searches', config_hint: 'SPLUNK_BASE_URL', icon_path: '/logos/splunk.svg' },
  { id: 'sentry', name: 'Sentry', category: 'Monitoring', status: 'ready', detail: 'Stacktraces, regression commits, and release error spikes', config_hint: 'SENTRY_AUTH_TOKEN', icon_path: '/logos/sentry.svg', composio_slug: 'sentry' },
  { id: 'dynatrace', name: 'Dynatrace', category: 'Monitoring', status: 'ready', detail: 'Davis problem notifications and trace spans', config_hint: 'DT_ENV_URL', icon_path: '/logos/dynatrace.svg' },
  { id: 'newrelic', name: 'New Relic', category: 'Monitoring', status: 'ready', detail: 'NRQL metrics, logs, and NerdGraph alert issues', config_hint: 'NEW_RELIC_API_KEY', icon_path: '/logos/newrelic.svg' },
  { id: 'netdata', name: 'Netdata', category: 'Monitoring', status: 'ready', detail: 'Per-second node telemetry and cgroup saturation', config_hint: 'NETDATA_CLOUD_TOKEN', icon_path: '/logos/netdata.svg' },
  { id: 'coroot', name: 'Coroot', category: 'Monitoring', status: 'ready', detail: 'eBPF service maps and SLO burn rate diagnostics', config_hint: 'COROOT_URL', icon_path: '/logos/coroot.svg' },
  { id: 'thousandeyes', name: 'ThousandEyes', category: 'Monitoring', status: 'ready', detail: 'BGP path visualization and DNS/HTTP synthetic probes', config_hint: 'THOUSANDEYES_BEARER_TOKEN', icon_path: '/logos/thousandeyes.svg' },
  { id: 'pagerduty', name: 'PagerDuty', category: 'Incident Management', status: 'ready', detail: 'Trigger grounded Fulcrum RCA from PagerDuty v3 webhooks', config_hint: 'PAGERDUTY_WEBHOOK_SECRET', icon_path: '/logos/pagerduty.svg', composio_slug: 'pagerduty' },
  { id: 'opsgenie', name: 'OpsGenie / JSM', category: 'Incident Management', status: 'ready', detail: 'On-call schedule lookup and alert deduplication', config_hint: 'OPSGENIE_API_KEY', icon_path: '/logos/opsgenie.svg' },
  { id: 'incidentio', name: 'incident.io', category: 'Incident Management', status: 'ready', detail: 'Severity-filtered RCA dispatch and timeline sync', config_hint: 'INCIDENT_IO_API_KEY', icon_path: '/logos/incidentio.svg' },
  { id: 'servicenow', name: 'ServiceNow', category: 'Incident Management', status: 'ready', detail: 'Investigate ITSM tickets and write work notes', config_hint: 'SERVICENOW_INSTANCE', icon_path: '/logos/servicenow.svg' },
  { id: 'bigpanda', name: 'BigPanda', category: 'Incident Management', status: 'ready', detail: 'Ingest pre-correlated alert clusters', config_hint: 'BIGPANDA_API_KEY', icon_path: '/logos/bigpanda.svg' },
  { id: 'github', name: 'GitHub & KB Forge', category: 'Development', status: 'simulated', detail: 'PR diffs and OKF KB PR curation (screened by threatcheck)', config_hint: 'GITHUB_TOKEN', icon_path: '/logos/github.svg', composio_slug: 'github' },
  { id: 'gitlab', name: 'GitLab', category: 'Development', status: 'ready', detail: 'Merge request diffs and CI pipeline failures', config_hint: 'GITLAB_TOKEN', icon_path: '/logos/gitlab.svg', composio_slug: 'gitlab' },
  { id: 'bitbucket', name: 'Bitbucket', category: 'Development', status: 'ready', detail: 'Repository commits and deployment PRs', config_hint: 'BITBUCKET_APP_PASSWORD', icon_path: '/logos/bitbucket.svg', composio_slug: 'bitbucket' },
  { id: 'jenkins', name: 'Jenkins', category: 'CI/CD', status: 'ready', detail: 'Inspect failing pipeline stages and builds', config_hint: 'JENKINS_URL', icon_path: '/logos/jenkins.svg' },
  { id: 'spinnaker', name: 'Spinnaker', category: 'CI/CD', status: 'ready', detail: 'Correlate canary rollouts with latency spikes', config_hint: 'SPINNAKER_GATE_URL', icon_path: '/logos/spinnaker.svg' },
  { id: 'slack', name: 'Slack ChatOps', category: 'Communication', status: 'simulated', detail: 'Interactive Block Kit cards & @fulcrum thread capture', config_hint: 'SLACK_WEBHOOK_URL', icon_path: '/logos/slack.png', composio_slug: 'slack' },
  { id: 'teams', name: 'Microsoft Teams', category: 'Communication', status: 'ready', detail: 'Adaptive Cards for @fulcrum mentions and approvals', config_hint: 'TEAMS_WEBHOOK_URL', icon_path: '/logos/teams.svg', composio_slug: 'microsoft_teams' },
  { id: 'google-chat', name: 'Google Chat', category: 'Communication', status: 'ready', detail: 'Post grounded incident summaries into Spaces', config_hint: 'GOOGLE_CHAT_WEBHOOK_URL', icon_path: '/logos/google-chat.svg', composio_slug: 'google_chat' },
  { id: 'jira', name: 'Jira', category: 'Documentation', status: 'ready', detail: 'Link postmortem action items and release tickets', config_hint: 'ATLASSIAN_API_TOKEN', icon_path: '/logos/jira.svg', composio_slug: 'jira' },
  { id: 'confluence', name: 'Confluence', category: 'Documentation', status: 'ready', detail: 'Index team runbooks for unified instant recall', config_hint: 'ATLASSIAN_API_TOKEN', icon_path: '/logos/confluence.svg', composio_slug: 'confluence' },
  { id: 'notion', name: 'Notion', category: 'Documentation', status: 'ready', detail: 'Export postmortems and sync SOP pages', config_hint: 'NOTION_INTEGRATION_TOKEN', icon_path: '/logos/notion.svg', composio_slug: 'notion' },
];

const DEFAULT_SERVERS: MCPServerView[] = [
  {
    id: 'runlore-local',
    name: 'Fulcrum Built-in MCP Server',
    transport: 'builtin',
    url: '/mcp',
    status: 'connected',
    connected_at: nowIso(),
    tools: [
      { name: 'gitops_what_changed', full_name: 'runlore-local__gitops_what_changed', description: 'Inspect recent GitOps commits and unified YAML diffs for a namespace.', input_schema: {}, enabled: true, sample_args: '{"namespace": "boutique"}' },
      { name: 'kb_search', full_name: 'runlore-local__kb_search', description: 'Search merged OKF knowledge entries.', input_schema: {}, enabled: true, sample_args: '{"query": "checkoutservice imagepullbackoff", "k": 5}' },
      { name: 'kb_get', full_name: 'runlore-local__kb_get', description: 'Fetch full OKF incident markdown by path.', input_schema: {}, enabled: true, sample_args: '{"path": "incidents/checkoutservice-rollout.md"}' },
      { name: 'runlore_incidents', full_name: 'runlore-local__runlore_incidents', description: 'List recent Fulcrum investigations and verdicts.', input_schema: {}, enabled: true, sample_args: '{"limit": 10}' },
    ],
  },
];

let seededIncidents: IncidentRecord[] = [
  {
    id: 'inc-seed-1',
    scenario_id: 'gitops-bad-rollout',
    fault_category: 'gitops-change',
    title: 'KubePodCrashLooping · checkoutservice rollout regression',
    alert_name: 'KubePodCrashLooping',
    severity: 'critical',
    environment: 'prod',
    namespace: 'boutique',
    workload: 'checkoutservice',
    trigger_key: 'boutique/checkoutservice',
    coalesced_workloads: ['checkoutservice-7d9c4b', 'checkoutservice-7d9c4f'],
    status: 'completed',
    mode: 'offline_replay',
    model: 'gemini-2.5-flash',
    started_at: nowIso(),
    completed_at: nowIso(),
    duration_ms: 420,
    recalled: false,
    verified: true,
    pre_verify_confidence: 0.91,
    confidence: 0.94,
    verdict: 'action_required',
    root_causes: [
      {
        summary: 'PR #482 bumped checkoutservice image tag to non-existent gcr.io/demo/checkout:v9.9.9-missing',
        confidence: 0.94,
        change_ref: 'PR #482 (aaa111..bbb222)',
        evidence: [
          'what_changed: PR #482 modified manifests/boutique/checkoutservice.yaml (-v9.9.8 +v9.9.9-missing)',
          'kube_events: Failed to pull image "gcr.io/demo/checkout:v9.9.9-missing": manifest unknown',
        ],
        grounding: { traced: 2, total: 2 },
        suggested_action: 'Revert GitOps PR #482 to restore v9.9.8',
        reversible: true,
      },
    ],
    ruled_out: ['Node disk pressure (all nodes Ready with >40% free headroom)'],
    data_gaps: [],
    unresolved: [],
    grounding: { traced: 2, total: 2 },
    usage: { model_calls: 4, input_tokens: 1840, output_tokens: 410, cached_input_tokens: 920, cost_usd: 0.00042, priced: true },
    retries: 0,
    steps: [
      { step: 1, tool: 'what_changed', args: '{"namespace":"boutique"}', output: 'commit bbb222 (PR #482): image: v9.9.8 -> v9.9.9-missing', duration_ms: 35, timestamp: nowIso() },
      { step: 2, tool: 'kube_events', args: '{"workload":"checkoutservice"}', output: 'Warning Failed: ErrImagePull for v9.9.9-missing', duration_ms: 42, timestamp: nowIso() },
    ],
    actions: [
      {
        id: 'act-seed-1',
        op: 'revert_pr',
        description: 'Revert GitOps PR #482 on online-boutique/gitops',
        target: 'Deployment/boutique/checkoutservice',
        reversible: true,
        blast_radius: 1,
        status: 'pending',
        dry_run_preview: 'DRY-RUN: Would open revert commit for PR #482 (checkoutservice image -> v9.9.8)',
      },
    ],
    slack_card: {
      channel: '#incidents',
      message_ts: '1765000000.001',
      delivered_live: false,
      payload: { text: 'Root cause found for checkoutservice', blocks: [] },
      thread_replies: [],
    },
    pull_request: {
      id: 'pr-1',
      number: 1,
      title: 'docs(kb): checkoutservice rollout failed due to nonexistent image tag',
      url: 'https://github.com/fulcrum-kb/catalog/pull/1',
      entry_path: 'incidents/checkoutservice-rollout.md',
      state: 'open',
      live_forge: false,
      labels: ['okf-incident', 'change-aware'],
      threatcheck_passed: true,
      markdown_body: '---\ntype: incident\nresource: Deployment/boutique/checkoutservice\n---\n## Cause\nPR #482 referenced missing image v9.9.9-missing.',
      comments: [],
      created_at: nowIso(),
    },
    diagnosis_review: { status: 'pending' },
  },
];

let auditTrail: AuditEntry[] = [];
let catalogEntries: CatalogEntryView[] = [];
let composioKey = '';
let evalCache: EvalCompareReport | null = null;

function addAudit(actor: string, op: string, target: string, decision: string, reason = '') {
  auditTrail = [
    {
      seq: auditTrail.length + 1,
      timestamp: nowIso(),
      actor,
      op,
      target,
      decision,
      reason,
      hash: Math.random().toString(16).slice(2, 14),
    },
    ...auditTrail,
  ];
}

export const cloudFallback = {
  getState: (): SystemState => ({
    mode: 'offline_replay',
    gemini_configured: false,
    gemini_model: 'gemini-2.5-flash',
    slack_live: false,
    forge_live: false,
    actions_mode: 'approve',
    catalog_entries: catalogEntries.length,
    rate_limit_retries_total: 0,
    scenarios: SCENARIOS,
    audit_log: auditTrail,
  }),
  listIncidents: () => ({ incidents: seededIncidents }),
  triggerIncident: (body: { scenario_id?: string; alert_name?: string; namespace?: string; workload?: string; prompt?: string }) => {
    const sc = SCENARIOS.find((s) => s.id === body.scenario_id);
    const id = `inc-${Date.now()}`;
    const workload = sc?.workload || body.workload || 'checkoutservice';
    const ns = sc?.namespace || body.namespace || 'boutique';
    const alert = sc?.alert_name || body.alert_name || 'CustomRCA';
    const recalled = catalogEntries.find((c) => c.resource.includes(workload));
    const rec: IncidentRecord = {
      id,
      scenario_id: sc?.id,
      title: sc?.name || body.prompt || `${alert} · ${ns}/${workload}`,
      alert_name: alert,
      severity: 'critical',
      environment: 'prod',
      namespace: ns,
      workload,
      trigger_key: `${ns}/${workload}`,
      status: 'completed',
      mode: 'offline_replay',
      model: 'gemini-2.5-flash',
      started_at: nowIso(),
      completed_at: nowIso(),
      duration_ms: recalled ? 45 : 380,
      recalled: Boolean(recalled),
      recalled_entry: recalled?.path,
      verified: true,
      pre_verify_confidence: 0.9,
      confidence: 0.94,
      verdict: 'action_required',
      root_causes: [
        {
          summary: sc?.known_root_cause || `Correlated recent GitOps change affecting ${ns}/${workload}`,
          confidence: 0.94,
          change_ref: sc?.expected_change_ref || 'gitops/latest',
          evidence: [
            `what_changed: traced change on ${ns}/${workload}`,
            sc?.has_missing_data ? 'VictoriaLogs 503 recorded in data_gaps' : `metrics: p99 error spike aligned with rollout`,
          ],
          grounding: { traced: 2, total: 2 },
          suggested_action: 'Revert offending GitOps change after human review',
          reversible: true,
        },
      ],
      ruled_out: [],
      data_gaps: sc?.has_missing_data ? ['VictoriaLogs returned HTTP 503 during window'] : [],
      unresolved: [],
      grounding: { traced: 2, total: 2 },
      usage: { model_calls: recalled ? 1 : 4, input_tokens: 1400, output_tokens: 340, cached_input_tokens: 700, cost_usd: 0.00031, priced: true },
      retries: 0,
      steps: [{ step: 1, tool: 'what_changed', args: `{"namespace":"${ns}"}`, output: `Diff inspected on ${ns}/${workload}`, duration_ms: 28, timestamp: nowIso() }],
      actions: recalled
        ? []
        : [{ id: `act-${Date.now()}`, op: 'revert_pr', description: `Revert change on ${ns}/${workload}`, target: `Deployment/${ns}/${workload}`, reversible: true, blast_radius: 1, status: 'pending', dry_run_preview: `DRY-RUN ready for ${ns}/${workload}` }],
      slack_card: { channel: '#incidents', message_ts: `${Date.now()}`, delivered_live: false, payload: { text: alert, blocks: [] }, thread_replies: [] },
      pull_request: recalled ? undefined : { id: `pr-${seededIncidents.length + 1}`, number: seededIncidents.length + 1, title: `docs(kb): ${workload} incident`, url: '#', entry_path: `incidents/${workload}.md`, state: 'open', live_forge: false, labels: ['okf-incident'], threatcheck_passed: true, markdown_body: `# ${workload}\n\nVerified cause: ${sc?.known_root_cause || body.prompt}`, comments: [], created_at: nowIso() },
      diagnosis_review: { status: 'pending' },
    };
    seededIncidents = [rec, ...seededIncidents];
    return rec;
  },
  reviewDiagnosis: (id: string, body: { status: DiagnosisReviewStatus; corrected_cause?: string; notes?: string }) => {
    seededIncidents = seededIncidents.map((inc) =>
      inc.id === id ? { ...inc, diagnosis_review: { ...body, reviewer: 'oncall-sre', updated_at: nowIso() } } : inc,
    );
    addAudit('oncall-sre', 'diagnosis.review', id, body.status, body.corrected_cause || body.notes || '');
    return seededIncidents.find((i) => i.id === id)!;
  },
  approveAction: (actionId: string) => {
    seededIncidents = seededIncidents.map((inc) => ({
      ...inc,
      actions: inc.actions.map((a) => (a.id === actionId ? { ...a, status: 'executed', reviewed_by: 'oncall-sre', result_url: '#executed-ok' } : a)),
    }));
    addAudit('oncall-sre', 'action.approve', actionId, 'executed', 'Approved by operator');
    return seededIncidents.find((i) => i.actions.some((a) => a.id === actionId)) || seededIncidents[0];
  },
  rejectAction: (actionId: string, reason: string) => {
    seededIncidents = seededIncidents.map((inc) => ({
      ...inc,
      actions: inc.actions.map((a) => (a.id === actionId ? { ...a, status: 'blocked', decision_reason: reason } : a)),
    }));
    addAudit('oncall-sre', 'action.block', actionId, 'blocked', reason);
    return seededIncidents.find((i) => i.actions.some((a) => a.id === actionId)) || seededIncidents[0];
  },
  dryRunAction: (actionId: string): ActionView => ({
    id: actionId,
    op: 'revert_pr',
    description: 'Dry-run verified',
    target: 'Deployment/boutique/checkoutservice',
    reversible: true,
    blast_radius: 1,
    status: 'pending',
    dry_run_preview: 'DRY-RUN refreshed: 0 unexpected diff conflicts.',
  }),
  slackInteract: (body: { incident_id: string; action: string; action_id?: string; text?: string; window?: string }) => {
    if (body.action === 'approve' && body.action_id) return cloudFallback.approveAction(body.action_id);
    if (body.action === 'reject' && body.action_id) return cloudFallback.rejectAction(body.action_id, 'Rejected in Slack');
    seededIncidents = seededIncidents.map((inc) => {
      if (inc.id !== body.incident_id || !inc.slack_card) return inc;
      const card = { ...inc.slack_card };
      if (body.action === 'feedback_up') card.feedback_vote = 'up';
      if (body.action === 'feedback_down') card.feedback_vote = 'down';
      if (body.action === 'silence') { card.silenced_until = nowIso(); card.silenced_by = 'oncall-sre'; }
      if (body.action === 'thread_reply' && body.text) {
        card.thread_replies = [...card.thread_replies, { id: `rep-${Date.now()}`, author: 'oncall-sre', text: body.text, role: 'engineer', timestamp: nowIso() }];
      }
      return { ...inc, slack_card: card };
    });
    return seededIncidents.find((i) => i.id === body.incident_id)!;
  },
  mergePR: (prNumber: number) => {
    seededIncidents = seededIncidents.map((inc) => {
      if (!inc.pull_request || inc.pull_request.number !== prNumber) return inc;
      catalogEntries = [{ path: inc.pull_request.entry_path, title: inc.pull_request.title, type: 'incident', resource: `Deployment/${inc.namespace}/${inc.workload}`, description: inc.title, recalls: 0, resolved: 1, trust_factor: 0.94, body: inc.pull_request.markdown_body }, ...catalogEntries];
      addAudit('oncall-sre', 'pr.merge', inc.pull_request.entry_path, 'merged', 'OKF entry indexed');
      return { ...inc, pull_request: { ...inc.pull_request, state: 'merged', merged_at: nowIso() } };
    });
    return seededIncidents.find((i) => i.pull_request?.number === prNumber) || seededIncidents[0];
  },
  closePR: (prNumber: number) => {
    seededIncidents = seededIncidents.map((inc) => (inc.pull_request?.number === prNumber ? { ...inc, pull_request: { ...inc.pull_request, state: 'closed' } } : inc));
    return seededIncidents[0];
  },
  listCatalog: () => ({ entries: catalogEntries }),
  getConnectors: () => ({ connectors: DEFAULT_CONNECTORS, mcp_servers: DEFAULT_SERVERS }),
  connectConnector: (body: { id: string; connected: boolean; endpoint?: string; account_label?: string }) => {
    const idx = DEFAULT_CONNECTORS.findIndex((c) => c.id === body.id);
    if (idx >= 0) {
      DEFAULT_CONNECTORS[idx] = {
        ...DEFAULT_CONNECTORS[idx],
        status: body.connected ? 'connected' : 'ready',
        account_label: body.connected ? body.account_label || 'production' : undefined,
        endpoint: body.endpoint ?? DEFAULT_CONNECTORS[idx].endpoint,
        connected_at: body.connected ? nowIso() : undefined,
      };
      addAudit('operator', body.connected ? 'connector.connected' : 'connector.disconnected', body.id, body.connected ? 'connected' : 'disconnected');
      return DEFAULT_CONNECTORS[idx];
    }
    return DEFAULT_CONNECTORS[0];
  },
  getComposioStatus: (): ComposioStatus => ({
    configured: composioKey !== '',
    mode: composioKey !== '' ? 'live_composio' : 'sandbox_oauth',
    base_url: 'https://backend.composio.dev/api/v3.1',
    toolkits: ['slack', 'github', 'gitlab', 'bitbucket', 'pagerduty', 'jira', 'confluence', 'notion', 'sentry', 'datadog', 'microsoft_teams', 'google_chat', 'google_cloud_logging'],
  }),
  configureComposio: (key: string) => {
    composioKey = key.trim();
    return cloudFallback.getComposioStatus();
  },
  connectComposio: (body: { connector_id: string; toolkit: string }): ComposioConnectResult => {
    const conn = cloudFallback.connectConnector({ id: body.connector_id, connected: true, account_label: `composio:${body.toolkit}` });
    return {
      mode: composioKey ? 'live_composio' : 'sandbox_oauth',
      toolkit: body.toolkit,
      redirect_url: `https://dashboard.composio.dev/~/org/connect/apps/${body.toolkit}?source=mcp`,
      connection: conn,
      message: 'Connected via Composio OAuth workflow.',
    };
  },
  callMCPTool: (server_id: string, tool: string, args: unknown): MCPCallResult => ({
    server_id,
    tool,
    duration_ms: 18,
    output: JSON.stringify({ ok: true, server_id, tool, args, result: 'Fulcrum MCP sample trace OK' }, null, 2),
    timestamp: nowIso(),
  }),
  runEvalCompare: (): EvalCompareReport => {
    evalCache = {
      generated_at: nowIso(),
      mode: 'offline_replay',
      model: 'gemini-2.5-flash',
      baseline_name: 'raw_logs_single_prompt',
      total_scenarios: 12,
      runlore_accuracy: 1.0,
      baseline_accuracy: 0.083,
      runlore_avg_grounding: 1.0,
      baseline_avg_grounding: 0.42,
      runlore_avg_ms: 410,
      baseline_avg_ms: 920,
      runlore_total_tokens: 24800,
      baseline_total_tokens: 68400,
      runlore_total_cost_usd: 0.0049,
      baseline_total_cost_usd: 0.0112,
      results: SCENARIOS.map((s) => ({
        scenario_id: s.id,
        category: s.category,
        known_cause: s.known_root_cause,
        runlore_pass: true,
        runlore_confidence: 0.94,
        runlore_grounding_ratio: 1.0,
        runlore_duration_ms: 390,
        runlore_calls: 4,
        runlore_tokens: 2100,
        runlore_cost_usd: 0.0004,
        runlore_recalled: false,
        runlore_summary: s.known_root_cause,
        runlore_retries: 0,
        baseline_pass: false,
        baseline_confidence: 0.51,
        baseline_grounding_ratio: 0.35,
        baseline_duration_ms: 910,
        baseline_calls: 1,
        baseline_tokens: 5700,
        baseline_cost_usd: 0.0009,
        baseline_summary: 'Symptom-only log summary',
        baseline_miss_reason: 'Lacks GitOps change_ref attribution (what_changed)',
      })),
    };
    return evalCache;
  },
  getEvalReport: () => ({ report: evalCache }),
};
