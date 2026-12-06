import { Check, GitMerge, GitPullRequest, ShieldAlert, ShieldCheck, X } from 'lucide-react';
import type { IncidentRecord } from '../types';

interface Props {
  incident: IncidentRecord;
  onMergePR: (prNumber: number) => Promise<void>;
  onClosePR: (prNumber: number) => Promise<void>;
  busy: boolean;
}

export function PullRequestPanel({ incident, onMergePR, onClosePR, busy }: Props) {
  const pr = incident.pull_request;

  if (!pr) {
    return (
      <div className="linear-panel p-6 text-sm text-[#8a8f98]">
        {incident.recalled ? (
          <div>
            <p className="font-medium text-[#d0d6e0]">No new KB PR opened — answered via Instant Recall.</p>
            <p className="mt-1 text-xs text-[#8a8f98]">
              Fulcrum avoids PR fatigue by never re-curating known incidents served from the catalog (
              <code className="text-[#828fff]">{incident.recalled_entry}</code>).
            </p>
          </div>
        ) : (
          'No Knowledge Base PR drafted for this incident yet (requires novel finding above confidence bar).'
        )}
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <div className="linear-panel p-5">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="flex flex-wrap items-center gap-2">
              <span
                className={`inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-xs font-medium ${
                  pr.state === 'merged'
                    ? 'bg-[#5e6ad2]/20 text-[#828fff]'
                    : pr.state === 'closed'
                      ? 'bg-rose-500/15 text-rose-300'
                      : 'bg-[#27a644]/15 text-[#27a644]'
                }`}
              >
                {pr.state === 'merged' ? <GitMerge className="h-3.5 w-3.5" /> : <GitPullRequest className="h-3.5 w-3.5" />}
                PR #{pr.number} · {pr.state.toUpperCase()}
              </span>
              {pr.labels.map((lbl) => (
                <span
                  key={lbl}
                  className="rounded-[6px] border border-[#23252a] bg-[#141516] px-2 py-0.5 text-[11px] font-medium text-[#d0d6e0]"
                >
                  {lbl}
                </span>
              ))}
            </div>
            <h3 className="mt-2.5 text-base font-medium text-[#f7f8f8]">{pr.title}</h3>
            <p className="mt-1 text-xs text-[#8a8f98]">
              OKF Path: <code className="text-[#828fff]">{pr.entry_path}</code> · {pr.live_forge ? 'Live Forge' : 'Local Catalog Forge'}
            </p>
          </div>

          {pr.state === 'open' && (
            <div className="flex items-center gap-2">
              <button
                disabled={busy || !pr.threatcheck_passed}
                onClick={() => onMergePR(pr.number)}
                className="linear-btn-primary inline-flex items-center gap-1.5 px-3.5 py-2 text-xs disabled:opacity-50"
              >
                <GitMerge className="h-4 w-4" />
                Merge PR into KB Catalog
              </button>
              <button
                disabled={busy}
                onClick={() => onClosePR(pr.number)}
                className="linear-btn-secondary inline-flex items-center gap-1 px-3 py-2 text-xs disabled:opacity-50"
              >
                <X className="h-3.5 w-3.5" />
                Close
              </button>
            </div>
          )}
        </div>

        {/* Security & Schema Gates */}
        <div className="mt-4 grid gap-3 sm:grid-cols-2">
          <div
            className={`flex items-start gap-2.5 rounded-[8px] border p-3 text-xs ${
              pr.threatcheck_passed
                ? 'border-[#27a644]/30 bg-[#27a644]/10 text-[#d0d6e0]'
                : 'border-rose-500/40 bg-rose-500/10 text-rose-200'
            }`}
          >
            {pr.threatcheck_passed ? (
              <ShieldCheck className="h-4 w-4 shrink-0 text-[#27a644]" />
            ) : (
              <ShieldAlert className="h-4 w-4 shrink-0 text-rose-400" />
            )}
            <div>
              <div className="font-medium text-[#f7f8f8]">
                Deterministic Prompt-Injection Screen (<code>threatcheck</code>)
              </div>
              <div className="mt-0.5 text-[#8a8f98]">
                {pr.threatcheck_passed
                  ? 'Passed: zero chat markup, instruction override, encoded payload, or exfiltration patterns detected.'
                  : `Blocked: ${(pr.threatcheck_findings ?? []).join(', ')}`}
              </div>
            </div>
          </div>

          <div className="linear-inset flex items-start gap-2.5 p-3 text-xs text-[#d0d6e0]">
            <Check className="h-4 w-4 shrink-0 text-[#5e6ad2]" />
            <div>
              <div className="font-medium text-[#f7f8f8]">OKF Structural Validation (<code>kbvalidate</code>)</div>
              <div className="mt-0.5 text-[#8a8f98]">
                {!pr.validation_warnings || pr.validation_warnings.length === 0
                  ? 'Valid OKF Incident schema (Decision, Symptom, Investigate, Cause, Resolution).'
                  : pr.validation_warnings.join('; ')}
              </div>
            </div>
          </div>
        </div>

        {pr.state === 'merged' && (
          <div className="mt-4 rounded-[8px] border border-[#5e6ad2]/30 bg-[#5e6ad2]/10 p-3 text-xs text-[#d0d6e0]">
            Merged at {pr.merged_at}. The OKF entry is now indexed in the live catalog — re-triggering{' '}
            <strong className="text-[#f7f8f8]">{incident.scenario_id || incident.workload}</strong> will fire{' '}
            <strong className="text-[#f7f8f8]">Instant Recall</strong>!
          </div>
        )}
      </div>

      {/* Rendered Markdown File */}
      <div className="linear-panel p-4">
        <div className="mb-2 flex items-center justify-between text-xs text-[#8a8f98]">
          <span>
            File: <code className="text-[#828fff]">{pr.entry_path}</code>
          </span>
          <span>OKF Markdown (YAML frontmatter + sections)</span>
        </div>
        <pre className="max-h-[420px] overflow-auto whitespace-pre-wrap rounded-[8px] border border-[#23252a] bg-[#010102] p-4 text-xs leading-relaxed text-[#d0d6e0]">
          {pr.markdown_body}
        </pre>
      </div>

      {/* PR Comments */}
      {pr.comments.length > 0 && (
        <div className="linear-panel space-y-2 p-4">
          <h4 className="text-xs font-medium uppercase tracking-wider text-[#8a8f98]">
            PR Review Comments ({pr.comments.length})
          </h4>
          {pr.comments.map((c, idx) => (
            <div key={idx} className="linear-inset p-3 text-xs">
              <div className="flex justify-between text-[#8a8f98]">
                <span className="font-medium text-[#828fff]">@{c.author}</span>
                <span>{new Date(c.timestamp).toLocaleTimeString()}</span>
              </div>
              <p className="mt-1 whitespace-pre-wrap text-[#d0d6e0]">{c.body}</p>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
