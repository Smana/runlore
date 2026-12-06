import { useCallback, useEffect, useState } from 'react';
import {
  AlertCircle,
  Bot,
  Calendar,
  Cpu,
  GitPullRequest,
  LayoutGrid,
  MessageSquare,
  Plus,
  RefreshCw,
  Search,
  Server,
  ShieldCheck,
  Sparkles,
} from 'lucide-react';
import { api } from './api';
import { CatalogAndAudit } from './components/CatalogAndAudit';
import { ConnectorsAndMCP } from './components/ConnectorsAndMCP';
import { DashboardPage } from './components/DashboardPage';
import { EvalDashboard } from './components/EvalDashboard';
import { FaultSuitePage } from './components/FaultSuitePage';
import { InvestigationTimeline } from './components/InvestigationTimeline';
import { LandingPage } from './components/LandingPage';
import { ModelsPage } from './components/ModelsPage';
import { OnboardingWizard } from './components/OnboardingWizard';
import { PoliciesPage } from './components/PoliciesPage';
import { PullRequestPanel } from './components/PullRequestPanel';
import { type MascotMood, RunLoreMascotIcon } from './components/RunLoreMascot';
import { SlackCardMirror } from './components/SlackCardMirror';
import type {
  CatalogEntryView,
  ComposioStatus,
  ConnectorView,
  DiagnosisReviewStatus,
  EvalCompareReport,
  IncidentRecord,
  MCPServerView,
  SystemState,
} from './types';

type Page =
  | 'landing'
  | 'dashboard'
  | 'investigations'
  | 'faults'
  | 'models'
  | 'mcp'
  | 'policies'
  | 'slack_prs'
  | 'eval';

