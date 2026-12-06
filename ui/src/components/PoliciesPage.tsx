import { useState } from 'react';
import { CheckCircle2, Play, RefreshCw, Search, ShieldCheck } from 'lucide-react';
import type { AuditEntry, SystemState } from '../types';

interface Props {
  state: SystemState | null;
  onRefresh: () => Promise<void>;
}

export function PoliciesPage({ state, onRefresh }: Props) {
  const [query, setQuery] = useState('');
  const [activeSubTab, setActiveSubTab] = useState<'actions' | 'policies' | 'audit'>('actions');
  const [actionsState, setActionsState] = useState([
    {
      id: 'alert-gap-audit',
      name: 'Alert Gap Audit',
      badge: 'System',
      trigger: 'Scheduled',
      safety: 'Approve-Gated',
      desc: 'Audits Kubernetes deployments & monitoring rules for missing p99/saturation coverage and drafts OKF PRs.',
      enabled: true,
      runs: 6,
      lastRun: '2d ago',
    },
    {
      id: 'draft-postmortem',
      name: 'Draft OKF Postmortem PR',
      badge: 'System',
      trigger: 'On Incident',
      safety: 'threatcheck screened',
      desc: 'Automatically synthesizes verified telemetry evidence and @fulcrum Slack notes into an OKF catalog PR.',
      enabled: true,
      runs: 23,
      lastRun: 'On resolve',
    },
  ]);

  const policies = [
    {
      name: 'approve-mode-gate',
      namespace: 'boutique, apps, demo, tooling',
      scope: 'revert_pr, suspend, resume, reconcile',
      auth: 'Explicit human click + ApprovalID',
      usedBy: '4 actions',
    },
    {
      name: 'protected-namespaces',
      namespace: 'kube-system, flux-system',
      scope: 'Hard-denied cluster mutation targets',
      auth: 'Server-enforced fail-closed',
      usedBy: 'All investigations',
    },
    {
      name: 'egress-secret-redaction',
      namespace: 'global',
      scope: 'Gemini API, Slack, GitHub PRs',
      auth: 'internal/redact.Secrets',
      usedBy: 'All tools & payloads',
    },
    {
      name: 'threatcheck-kb-merge-gate',
      namespace: 'runlore-kb/catalog',
      scope: 'OKF PRs before merge / recall',
      auth: 'Deterministic injection screen',
      usedBy: 'All drafted PRs',
    },
  ].filter(
    (p) =>
      !query.trim() ||
      p.name.toLowerCase().includes(query.toLowerCase()) ||
      p.scope.toLowerCase().includes(query.toLowerCase()),
  );

  const auditLog: AuditEntry[] = (state?.audit_log ?? []).filter(
    (a) =>
      !query.trim() ||
      a.op.toLowerCase().includes(query.toLowerCase()) ||
      a.target.toLowerCase().includes(query.toLowerCase()) ||
      a.actor.toLowerCase().includes(query.toLowerCase()),
  );

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-[0.06em] text-[#8a8f98]">
            06 · Fail-Closed Safety
          </div>
          <h1 className="mt-1 text-[28px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
            Actions &amp; Policies
          </h1>
          <p className="mt-1 text-sm text-[#8a8f98]">
            Background agent tasks and fail-closed safety guardrails governing cluster mutations.
          </p>
        </div>
        <button
          onClick={() => onRefresh()}
          className="linear-btn-secondary inline-flex items-center gap-2 px-3.5 py-2 text-xs"
        >
          <RefreshCw className="h-3.5 w-3.5 text-[#8a8f98]" />
          Refresh
        </button>
      </div>

      {/* Overview Box */}
      <div className="linear-panel p-6">
        <div className="text-sm font-medium text-[#f7f8f8]">Overview</div>
        <p className="mt-2 text-xs leading-relaxed text-[#8a8f98]">
          A policy bounds which namespaces, blast radius, and reversible operations an agent may propose. The gateway
          holds API keys server-side; the model never sees credentials and never executes mutations unattended.
        </p>

        <div className="mt-4 grid items-center gap-3 md:grid-cols-5">
          <div className="space-y-2 md:col-span-1">
            <div className="linear-inset p-3">
              <div className="text-xs font-medium text-[#f7f8f8]">Fulcrum Agent</div>
              <div className="mt-0.5 text-[11px] text-[#62666d]">Proposes reversible action</div>
            </div>
            <div className="linear-inset p-3">
              <div className="text-xs font-medium text-[#f7f8f8]">OKF Curator</div>
              <div className="mt-0.5 text-[11px] text-[#62666d]">Drafts KB entry PR</div>
            </div>
          </div>

          <div className="text-center text-[#5e6ad2]">→</div>

          <div className="linear-inset p-4 md:col-span-1">
            <div className="text-xs font-medium text-[#f7f8f8]">Approval &amp; Safety Policy</div>
            <div className="mt-1 text-[11px] text-[#8a8f98]">
              Mode: <code className="text-[#828fff]">{state?.actions_mode ?? 'approve'}</code>
            </div>
          </div>

          <div className="text-center text-[#5e6ad2]">→</div>

          <div className="linear-inset p-4 md:col-span-1">
            <div className="text-xs font-medium text-[#f7f8f8]">Approved Execution</div>
            <div className="mt-1 text-[11px] text-[#8a8f98]">
              Dry-run preview, explicit human click, SHA-256 audit log
            </div>
          </div>
        </div>
      </div>

      {/* Sub-tabs */}
      <div className="flex items-center gap-6 border-b border-[#23252a] text-xs font-medium">
        <button
          onClick={() => setActiveSubTab('actions')}
          className={`border-b-2 pb-2.5 transition ${
            activeSubTab === 'actions'
              ? 'border-[#5e6ad2] text-[#f7f8f8]'
              : 'border-transparent text-[#8a8f98] hover:text-[#d0d6e0]'
          }`}
        >
          Background Actions ({actionsState.length})
        </button>
        <button
          onClick={() => setActiveSubTab('policies')}
          className={`border-b-2 pb-2.5 transition ${
            activeSubTab === 'policies'
              ? 'border-[#5e6ad2] text-[#f7f8f8]'
              : 'border-transparent text-[#8a8f98] hover:text-[#d0d6e0]'
          }`}
        >
          Guardrail Policies
        </button>
        <button
          onClick={() => setActiveSubTab('audit')}
          className={`border-b-2 pb-2.5 transition ${
            activeSubTab === 'audit'
              ? 'border-[#5e6ad2] text-[#f7f8f8]'
              : 'border-transparent text-[#8a8f98] hover:text-[#d0d6e0]'
          }`}
        >
          Audit Log ({auditLog.length})
        </button>
      </div>

      {activeSubTab === 'actions' ? (
        <div className="space-y-4">
          <div className="grid gap-4 sm:grid-cols-3">
            <div className="linear-panel p-4">
              <div className="text-[11px] font-medium uppercase tracking-[0.05em] text-[#8a8f98]">Total Actions</div>
              <div className="mt-2 text-2xl font-semibold text-[#f7f8f8]">{actionsState.length}</div>
            </div>
            <div className="linear-panel p-4">
              <div className="text-[11px] font-medium uppercase tracking-[0.05em] text-[#27a644]">Active</div>
              <div className="mt-2 text-2xl font-semibold text-[#f7f8f8]">
                {actionsState.filter((a) => a.enabled).length}
              </div>
              <div className="mt-0.5 text-[11px] text-[#62666d]">Enabled and triggering</div>
            </div>
            <div className="linear-panel p-4">
              <div className="text-[11px] font-medium uppercase tracking-[0.05em] text-[#8a8f98]">Total Runs</div>
              <div className="mt-2 text-2xl font-semibold text-[#f7f8f8]">
                {actionsState.reduce((acc, a) => acc + a.runs, 0)}
              </div>
            </div>
          </div>

          <div className="space-y-3">
            {actionsState.map((act) => (
              <div
                key={act.id}
                className="linear-panel flex flex-wrap items-center justify-between gap-4 p-5"
              >
                <div className="max-w-2xl">
                  <div className="flex items-center gap-2">
                    <span className="text-sm font-semibold text-[#f7f8f8]">{act.name}</span>
                    <span className="rounded bg-[#5e6ad2]/20 px-1.5 py-0.5 text-[10px] font-medium text-[#828fff]">
                      {act.badge}
                    </span>
                  </div>
                  <p className="mt-1 text-xs text-[#8a8f98]">{act.desc}</p>
                  <div className="mt-2.5 flex flex-wrap items-center gap-2 text-[11px]">
                    <span className="rounded bg-[#5e6ad2]/15 px-2 py-0.5 text-[#828fff]">{act.trigger}</span>
                    <span className="rounded bg-amber-500/15 px-2 py-0.5 text-amber-300">{act.safety}</span>
                    <span className="inline-flex items-center gap-1 text-[#27a644]">
                      <CheckCircle2 className="h-3.5 w-3.5" /> {act.lastRun} · {act.runs} runs
                    </span>
                  </div>
                </div>
                <div className="flex items-center gap-2">
                  <button
                    onClick={() =>
                      setActionsState((prev) =>
                        prev.map((x) => (x.id === act.id ? { ...x, enabled: !x.enabled } : x)),
                      )
                    }
                    className="linear-btn-secondary px-3 py-1.5 text-xs"
                  >
                    {act.enabled ? 'Enabled' : 'Paused'}
                  </button>
                  <button
                    onClick={() =>
                      setActionsState((prev) =>
                        prev.map((x) => (x.id === act.id ? { ...x, runs: x.runs + 1, lastRun: 'Just now' } : x)),
                      )
                    }
                    className="linear-btn-primary inline-flex items-center gap-1.5 px-3 py-1.5 text-xs"
                  >
                    <Play className="h-3 w-3" />
                    Run Audit
                  </button>
                </div>
              </div>
            ))}
          </div>
        </div>
      ) : (
        <>
          {/* Search */}
          <div className="relative w-72">
            <Search className="pointer-events-none absolute left-3 top-2.5 h-3.5 w-3.5 text-[#62666d]" />
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Search policies or audit events..."
              className="w-full rounded-[8px] border border-[#23252a] bg-[#0f1011] py-2 pl-9 pr-3 text-xs text-[#f7f8f8] placeholder:text-[#62666d] focus:border-[#5e69d1] focus:outline-none"
            />
          </div>

          {activeSubTab === 'policies' ? (
        <div className="linear-panel overflow-hidden">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-[#23252a] text-[11px] font-medium text-[#8a8f98]">
              <tr>
                <th className="px-5 py-3.5">Name</th>
                <th className="px-5 py-3.5">Namespaces</th>
                <th className="px-5 py-3.5">Scope</th>
                <th className="px-5 py-3.5">Enforcement</th>
                <th className="px-5 py-3.5">Used by</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-[#23252a]">
              {policies.map((p) => (
                <tr key={p.name} className="hover:bg-[#141516]">
                  <td className="px-5 py-4 font-medium text-[#828fff]">{p.name}</td>
                  <td className="px-5 py-4 font-mono text-[#d0d6e0]">{p.namespace}</td>
                  <td className="px-5 py-4 text-[#d0d6e0]">{p.scope}</td>
                  <td className="px-5 py-4 text-[#27a644]">{p.auth}</td>
                  <td className="px-5 py-4 text-[#8a8f98]">{p.usedBy}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <div className="linear-panel overflow-hidden">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-[#23252a] text-[11px] font-medium text-[#8a8f98]">
              <tr>
                <th className="px-5 py-3.5">Seq</th>
                <th className="px-5 py-3.5">Actor</th>
                <th className="px-5 py-3.5">Operation</th>
                <th className="px-5 py-3.5">Target</th>
                <th className="px-5 py-3.5">Decision</th>
                <th className="px-5 py-3.5">SHA-256 Chain</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-[#23252a]">
              {auditLog.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-5 py-8 text-center text-[#62666d]">
                    No audit records yet. Trigger a fault and approve, dry-run, or block an action.
                  </td>
                </tr>
              ) : (
                auditLog.map((a) => (
                  <tr key={a.seq} className="hover:bg-[#141516]">
                    <td className="px-5 py-3.5 font-mono text-[#8a8f98]">#{a.seq}</td>
                    <td className="px-5 py-3.5 text-[#f7f8f8]">{a.actor}</td>
                    <td className="px-5 py-3.5 font-mono text-[#828fff]">{a.op}</td>
                    <td className="px-5 py-3.5 font-mono text-[#d0d6e0]">{a.target}</td>
                    <td className="px-5 py-3.5">
                      <span
                        className={`inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-medium ${
                          a.decision === 'executed' || a.decision === 'merged' || a.decision === 'confirmed'
                            ? 'bg-[#27a644]/15 text-[#27a644]'
                            : a.decision === 'blocked' || a.decision === 'denied' || a.decision === 'rejected'
                              ? 'bg-rose-500/15 text-rose-300'
                              : 'bg-[#18191a] text-[#d0d6e0]'
                        }`}
                      >
                        <ShieldCheck className="h-3 w-3" />
                        {a.decision}
                      </span>
                    </td>
                    <td className="px-5 py-3.5 font-mono text-[#62666d]">{a.hash}</td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      )}
        </>
      )}
    </div>
  );
}
