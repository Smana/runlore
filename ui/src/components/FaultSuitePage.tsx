import { useState } from 'react';
import { Play, Plus, RefreshCw, Search, Terminal, X } from 'lucide-react';
import type { ScenarioSpec } from '../types';

interface Props {
  scenarios: ScenarioSpec[];
  onTriggerScenario: (req: {
    scenario_id?: string;
    alert_name?: string;
    namespace?: string;
    workload?: string;
    severity?: string;
    prompt?: string;
    inject_missing_logs?: boolean;
    simulate_429?: boolean;
  }) => Promise<void>;
  onRefresh: () => Promise<void>;
  busy: boolean;
}

export function FaultSuitePage({ scenarios, onTriggerScenario, onRefresh, busy }: Props) {
  const [query, setQuery] = useState('');
  const [catFilter, setCatFilter] = useState('all');
  const [injectMissingLogs, setInjectMissingLogs] = useState(false);
  const [simulate429, setSimulate429] = useState(false);
  const [showCustomModal, setShowCustomModal] = useState(false);

  const [customAlert, setCustomAlert] = useState('CheckoutLatencySpike');
  const [customNs, setCustomNs] = useState('boutique');
  const [customWorkload, setCustomWorkload] = useState('checkoutservice');
  const [customPrompt, setCustomPrompt] = useState('');

  const categories = ['all', 'gitops-change', 'network-policy', 'resource-saturation', 'dependency-outage', 'resilience'];

  const filtered = scenarios.filter((s) => {
    const matchesCat = catFilter === 'all' || s.category === catFilter;
    const q = query.trim().toLowerCase();
    const matchesQuery =
      !q ||
      s.id.toLowerCase().includes(q) ||
      s.name.toLowerCase().includes(q) ||
      s.workload.toLowerCase().includes(q) ||
      s.namespace.toLowerCase().includes(q);
    return matchesCat && matchesQuery;
  });

  return (
    <div className="space-y-6">
      {/* Header matching Linear schedule/control view */}
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-[0.06em] text-[#8a8f98]">
            03 · Fault Injection
          </div>
          <h1 className="mt-1 text-[28px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
            Fault Suite
          </h1>
          <p className="mt-1 text-sm text-[#8a8f98]">
            Reproducible microservices fault-injection scenarios. Each run launches a change-aware investigation.
          </p>
        </div>
        <div className="flex items-center gap-2.5">
          <button
            onClick={() => onRefresh()}
            className="linear-btn-secondary inline-flex items-center gap-2 px-3.5 py-2 text-xs"
          >
            <RefreshCw className="h-3.5 w-3.5 text-[#8a8f98]" />
            Refresh
          </button>
          <button
            onClick={() => setShowCustomModal(true)}
            className="linear-btn-primary inline-flex items-center gap-1.5 px-4 py-2 text-xs"
          >
            <Plus className="h-3.5 w-3.5" />
            New Custom Alert
          </button>
        </div>
      </div>

      {/* Filter & Chaos Toggles Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2.5">
          <div className="relative">
            <Search className="pointer-events-none absolute left-3 top-2.5 h-3.5 w-3.5 text-[#62666d]" />
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Search scenarios..."
              className="w-64 rounded-[8px] border border-[#23252a] bg-[#0f1011] py-2 pl-9 pr-3 text-xs text-[#f7f8f8] placeholder:text-[#62666d] focus:border-[#5e69d1] focus:outline-none"
            />
          </div>
          <select
            value={catFilter}
            onChange={(e) => setCatFilter(e.target.value)}
            className="rounded-[8px] border border-[#23252a] bg-[#0f1011] px-3 py-2 text-xs text-[#d0d6e0] focus:border-[#5e69d1] focus:outline-none"
          >
            {categories.map((c) => (
              <option key={c} value={c}>
                {c === 'all' ? 'All categories' : c}
              </option>
            ))}
          </select>
        </div>

        <div className="flex flex-wrap items-center gap-4 text-xs text-[#d0d6e0]">
          <label className="flex items-center gap-2">
            <input
              type="checkbox"
              checked={injectMissingLogs}
              onChange={(e) => setInjectMissingLogs(e.target.checked)}
              className="rounded border-[#34343a] bg-[#141516] accent-[#5e6ad2]"
            />
            Inject Logs 503 gap
          </label>
          <label className="flex items-center gap-2">
            <input
              type="checkbox"
              checked={simulate429}
              onChange={(e) => setSimulate429(e.target.checked)}
              className="rounded border-[#34343a] bg-[#141516] accent-[#5e6ad2]"
            />
            Inject Gemini 429 retry
          </label>
        </div>
      </div>

      {/* Table */}
      <div className="linear-panel overflow-hidden">
        <div className="overflow-x-auto">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-[#23252a] text-[11px] font-medium text-[#8a8f98]">
              <tr>
                <th className="px-5 py-3.5">Scenario</th>
                <th className="px-5 py-3.5">Category</th>
                <th className="px-5 py-3.5">Target Workload</th>
                <th className="px-5 py-3.5">Severity</th>
                <th className="px-5 py-3.5">Status</th>
                <th className="px-5 py-3.5 text-right">Inject &amp; Run</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-[#23252a]">
              {filtered.map((s) => (
                <tr key={s.id} className="transition hover:bg-[#141516]">
                  <td className="px-5 py-4">
                    <div className="font-medium text-[#828fff]">{s.id}</div>
                    <div className="mt-0.5 text-xs text-[#d0d6e0]">{s.name}</div>
                    <div className="mt-1 flex items-center gap-1 font-mono text-[10px] text-[#62666d]">
                      <Terminal className="h-3 w-3 shrink-0" />
                      <span className="max-w-md truncate">{s.fault_injection_cmd}</span>
                    </div>
                  </td>
                  <td className="px-5 py-4">
                    <span className="rounded-[6px] border border-[#23252a] bg-[#141516] px-2 py-1 font-mono text-[11px] text-[#d0d6e0]">
                      {s.category}
                    </span>
                  </td>
                  <td className="px-5 py-4 font-mono text-[#d0d6e0]">
                    {s.namespace}/{s.workload}
                  </td>
                  <td className="px-5 py-4">
                    <span
                      className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${
                        s.severity === 'critical'
                          ? 'bg-rose-500/15 text-rose-300'
                          : 'bg-[#18191a] text-[#d0d6e0]'
                      }`}
                    >
                      {s.severity}
                    </span>
                  </td>
                  <td className="px-5 py-4">
                    <span className="rounded-full bg-[#27a644]/15 px-2.5 py-0.5 text-[11px] font-medium text-[#27a644]">
                      Ready
                    </span>
                  </td>
                  <td className="px-5 py-4 text-right">
                    <button
                      disabled={busy}
                      onClick={() =>
                        onTriggerScenario({
                          scenario_id: s.id,
                          inject_missing_logs: injectMissingLogs,
                          simulate_429: simulate429,
                        })
                      }
                      className="linear-btn-primary inline-flex items-center gap-1.5 px-3 py-1.5 text-xs disabled:opacity-50"
                    >
                      <Play className="h-3 w-3" />
                      Run
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </div>

      {/* Custom Alert Modal */}
      {showCustomModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-4">
          <div className="linear-panel w-full max-w-lg p-6">
            <div className="flex items-center justify-between">
              <h3 className="text-base font-semibold tracking-[-0.015em] text-[#f7f8f8]">Submit Custom Alert</h3>
              <button onClick={() => setShowCustomModal(false)} className="text-[#8a8f98] hover:text-[#f7f8f8]">
                <X className="h-4 w-4" />
              </button>
            </div>
            <div className="mt-4 space-y-3 text-xs">
              <div className="grid gap-3 sm:grid-cols-3">
                <input
                  value={customAlert}
                  onChange={(e) => setCustomAlert(e.target.value)}
                  placeholder="Alert Name"
                  className="rounded-[8px] border border-[#23252a] bg-[#010102] px-3 py-2 text-[#f7f8f8] focus:border-[#5e69d1] focus:outline-none"
                />
                <input
                  value={customNs}
                  onChange={(e) => setCustomNs(e.target.value)}
                  placeholder="Namespace"
                  className="rounded-[8px] border border-[#23252a] bg-[#010102] px-3 py-2 text-[#f7f8f8] focus:border-[#5e69d1] focus:outline-none"
                />
                <input
                  value={customWorkload}
                  onChange={(e) => setCustomWorkload(e.target.value)}
                  placeholder="Workload"
                  className="rounded-[8px] border border-[#23252a] bg-[#010102] px-3 py-2 text-[#f7f8f8] focus:border-[#5e69d1] focus:outline-none"
                />
              </div>
              <textarea
                rows={4}
                value={customPrompt}
                onChange={(e) => setCustomPrompt(e.target.value)}
                placeholder="Describe the incident symptom or paste Alertmanager payload..."
                className="w-full rounded-[8px] border border-[#23252a] bg-[#010102] p-3 text-[#f7f8f8] focus:border-[#5e69d1] focus:outline-none"
              />
            </div>
            <div className="mt-4 flex justify-end gap-2">
              <button
                onClick={() => setShowCustomModal(false)}
                className="linear-btn-secondary px-3.5 py-2 text-xs"
              >
                Cancel
              </button>
              <button
                disabled={busy || !customPrompt.trim()}
                onClick={async () => {
                  await onTriggerScenario({
                    alert_name: customAlert,
                    namespace: customNs,
                    workload: customWorkload,
                    severity: 'critical',
                    prompt: customPrompt,
                    inject_missing_logs: injectMissingLogs,
                    simulate_429: simulate429,
                  });
                  setShowCustomModal(false);
                }}
                className="linear-btn-primary px-4 py-2 text-xs disabled:opacity-50"
              >
                Trigger Investigation
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