export function App() {
  const [page, setPage] = useState<Page>('landing');
  const [state, setState] = useState<SystemState | null>(null);
  const [incidents, setIncidents] = useState<IncidentRecord[]>([]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [invSearch, setInvSearch] = useState('');
  const [focusConnectorId, setFocusConnectorId] = useState<string | null>(null);
  const [slackSubTab, setSlackSubTab] = useState<'slack' | 'pr' | 'catalog'>('slack');

  const [catalog, setCatalog] = useState<CatalogEntryView[]>([]);
  const [connectors, setConnectors] = useState<ConnectorView[]>([]);
  const [composio, setComposio] = useState<ComposioStatus | null>(null);
  const [mcpServers, setMcpServers] = useState<MCPServerView[]>([]);
  const [evalReport, setEvalReport] = useState<EvalCompareReport | null>(null);
  const [showWizard, setShowWizard] = useState(false);

  const [busy, setBusy] = useState(false);
  const [evalRunning, setEvalRunning] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  const refreshAll = useCallback(async () => {
    try {
      const [st, incs, cat, conn, comp, ev] = await Promise.all([
        api.getState(),
        api.listIncidents(),
        api.listCatalog(),
        api.getConnectors(),
        api.getComposioStatus(),
        api.getEvalReport(),
      ]);
      setState(st);
      setIncidents(incs.incidents ?? []);
      setCatalog(cat.entries ?? []);
      setConnectors(conn.connectors ?? []);
      setComposio(comp);
      setMcpServers(conn.mcp_servers ?? []);
      if (ev.report) setEvalReport(ev.report);
      setSelectedId((prev) => prev ?? incs.incidents?.[0]?.id ?? null);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to connect to Fulcrum backend');
    }
  }, []);

  useEffect(() => {
    refreshAll();
    const es = new EventSource('/api/events');
    const onEvent = () => {
      refreshAll();
    };
    es.addEventListener('incident_started', onEvent);
    es.addEventListener('tool_step', onEvent);
    es.addEventListener('incident_completed', onEvent);
    es.addEventListener('incident_failed', onEvent);
    es.addEventListener('diagnosis_reviewed', onEvent);
    es.addEventListener('action_updated', onEvent);
    es.addEventListener('slack_updated', onEvent);
    es.addEventListener('pr_merged', onEvent);
    es.addEventListener('pr_closed', onEvent);
    es.addEventListener('mcp_updated', onEvent);
    return () => es.close();
  }, [refreshAll]);

  const activeIncident = incidents.find((i) => i.id === selectedId) ?? incidents[0] ?? null;

  let sidebarMood: MascotMood = 'ready';
  if (activeIncident?.status === 'investigating') sidebarMood = 'investigating';
  else if (activeIncident?.status === 'failed') sidebarMood = 'alert';
  else if (activeIncident?.recalled) sidebarMood = 'recalled';

  const handleTrigger = async (body: {
    scenario_id?: string;
    alert_name?: string;
    namespace?: string;
    workload?: string;
    severity?: string;
    prompt?: string;
    inject_missing_logs?: boolean;
    simulate_429?: boolean;
  }) => {
    setBusy(true);
    setErrorMsg(null);
    try {
      const created = await api.triggerIncident(body);
      setSelectedId(created.id);
      setPage('investigations');
      await refreshAll();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to trigger incident');
    } finally {
      setBusy(false);
    }
  };

  const wrapAction = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setErrorMsg(null);
    try {
      await fn();
      await refreshAll();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Action failed');
    } finally {
      setBusy(false);
    }
  };

  const handleRunEval = async () => {
    setEvalRunning(true);
    setErrorMsg(null);
    try {
      const rep = await api.runEvalCompare();
      setEvalReport(rep);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Evaluation failed');
    } finally {
      setEvalRunning(false);
    }
  };

  const navItems: { id: Page; label: string; icon: typeof LayoutGrid; badge?: number }[] = [
    { id: 'dashboard', label: 'New Chat', icon: LayoutGrid },
    { id: 'investigations', label: 'Incidents', icon: Bot, badge: incidents.length || undefined },
    { id: 'policies', label: 'Actions & Policy', icon: ShieldCheck },
    { id: 'mcp', label: 'Connectors & MCP', icon: Server, badge: connectors.length || undefined },
    { id: 'faults', label: 'Fault Suite', icon: Calendar },
    { id: 'slack_prs', label: 'Slack & KB PRs', icon: GitPullRequest },
    { id: 'models', label: 'Models', icon: Cpu },
    { id: 'eval', label: 'Monitor & Eval', icon: Sparkles },
  ];

  const filteredIncidents = incidents.filter((inc) => {
    const q = invSearch.trim().toLowerCase();
    if (!q) return true;
    return (
      inc.title.toLowerCase().includes(q) ||
      inc.alert_name.toLowerCase().includes(q) ||
      inc.workload.toLowerCase().includes(q) ||
      inc.namespace.toLowerCase().includes(q)
    );
  });

  const wizardOverlay = showWizard ? (
    <OnboardingWizard
      connectors={connectors}
      composio={composio}
      busy={busy}
      onConfigureComposio={(key) => wrapAction(() => api.configureComposio(key))}
      onConnectConnector={(body) => wrapAction(() => api.connectConnector(body))}
      onConnectComposio={async (body) => {
        const res = await api.connectComposio(body);
        await refreshAll();
        return res;
      }}
      onFinish={() => {
        setShowWizard(false);
        setPage('dashboard');
      }}
      onClose={() => setShowWizard(false)}
    />
  ) : null;

  if (page === 'landing') {
    return (
      <>
        {wizardOverlay}
        <LandingPage
          state={state}
          incidents={incidents}
          connectors={connectors}
          mcpServers={mcpServers}
          evalReport={evalReport}
          busy={busy}
          onQuickConnect={(body) => wrapAction(() => api.connectConnector(body))}
          onOpenWizard={() => setShowWizard(true)}
          onEnterWorkbench={(target = 'dashboard', connId?: string) => {
            if (connId) setFocusConnectorId(connId);
            setPage(target);
          }}
        />
      </>
    );
  }

  return (
    <div className="flex min-h-screen bg-[#010102] text-[#f7f8f8]">
      {wizardOverlay}
      {/* Left Sidebar (Linear surface-1 + 1px hairline border) */}
      <aside className="sticky top-0 flex h-screen w-60 shrink-0 flex-col border-r border-[#23252a] bg-[#0f1011] px-3 py-5">
        <button
          onClick={() => setPage('landing')}
          title="Back to Fulcrum Overview"
          className="mb-6 flex items-center gap-3 rounded-lg px-2 py-1.5 text-left transition hover:bg-[#141516]"
        >
          <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-[#23252a] bg-[#010102]">
            <RunLoreMascotIcon mood={sidebarMood} size={20} />
          </div>
          <div>
            <div className="text-sm font-semibold tracking-[-0.02em] text-[#f7f8f8]">Fulcrum</div>
            <div className="text-[10px] font-medium text-[#8a8f98]">SRE Control Plane</div>
          </div>
        </button>

        <nav className="space-y-1">
          {navItems.map((item) => {
            const Icon = item.icon;
            const active = page === item.id;
            return (
              <button
                key={item.id}
                onClick={() => setPage(item.id)}
                className={`flex w-full items-center justify-between rounded-[8px] px-3 py-2 text-left text-xs font-medium transition ${
                  active
                    ? 'border border-[#34343a] bg-[#18191a] text-[#f7f8f8]'
                    : 'border border-transparent text-[#8a8f98] hover:bg-[#141516] hover:text-[#d0d6e0]'
                }`}
              >
                <span className="flex items-center gap-2.5">
                  <Icon className={`h-4 w-4 ${active ? 'text-[#5e6ad2]' : 'text-[#62666d]'}`} />
                  {item.label}
                </span>
                {item.badge !== undefined && (
                  <span className="rounded-[4px] border border-[#23252a] bg-[#141516] px-1.5 py-0.5 font-mono text-[10px] text-[#d0d6e0]">
                    {item.badge}
                  </span>
                )}
              </button>
            );
          })}
        </nav>

        {/* Aurora-inspired CHAT HISTORY sidebar section */}
        <div className="mt-5 flex min-h-0 flex-1 flex-col overflow-hidden border-t border-[#23252a] pt-3">
          <div className="px-2 text-[10px] font-medium uppercase tracking-[0.06em] text-[#62666d]">
            Chat History
          </div>
          <div className="mt-1.5 flex-1 space-y-0.5 overflow-y-auto pr-0.5">
            {incidents.length === 0 ? (
              <div className="px-2 py-2 text-[11px] text-[#62666d]">No recent RCA threads</div>
            ) : (
              incidents.slice(0, 8).map((inc) => {
                const isSel = page === 'investigations' && activeIncident?.id === inc.id;
                return (
                  <button
                    key={inc.id}
                    onClick={() => {
                      setSelectedId(inc.id);
                      setPage('investigations');
                    }}
                    className={`w-full truncate rounded-[6px] px-2.5 py-1.5 text-left text-[11px] transition ${
                      isSel
                        ? 'bg-[#18191a] text-[#f7f8f8]'
                        : 'text-[#8a8f98] hover:bg-[#141516] hover:text-[#d0d6e0]'
                    }`}
                  >
                    RCA: {inc.workload} · {inc.alert_name}
                  </button>
                );
              })
            )}
          </div>
        </div>

        <button
          onClick={() => setShowWizard(true)}
          className="mt-3 flex w-full items-center justify-between rounded-[8px] border border-[#27a644]/35 bg-[#27a644]/10 px-3 py-2 text-[11px] font-medium text-[#27a644] transition hover:bg-[#27a644]/20"
        >
          <span>✨ Guided Setup Wizard</span>
          <span className="font-mono text-[10px]">6 steps</span>
        </button>

        <button
          onClick={() => setPage('landing')}
          className="mt-2 flex w-full items-center justify-between rounded-[8px] border border-[#23252a] bg-[#010102] px-3 py-2 text-[11px] font-medium text-[#8a8f98] transition hover:border-[#34343a] hover:text-[#f7f8f8]"
        >
          <span>← Landing Overview</span>
          <span className="font-mono text-[10px] text-[#5e6ad2]">home</span>
        </button>

        <div className="mt-2.5 rounded-[8px] border border-[#23252a] bg-[#141516] p-3 text-[11px]">
          <div className="flex items-center justify-between">
            <span className="text-[#8a8f98]">Gemini Runtime</span>
            <span
              className={`h-2 w-2 rounded-full ${
                state?.gemini_configured ? 'bg-[#27a644]' : 'bg-[#5e6ad2]'
              }`}
            />
          </div>
          <div className="mt-1 font-mono text-[#f7f8f8]">
            {state?.gemini_configured ? state.gemini_model : 'offline_replay'}
          </div>
          <div className="mt-1 text-[10px] text-[#62666d]">
            KB entries: {state?.catalog_entries ?? 0} · Approve-gated
          </div>
        </div>
      </aside>

      {/* Main Content Area (Linear canvas #010102) */}
      <main className="min-w-0 flex-1 px-8 py-7">
        <div className="mx-auto max-w-[1280px] space-y-6">
          {errorMsg && (
            <div className="flex items-center justify-between gap-2 rounded-[12px] border border-rose-500/40 bg-rose-500/10 px-4 py-3 text-xs text-rose-200">
              <div className="flex items-center gap-2">
                <AlertCircle className="h-4 w-4 shrink-0" />
                <span>{errorMsg}</span>
              </div>
              <button onClick={() => setErrorMsg(null)} className="text-rose-300 hover:underline">
                Dismiss
              </button>
            </div>
          )}

          {page === 'dashboard' && (
            <DashboardPage
              state={state}
              incidents={incidents}
              mcpServers={mcpServers}
              connectorsCount={connectors.length}
              busy={busy}
              onRefresh={refreshAll}
              onStartChatRCA={(req) => handleTrigger(req)}
              onSelectIncident={(id) => {
                setSelectedId(id);
                setPage('investigations');
              }}
              onNavigate={(target) => setPage(target)}
            />
          )}

          {page === 'investigations' && (
            <div className="space-y-6">
              <div className="flex flex-wrap items-start justify-between gap-4">
                <div>
                  <div className="text-[11px] font-medium uppercase tracking-[0.06em] text-[#8a8f98]">
                    02 · Change-Aware ReAct
                  </div>
                  <h1 className="mt-1 text-[28px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
                    Agents &amp; Incidents
                  </h1>
                  <p className="mt-1 text-sm text-[#8a8f98]">
                    Change-aware ReAct investigations, grounded telemetry evidence, and human-approved remediation.
                  </p>
                </div>
                <div className="flex items-center gap-2.5">
                  <button
                    onClick={() => refreshAll()}
                    className="linear-btn-secondary inline-flex items-center gap-2 px-3.5 py-2 text-xs"
                  >
                    <RefreshCw className="h-3.5 w-3.5 text-[#8a8f98]" />
                    Refresh
                  </button>
                  <button
                    onClick={() => setPage('faults')}
                    className="linear-btn-primary inline-flex items-center gap-1.5 px-4 py-2 text-xs"
                  >
                    <Plus className="h-3.5 w-3.5" />
                    New Investigation
                  </button>
                </div>
              </div>

              {/* Overview flow (Linear surface-1 + surface-2 blocks) */}
              <div className="linear-panel p-6">
                <div className="text-sm font-medium text-[#f7f8f8]">Overview</div>
                <p className="mt-1.5 text-xs text-[#8a8f98]">
                  Each incident pairs GitOps change detection (<code className="text-[#828fff]">what_changed</code>) with
                  observability signals, an adversarial verify pass, and human-gated Slack/PR learning.
                </p>
                <div className="mt-4 grid items-center gap-3 md:grid-cols-5">
                  <div className="space-y-2 md:col-span-1">
                    <div className="linear-inset p-3">
                      <div className="text-xs font-medium text-[#f7f8f8]">Alert / Fault</div>
                      <div className="mt-0.5 text-[11px] text-[#62666d]">Coalesced trigger event</div>
                    </div>
                    <div className="linear-inset p-3">
                      <div className="text-xs font-medium text-[#f7f8f8]">KB Catalog</div>
                      <div className="mt-0.5 text-[11px] text-[#62666d]">Instant recall check</div>
                    </div>
                  </div>
                  <div className="text-center text-[#5e6ad2]">→</div>
                  <div className="linear-inset p-4 md:col-span-1">
                    <div className="text-xs font-medium text-[#f7f8f8]">ReAct + Verify Agent</div>
                    <div className="mt-1 text-[11px] text-[#8a8f98]">
                      Gemini tool loop + grounded citation verifier
                    </div>
                  </div>
                  <div className="text-center text-[#5e6ad2]">→</div>
                  <div className="linear-inset p-4 md:col-span-1">
                    <div className="text-xs font-medium text-[#f7f8f8]">Human-Gated Output</div>
                    <div className="mt-1 text-[11px] text-[#8a8f98]">
                      Slack card, KB PR &amp; approve-only actions
                    </div>
                  </div>
                </div>
              </div>

              {/* Search + Incidents Table */}
              <div className="space-y-3">
                <div className="relative w-72">
                  <Search className="pointer-events-none absolute left-3 top-2.5 h-3.5 w-3.5 text-[#62666d]" />
                  <input
                    value={invSearch}
                    onChange={(e) => setInvSearch(e.target.value)}
                    placeholder="Search investigations..."
                    className="w-full rounded-[8px] border border-[#23252a] bg-[#0f1011] py-2 pl-9 pr-3 text-xs text-[#f7f8f8] placeholder:text-[#62666d] focus:border-[#5e69d1] focus:outline-none"
                  />
                </div>

                <div className="linear-panel overflow-hidden">
                  <table className="w-full text-left text-xs">
                    <thead className="border-b border-[#23252a] text-[11px] font-medium text-[#8a8f98]">
                      <tr>
                        <th className="px-5 py-3">Incident</th>
                        <th className="px-5 py-3">Namespace / Workload</th>
                        <th className="px-5 py-3">Confidence</th>
                        <th className="px-5 py-3">Status</th>
                        <th className="px-5 py-3">Review</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-[#23252a]">
                      {filteredIncidents.length === 0 ? (
                        <tr>
                          <td colSpan={5} className="px-5 py-10 text-center">
                            <div className="flex flex-col items-center gap-3">
                              <RunLoreMascotIcon mood="ready" size={32} />
                              <div className="text-xs text-[#8a8f98]">
                                No investigations yet. Click <strong className="text-[#f7f8f8]">New Investigation</strong>{' '}
                                to trigger a fault scenario.
                              </div>
                            </div>
                          </td>
                        </tr>
                      ) : (
                        filteredIncidents.map((inc) => {
                          const selected = activeIncident?.id === inc.id;
                          return (
                            <tr
                              key={inc.id}
                              onClick={() => setSelectedId(inc.id)}
                              className={`cursor-pointer transition ${
                                selected ? 'bg-[#18191a]' : 'hover:bg-[#141516]'
                              }`}
                            >
                              <td className="px-5 py-3.5">
                                <span className="font-medium text-[#828fff]">{inc.alert_name}</span>
                                <div className="mt-0.5 max-w-md truncate text-[11px] text-[#8a8f98]">{inc.title}</div>
                              </td>
                              <td className="px-5 py-3.5 font-mono text-[#d0d6e0]">
                                {inc.namespace}/{inc.workload}
                              </td>
                              <td className="px-5 py-3.5 font-mono text-[#f7f8f8]">
                                {Math.round(inc.confidence * 100)}%
                              </td>
                              <td className="px-5 py-3.5">
                                <span
                                  className={`rounded-full px-2.5 py-0.5 text-[11px] font-medium ${
                                    inc.recalled
                                      ? 'bg-[#5e6ad2]/20 text-[#828fff]'
                                      : inc.status === 'completed'
                                        ? 'bg-[#27a644]/15 text-[#27a644]'
                                        : 'bg-[#18191a] text-[#d0d6e0]'
                                  }`}
                                >
                                  {inc.recalled ? 'Instant Recall' : inc.status === 'completed' ? 'Ready' : inc.status}
                                </span>
                              </td>
                              <td className="px-5 py-3.5 text-[#8a8f98]">{inc.diagnosis_review.status}</td>
                            </tr>
                          );
                        })
                      )}
                    </tbody>
                  </table>
                </div>
              </div>

              {activeIncident && (
                <InvestigationTimeline
                  incident={activeIncident}
                  busy={busy}
                  onReviewDiagnosis={(status: DiagnosisReviewStatus, correctedCause?: string, notes?: string) =>
                    wrapAction(() =>
                      api.reviewDiagnosis(activeIncident.id, {
                        status,
                        corrected_cause: correctedCause,
                        notes,
                      }),
                    )
                  }
                  onDryRunAction={(actionId) => wrapAction(() => api.dryRunAction(actionId))}
                  onApproveAction={(actionId) => wrapAction(() => api.approveAction(actionId))}
                  onRejectAction={(actionId, reason) => wrapAction(() => api.rejectAction(actionId, reason))}
                />
              )}
            </div>
          )}

          {page === 'faults' && (
            <FaultSuitePage
              scenarios={state?.scenarios ?? []}
              onTriggerScenario={handleTrigger}
              onRefresh={refreshAll}
              busy={busy}
            />
          )}

          {page === 'models' && <ModelsPage state={state} />}

          {page === 'mcp' && (
            <ConnectorsAndMCP
              connectors={connectors}
              mcpServers={mcpServers}
              composio={composio}
              focusConnectorId={focusConnectorId}
              onClearFocus={() => setFocusConnectorId(null)}
              onOpenWizard={() => setShowWizard(true)}
              onConfigureComposio={(key) => wrapAction(() => api.configureComposio(key))}
              onConnectComposio={async (body) => {
                const res = await api.connectComposio(body);
                await refreshAll();
                return res;
              }}
              busy={busy}
              onRefresh={refreshAll}
              onConnectConnector={(body) => wrapAction(() => api.connectConnector(body))}
              onConnectMCP={(body) => wrapAction(() => api.connectMCP(body))}
              onDisconnectMCP={(id) => wrapAction(() => api.disconnectMCP(id))}
              onToggleMCPTool={(serverId, tool, enabled) =>
                wrapAction(() => api.toggleMCPTool(serverId, tool, enabled))
              }
              onCallMCPTool={(serverId, tool, args) => api.callMCPTool(serverId, tool, args)}
            />
          )}

          {page === 'policies' && <PoliciesPage state={state} onRefresh={refreshAll} />}

          {page === 'slack_prs' && (
            <div className="space-y-6">
              <div>
                <div className="text-[11px] font-medium uppercase tracking-[0.06em] text-[#8a8f98]">
                  07 · Human Learning Loop
                </div>
                <h1 className="mt-1 text-[28px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
                  Slack &amp; Knowledge Base PRs
                </h1>
                <p className="mt-1 text-sm text-[#8a8f98]">
                  Interactive Slack Block Kit cards, <code className="text-[#828fff]">@fulcrum</code> thread-to-PR notes,
                  and OKF PR merging for Instant Recall.
                </p>
              </div>

              <div className="flex items-center gap-6 border-b border-[#23252a] text-xs font-medium">
                <button
                  onClick={() => setSlackSubTab('slack')}
                  className={`flex items-center gap-1.5 border-b-2 pb-2.5 transition ${
                    slackSubTab === 'slack'
                      ? 'border-[#5e6ad2] text-[#f7f8f8]'
                      : 'border-transparent text-[#8a8f98] hover:text-[#d0d6e0]'
                  }`}
                >
                  <MessageSquare className="h-3.5 w-3.5" />
                  Slack Card &amp; Thread
                </button>
                <button
                  onClick={() => setSlackSubTab('pr')}
                  className={`flex items-center gap-1.5 border-b-2 pb-2.5 transition ${
                    slackSubTab === 'pr'
                      ? 'border-[#5e6ad2] text-[#f7f8f8]'
                      : 'border-transparent text-[#8a8f98] hover:text-[#d0d6e0]'
                  }`}
                >
                  <GitPullRequest className="h-3.5 w-3.5" />
                  KB Pull Request
                </button>
                <button
                  onClick={() => setSlackSubTab('catalog')}
                  className={`border-b-2 pb-2.5 transition ${
                    slackSubTab === 'catalog'
                      ? 'border-[#5e6ad2] text-[#f7f8f8]'
                      : 'border-transparent text-[#8a8f98] hover:text-[#d0d6e0]'
                  }`}
                >
                  Indexed KB &amp; Audit ({catalog.length})
                </button>
              </div>

              {slackSubTab === 'catalog' ? (
                <CatalogAndAudit entries={catalog} auditLog={state?.audit_log ?? []} />
              ) : !activeIncident ? (
                <div className="linear-panel flex flex-col items-center gap-3 p-10 text-center text-sm text-[#8a8f98]">
                  <RunLoreMascotIcon mood="ready" size={34} />
                  <div>
                    Trigger an investigation in <strong className="text-[#f7f8f8]">Schedules / Faults</strong> to
                    generate a Slack card and OKF PR.
                  </div>
                </div>
              ) : slackSubTab === 'slack' ? (
                <SlackCardMirror
                  incident={activeIncident}
                  busy={busy}
                  onSlackAction={(req) => wrapAction(() => api.slackInteract(req))}
                />
              ) : (
                <PullRequestPanel
                  incident={activeIncident}
                  busy={busy}
                  onMergePR={(num) => wrapAction(() => api.mergePR(num))}
                  onClosePR={(num) => wrapAction(() => api.closePR(num))}
                />
              )}
            </div>
          )}

          {page === 'eval' && (
            <EvalDashboard report={evalReport} onRunCompare={handleRunEval} running={evalRunning} />
          )}
        </div>
      </main>
    </div>
  );
}

export default App;
