import { Cpu, Sparkles } from 'lucide-react';
import type { SystemState } from '../types';

interface Props {
  state: SystemState | null;
}

export function ModelsPage({ state }: Props) {
  const modelName = state?.gemini_model ?? 'gemini-2.5-flash';
  const live = !!state?.gemini_configured;

  const configs = [
    {
      name: 'react-investigator',
      role: 'Primary ReAct Investigation Loop',
      provider: 'Google Gemini API',
      model: modelName,
      transport: 'streamGenerateContent?alt=sse',
      retries: '3 attempts (HTTP 429 / 5xx backoff)',
      status: live ? 'Connected' : 'Replay Mode',
    },
    {
      name: 'adversarial-verifier',
      role: 'Skeptical Verify Pass & Grounding',
      provider: 'Google Gemini API',
      model: modelName,
      transport: 'submit_verdicts (forced structured tool)',
      retries: 'Fail-closed on recall; best-effort on loop',
      status: live ? 'Connected' : 'Replay Mode',
    },
    {
      name: 'recall-reranker',
      role: 'Instant Recall Candidate Calibration',
      provider: 'Google Gemini API',
      model: modelName,
      transport: 'BM25 + LLM calibrated confidence',
      retries: 'Cost-guarded before call',
      status: live ? 'Connected' : 'Replay Mode',
    },
    {
      name: 'baseline-raw-prompt',
      role: 'Evaluation Control Baseline',
      provider: 'Google Gemini API',
      model: modelName,
      transport: 'Single-turn raw logs prompt (no tools)',
      retries: '1 call per scenario',
      status: live ? 'Connected' : 'Replay Mode',
    },
  ];

  return (
    <div className="space-y-6">
      <div>
        <div className="text-[11px] font-medium uppercase tracking-[0.06em] text-[#8a8f98]">
          04 · Gemini Runtime
        </div>
        <h1 className="mt-1 text-[28px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
          Models
        </h1>
        <p className="mt-1 text-sm text-[#8a8f98]">
          Gemini model configurations, streaming endpoints, bounded 429 retry rules, and token safety controls.
        </p>
      </div>

      {/* Architecture Overview */}
      <div className="linear-panel p-6">
        <div className="text-sm font-medium text-[#f7f8f8]">Overview</div>
        <p className="mt-2 text-xs leading-relaxed text-[#8a8f98]">
          Fulcrum connects to Google&apos;s Gemini API using server-side credentials (<code className="text-[#d0d6e0]">GEMINI_API_KEY</code>) and
          implicit prefix caching. Every tool output is secret-redacted via <code className="text-[#d0d6e0]">internal/redact</code> before leaving
          the cluster boundary.
        </p>

        <div className="mt-4 grid items-center gap-3 md:grid-cols-5">
          <div className="linear-inset p-3.5 md:col-span-2">
            <div className="flex items-center gap-1.5 text-xs font-medium text-[#f7f8f8]">
              <Cpu className="h-3.5 w-3.5 text-[#5e6ad2]" />
              ModelProvider ({modelName})
            </div>
            <div className="mt-1 text-[11px] text-[#8a8f98]">
              Native functionCall / functionResponse + thoughtSignature preservation
            </div>
          </div>
          <div className="text-center text-[#5e6ad2]">→</div>
          <div className="linear-inset p-3.5 md:col-span-2">
            <div className="flex items-center gap-1.5 text-xs font-medium text-[#f7f8f8]">
              <Sparkles className="h-3.5 w-3.5 text-[#27a644]" />
              clientcore.Stream + Verify
            </div>
            <div className="mt-1 text-[11px] text-[#8a8f98]">
              3x bounded retries on HTTP 429/5xx, 2m idle guard, adversarial verify pass
            </div>
          </div>
        </div>
      </div>

      {/* Table */}
      <div className="linear-panel overflow-hidden">
        <table className="w-full text-left text-xs">
          <thead className="border-b border-[#23252a] text-[11px] font-medium text-[#8a8f98]">
            <tr>
              <th className="px-5 py-3.5">Configuration</th>
              <th className="px-5 py-3.5">Role</th>
              <th className="px-5 py-3.5">Model</th>
              <th className="px-5 py-3.5">Transport / Guard</th>
              <th className="px-5 py-3.5">Status</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-[#23252a]">
            {configs.map((c) => (
              <tr key={c.name} className="hover:bg-[#141516]">
                <td className="px-5 py-4 font-medium text-[#828fff]">{c.name}</td>
                <td className="px-5 py-4 text-[#f7f8f8]">{c.role}</td>
                <td className="px-5 py-4 font-mono text-[#d0d6e0]">{c.model}</td>
                <td className="px-5 py-4 text-[#8a8f98]">
                  <div>{c.transport}</div>
                  <div className="text-[11px] text-[#62666d]">{c.retries}</div>
                </td>
                <td className="px-5 py-4">
                  <span
                    className={`rounded-full px-2.5 py-0.5 text-[11px] font-medium ${
                      live ? 'bg-[#27a644]/15 text-[#27a644]' : 'bg-[#5e6ad2]/15 text-[#828fff]'
                    }`}
                  >
                    {c.status}
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}
