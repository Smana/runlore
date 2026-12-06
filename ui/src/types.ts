export type DiagnosisReviewStatus = 'pending' | 'confirmed' | 'corrected' | 'rejected';

export interface ToolEvent {
  step: number;
  tool: string;
  args: string;
  output: string;
  duration_ms: number;
  truncated?: boolean;
  error?: string;
  timestamp: string;
}

export interface EvidenceGrounding {
  traced: number;
  total: number;
  ungrounded_indices?: number[];
}

export interface ProvenanceLink {
  label: string;
  url: string;
  kind?: string;
}

export interface HypothesisView {
  summary: string;
  confidence: number;
  change_ref?: string;
  change_url?: string;
  provenance?: ProvenanceLink[];
  evidence: string[];
  grounding?: EvidenceGrounding;
  suggested_action?: string;
  reversible: boolean;
}

export interface ActionView {
  id: string;
  op: string;
  description: string;
  target: string;
  reversible: boolean;
  blast_radius: number;
  status: 'pending' | 'approved' | 'rejected' | 'executed' | 'blocked';
  dry_run_preview?: string;
  result_url?: string;
  reviewed_by?: string;
  reviewed_at?: string;
  decision_reason?: string;
}

export interface UsageTotals {
  model_calls: number;
  input_tokens: number;
  output_tokens: number;
  cached_input_tokens: number;
  cost_usd: number;
  priced: boolean;
}

export interface SlackThreadReply {
  id: string;
  author: string;
  text: string;
  role: 'engineer' | 'runlore';
  timestamp: string;
  captured_to_pr?: boolean;
}

export interface SlackCardState {
  channel: string;
  message_ts: string;
  delivered_live: boolean;
  payload: {
    text: string;
    blocks: Record<string, unknown>[];
  };
  feedback_vote?: 'up' | 'down';
  feedback_by?: string;
  silenced_until?: string;
  silenced_by?: string;
  thread_replies: SlackThreadReply[];
}

export interface PullRequestView {
  id: string;
  number: number;
  title: string;
  url: string;
  entry_path: string;
  state: 'open' | 'merged' | 'closed';
  live_forge: boolean;
  labels: string[];
  threatcheck_passed: boolean;
  threatcheck_findings?: string[];
  validation_warnings?: string[];
  markdown_body: string;
  comments: { author: string; body: string; timestamp: string }[];
  created_at: string;
  merged_at?: string;
}

export interface DiagnosisReview {
  status: DiagnosisReviewStatus;
  reviewer?: string;
  corrected_cause?: string;
  notes?: string;
  updated_at?: string;
}

export interface IncidentRecord {
  id: string;
  scenario_id?: string;
  fault_category?: string;
  title: string;
  alert_name: string;
  severity: string;
  environment: string;
  namespace: string;
  workload: string;
  trigger_key: string;
  coalesced_workloads?: string[];
  status: 'investigating' | 'completed' | 'failed';
  mode: 'live_gemini' | 'offline_replay' | 'simulated_429';
  model: string;
  started_at: string;
  completed_at?: string;
  duration_ms: number;
  recalled: boolean;
  recalled_entry?: string;
  recall_decision?: {
    fired: boolean;
    entry?: string;
    short_circuited: boolean;
    verify_unavailable?: boolean;
  };
  verified: boolean;
  pre_verify_confidence: number;
  confidence: number;
  verdict: string;
  root_causes: HypothesisView[];
  ruled_out: string[];
  data_gaps: string[];
  unresolved: string[];
  grounding?: EvidenceGrounding;
  usage: UsageTotals;
  retries: number;
  api_error?: string;
  steps: ToolEvent[];
  actions: ActionView[];
  slack_card?: SlackCardState;
  pull_request?: PullRequestView;
  diagnosis_review: DiagnosisReview;
}

export interface ScenarioSpec {
  id: string;
  name: string;
  category: 'gitops-change' | 'network-policy' | 'resource-saturation' | 'dependency-outage' | 'resilience';
  severity: string;
  environment: string;
  namespace: string;
  workload: string;
  alert_name: string;
  prompt: string;
  fault_injection_cmd: string;
  known_root_cause: string;
  expected_change_ref?: string;
  has_missing_data?: boolean;
  simulates_429?: boolean;
  coalesced_alerts?: string[];
}

export interface AuditEntry {
  seq: number;
  timestamp: string;
  actor: string;
  op: string;
  target: string;
  decision: string;
  reason?: string;
  hash: string;
}

export interface EvalScenarioResult {
  scenario_id: string;
  category: string;
  known_cause: string;
  runlore_pass: boolean;
  runlore_confidence: number;
  runlore_grounding_ratio: number;
  runlore_duration_ms: number;
  runlore_calls: number;
  runlore_tokens: number;
  runlore_cost_usd: number;
  runlore_recalled: boolean;
  runlore_summary: string;
  runlore_retries: number;
  baseline_pass: boolean;
  baseline_confidence: number;
  baseline_grounding_ratio: number;
  baseline_duration_ms: number;
  baseline_calls: number;
  baseline_tokens: number;
  baseline_cost_usd: number;
  baseline_summary: string;
  baseline_miss_reason?: string;
}

export interface EvalCompareReport {
  generated_at: string;
  mode: string;
  model: string;
  baseline_name: string;
  total_scenarios: number;
  runlore_accuracy: number;
  baseline_accuracy: number;
  runlore_avg_grounding: number;
  baseline_avg_grounding: number;
  runlore_avg_ms: number;
  baseline_avg_ms: number;
  runlore_total_tokens: number;
  baseline_total_tokens: number;
  runlore_total_cost_usd: number;
  baseline_total_cost_usd: number;
  results: EvalScenarioResult[];
}

export interface CatalogEntryView {
  path: string;
  title: string;
  type: string;
  resource: string;
  description: string;
  recalls: number;
  resolved: number;
  trust_factor: number;
  body: string;
}

export interface MCPToolView {
  name: string;
  full_name: string;
  description: string;
  input_schema: Record<string, unknown>;
  enabled: boolean;
  sample_args: string;
}

export interface MCPServerView {
  id: string;
  name: string;
  transport: 'builtin' | 'streamable-http';
  url: string;
  status: 'connected' | 'error';
  last_error?: string;
  connected_at: string;
  tools: MCPToolView[];
}

export interface ConnectorView {
  id: string;
  name: string;
  category: string;
  status: 'connected' | 'simulated' | 'ready';
  detail: string;
  config_hint: string;
  endpoint?: string;
  icon_path?: string;
  account_label?: string;
  connected_at?: string;
  composio_slug?: string;
}

export interface ComposioStatus {
  configured: boolean;
  mode: 'live_composio' | 'sandbox_oauth';
  base_url: string;
  toolkits: string[];
}

export interface ComposioConnectResult {
  mode: string;
  toolkit: string;
  redirect_url?: string;
  connection: ConnectorView;
  message: string;
}

export interface MCPCallResult {
  server_id: string;
  tool: string;
  duration_ms: number;
  output: string;
  error?: string;
  timestamp: string;
}

export interface SystemState {
  mode: 'live_gemini' | 'offline_replay';
  gemini_configured: boolean;
  gemini_model: string;
  slack_live: boolean;
  forge_live: boolean;
  actions_mode: string;
  catalog_entries: number;
  rate_limit_retries_total: number;
  scenarios: ScenarioSpec[];
  audit_log: AuditEntry[];
}
