import { BarChart3, CheckCircle2, Play, XCircle } from 'lucide-react';
import type { EvalCompareReport } from '../types';

interface Props {
  report: EvalCompareReport | null;
  onRunCompare: () => Promise<void>;
  running: boolean;
}

export function EvalDashboard({ report, onRunCompare, running }: Props) {
  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-[0.06em] text-[#8a8f98]">
            08 · Benchmarks &amp; Prompts
          </div>
          <h1 className="mt-1 text-[28px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
            Prompts &amp; Evaluation
          </h1>
          <p className="mt-1 text-sm text-[#8a8f98]">
            Compare Fulcrum + Gemini (<code className="text-[#828fff]">what_changed</code> + ReAct tools + adversarial
            verify) vs. single raw-log Gemini prompt baseline across 12 fault scenarios.
          </p>
        </div>
        <button
          disabled={running}
          onClick={onRunCompare}
          className="linear-btn-primary inline-flex items-center gap-2 px-4 py-2 text-xs disabled:opacity-50"
        >
          <Play className="h-3.5 w-3.5" />
          {running ? 'Running 12 Scenarios…' : 'Run Baseline Comparison'}
        </button>
      </div>

      {/* Prompt Architecture Summary */}
      <div className="grid gap-4 md:grid-cols-2">
        <div className="linear-panel p-5">
          <div className="text-xs font-medium text-[#828fff]">Investigation System Prompt (ReAct)</div>
          <p className="mt-2 text-xs leading-relaxed text-[#8a8f98]">
            Starts with <code className="text-[#d0d6e0]">what_changed</code>, correlates{' '}
            <code className="text-[#d0d6e0]">pod_status</code>, <code className="text-[#d0d6e0]">kube_events</code>,{' '}
            <code className="text-[#d0d6e0]">query_metrics</code>, <code className="text-[#d0d6e0]">query_logs</code>,
            and <code className="text-[#d0d6e0]">network_drops</code>, treats tool errors as{' '}
            <code className="text-[#d0d6e0]">data_gaps</code> (never fault evidence), and enforces causal diff
            verification before <code className="text-[#d0d6e0]">submit_findings</code>.
          </p>
        </div>
        <div className="linear-panel p-5">
          <div className="text-xs font-medium text-[#27a644]">Adversarial Verify Prompt (Skeptical Reviewer)</div>
          <p className="mt-2 text-xs leading-relaxed text-[#8a8f98]">
            Reviews each hypothesis against numbered transcript excerpts, flags ungrounded evidence indices, and can
            only downgrade or reject unverified correlation claims via{' '}
            <code className="text-[#d0d6e0]">submit_verdicts</code>.
          </p>
        </div>
      </div>

      {!report ? (
        <div className="linear-panel p-10 text-center text-sm text-[#8a8f98]">
          <BarChart3 className="mx-auto mb-3 h-8 w-8 text-[#5e6ad2]" />
          Click <strong className="text-[#f7f8f8]">Run Baseline Comparison</strong> above to evaluate all 12 documented fault scenarios.
        </div>
      ) : (
        <>
          <div className="grid gap-4 sm:grid-cols-4">
            <div className="linear-panel p-5">
              <div className="text-xs text-[#8a8f98]">Root-Cause Accuracy</div>
              <div className="mt-2 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">
                {Math.round(report.runlore_accuracy * 100)}%
              </div>
              <div className="mt-1 text-xs text-[#62666d]">
                Baseline: <strong className="text-[#d0d6e0]">{Math.round(report.baseline_accuracy * 100)}%</strong>
              </div>
            </div>
            <div className="linear-panel p-5">
              <div className="text-xs text-[#8a8f98]">Evidence Grounding</div>
              <div className="mt-2 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">
                {Math.round(report.runlore_avg_grounding * 100)}%
              </div>
              <div className="mt-1 text-xs text-[#62666d]">
                Baseline: <strong className="text-[#d0d6e0]">{Math.round(report.baseline_avg_grounding * 100)}%</strong>
              </div>
            </div>
            <div className="linear-panel p-5">
              <div className="text-xs text-[#8a8f98]">Total Token Budget</div>
              <div className="mt-2 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">
                {report.runlore_total_tokens.toLocaleString()}
              </div>
              <div className="mt-1 text-xs text-[#62666d]">
                Cost: ${report.runlore_total_cost_usd.toFixed(4)}
              </div>
            </div>
            <div className="linear-panel p-5">
              <div className="text-xs text-[#8a8f98]">Evaluation Mode</div>
              <div className="mt-2 text-base font-medium text-[#828fff]">{report.model}</div>
              <div className="mt-1 text-xs text-[#62666d]">
                <code>{report.mode}</code> · {report.total_scenarios} scenarios
              </div>
            </div>
          </div>

          <div className="linear-panel overflow-hidden">
            <div className="overflow-x-auto">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-[#23252a] text-[11px] font-medium text-[#8a8f98]">
                  <tr>
                    <th className="px-5 py-3.5">Scenario</th>
                    <th className="px-5 py-3.5">Category</th>
                    <th className="px-5 py-3.5">Fulcrum + Gemini</th>
                    <th className="px-5 py-3.5">Grounding</th>
                    <th className="px-5 py-3.5">Raw-Log Baseline</th>
                    <th className="px-5 py-3.5">Baseline Miss / Limitation</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-[#23252a]">
                  {report.results.map((row) => (
                    <tr key={row.scenario_id} className="hover:bg-[#141516]">
                      <td className="px-5 py-3.5 font-medium text-[#828fff]">
                        <div>{row.scenario_id}</div>
                        <div className="text-[11px] text-[#62666d]">
                          {row.runlore_calls} calls · {row.runlore_tokens.toLocaleString()} tok
                        </div>
                      </td>
                      <td className="px-5 py-3.5">
                        <span className="rounded-[6px] border border-[#23252a] bg-[#141516] px-2 py-0.5 text-[11px] text-[#d0d6e0]">
                          {row.category}
                        </span>
                      </td>
                      <td className="px-5 py-3.5">
                        <div className="flex items-center gap-1.5">
                          {row.runlore_pass ? (
                            <CheckCircle2 className="h-4 w-4 text-[#27a644]" />
                          ) : (
                            <XCircle className="h-4 w-4 text-rose-400" />
                          )}
                          <span className={row.runlore_pass ? 'text-[#27a644]' : 'text-rose-400'}>
                            {row.runlore_pass ? 'PASS' : 'MISS'} ({Math.round(row.runlore_confidence * 100)}%)
                          </span>
                        </div>
                      </td>
                      <td className="px-5 py-3.5 font-mono text-[#f7f8f8]">
                        {Math.round(row.runlore_grounding_ratio * 100)}%
                      </td>
                      <td className="px-5 py-3.5">
                        <div className="flex items-center gap-1.5">
                          {row.baseline_pass ? (
                            <CheckCircle2 className="h-4 w-4 text-[#27a644]" />
                          ) : (
                            <XCircle className="h-4 w-4 text-rose-400" />
                          )}
                          <span className={row.baseline_pass ? 'text-[#27a644]' : 'text-rose-400'}>
                            {row.baseline_pass ? 'PASS' : 'MISS'}
                          </span>
                        </div>
                      </td>
                      <td className="max-w-sm px-5 py-3.5 text-[11px] text-[#8a8f98]">
                        {row.baseline_miss_reason || '—'}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        </>
      )}
    </div>
  );
}
