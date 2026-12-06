import { cloudFallback } from './cloudFallback';
import type {
  ActionView,
  CatalogEntryView,
  ComposioConnectResult,
  ComposioStatus,
  ConnectorView,
  DiagnosisReviewStatus,
  EvalCompareReport,
  IncidentRecord,
  MCPCallResult,
  MCPServerView,
  SystemState,
} from './types';

const API_BASE = ((import.meta as unknown as { env?: Record<string, string> }).env?.VITE_API_BASE || '').replace(/\/$/, '');

async function request<T>(url: string, init?: RequestInit, fallback?: () => T): Promise<T> {
  try {
    const res = await fetch(`${API_BASE}${url}`, {
      headers: { 'Content-Type': 'application/json', ...(init?.headers ?? {}) },
      ...init,
    });
    const contentType = res.headers.get('content-type') || '';
    const isJSON = contentType.includes('application/json');
    if (res.ok && isJSON) {
      return (await res.json()) as T;
    }
    if (fallback && (res.status === 404 || !isJSON)) {
      return fallback();
    }
    const data = isJSON ? await res.json().catch(() => ({})) : {};
    throw new Error((data as { error?: string }).error ?? `Request failed: ${res.status}`);
  } catch (err) {
    if (fallback && err instanceof TypeError) {
      return fallback();
    }
    throw err;
  }
}

export const api = {
  getState: () => request<SystemState>('/api/state', undefined, cloudFallback.getState),
  listIncidents: () =>
    request<{ incidents: IncidentRecord[] }>('/api/incidents', undefined, cloudFallback.listIncidents),
  getIncident: (id: string) => request<IncidentRecord>(`/api/incidents/${id}`),
  triggerIncident: (body: {
    scenario_id?: string;
    alert_name?: string;
    namespace?: string;
    workload?: string;
    severity?: string;
    prompt?: string;
    inject_missing_logs?: boolean;
    simulate_429?: boolean;
    force_offline?: boolean;
  }) =>
    request<IncidentRecord>(
      '/api/incidents/trigger',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
      () => cloudFallback.triggerIncident(body),
    ),
  reviewDiagnosis: (
    id: string,
    body: { status: DiagnosisReviewStatus; reviewer?: string; corrected_cause?: string; notes?: string },
  ) =>
    request<IncidentRecord>(
      `/api/incidents/${id}/diagnosis`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
      () => cloudFallback.reviewDiagnosis(id, body),
    ),
  dryRunAction: (actionId: string, actor = 'oncall-sre') =>
    request<ActionView>(
      `/api/actions/${actionId}/dry-run`,
      {
        method: 'POST',
        body: JSON.stringify({ actor }),
      },
      () => cloudFallback.dryRunAction(actionId),
    ),
  approveAction: (actionId: string, actor = 'oncall-sre') =>
    request<IncidentRecord>(
      `/api/actions/${actionId}/approve`,
      {
        method: 'POST',
        body: JSON.stringify({ actor }),
      },
      () => cloudFallback.approveAction(actionId),
    ),
  rejectAction: (actionId: string, reason: string, actor = 'oncall-sre') =>
    request<IncidentRecord>(
      `/api/actions/${actionId}/reject`,
      {
        method: 'POST',
        body: JSON.stringify({ actor, reason }),
      },
      () => cloudFallback.rejectAction(actionId, reason),
    ),
  slackInteract: (body: {
    incident_id: string;
    action: 'approve' | 'reject' | 'feedback_up' | 'feedback_down' | 'silence' | 'thread_reply';
    action_id?: string;
    user?: string;
    window?: string;
    text?: string;
  }) =>
    request<IncidentRecord>(
      '/api/slack/interact',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
      () => cloudFallback.slackInteract(body),
    ),
  mergePR: (prNumber: number, reviewer = 'oncall-sre') =>
    request<IncidentRecord>(
      `/api/prs/${prNumber}/merge`,
      {
        method: 'POST',
        body: JSON.stringify({ reviewer }),
      },
      () => cloudFallback.mergePR(prNumber),
    ),
  closePR: (prNumber: number, reviewer = 'oncall-sre') =>
    request<IncidentRecord>(
      `/api/prs/${prNumber}/close`,
      {
        method: 'POST',
        body: JSON.stringify({ reviewer }),
      },
      () => cloudFallback.closePR(prNumber),
    ),
  listCatalog: () => request<{ entries: CatalogEntryView[] }>('/api/catalog', undefined, cloudFallback.listCatalog),
  getConnectors: () =>
    request<{ connectors: ConnectorView[]; mcp_servers: MCPServerView[] }>(
      '/api/connectors',
      undefined,
      cloudFallback.getConnectors,
    ),
  connectConnector: (body: { id: string; connected: boolean; endpoint?: string; account_label?: string }) =>
    request<ConnectorView>(
      '/api/connectors/connect',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
      () => cloudFallback.connectConnector(body),
    ),
  getComposioStatus: () => request<ComposioStatus>('/api/composio/status', undefined, cloudFallback.getComposioStatus),
  configureComposio: (api_key: string) =>
    request<ComposioStatus>(
      '/api/composio/configure',
      {
        method: 'POST',
        body: JSON.stringify({ api_key }),
      },
      () => cloudFallback.configureComposio(api_key),
    ),
  connectComposio: (body: { connector_id: string; toolkit: string; endpoint?: string }) =>
    request<ComposioConnectResult>(
      '/api/composio/connect',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
      () => cloudFallback.connectComposio(body),
    ),
  connectMCP: (body: { name: string; url: string; bearer_token?: string; token_env?: string }) =>
    request<MCPServerView>('/api/mcp/connect', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  disconnectMCP: (server_id: string) =>
    request<{ ok: boolean }>('/api/mcp/disconnect', {
      method: 'POST',
      body: JSON.stringify({ server_id }),
    }),
  toggleMCPTool: (server_id: string, tool: string, enabled: boolean) =>
    request<MCPServerView>('/api/mcp/toggle', {
      method: 'POST',
      body: JSON.stringify({ server_id, tool, enabled }),
    }),
  callMCPTool: (server_id: string, tool: string, args: unknown) =>
    request<MCPCallResult>(
      '/api/mcp/call',
      {
        method: 'POST',
        body: JSON.stringify({ server_id, tool, args }),
      },
      () => cloudFallback.callMCPTool(server_id, tool, args),
    ),
  runEvalCompare: () =>
    request<EvalCompareReport>('/api/eval/compare', { method: 'POST', body: '{}' }, cloudFallback.runEvalCompare),
  getEvalReport: () =>
    request<{ report: EvalCompareReport | null }>('/api/eval/report', undefined, cloudFallback.getEvalReport),
};
