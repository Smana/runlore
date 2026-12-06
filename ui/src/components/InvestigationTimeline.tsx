import { useState } from 'react';
import {
  AlertTriangle,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Eye,
  GitCommit,
  Layers,
  Shield,
  ShieldAlert,
  Terminal,
  XCircle,
  Zap,
} from 'lucide-react';
import type { DiagnosisReviewStatus, IncidentRecord } from '../types';

interface Props {
  incident: IncidentRecord;
  onReviewDiagnosis: (status: DiagnosisReviewStatus, correctedCause?: string, notes?: string) => Promise<void>;
  onDryRunAction: (actionId: string) => Promise<void>;
  onApproveAction: (actionId: string) => Promise<void>;
  onRejectAction: (actionId: string, reason: string) => Promise<void>;
  busy: boolean;
}

export function InvestigationTimeline({
  incident,
  onReviewDiagnosis,
  onDryRunAction,
  onApproveAction,
  onRejectAction,
  busy,
}: Props) {
  const [expandedSteps, setExpandedSteps] = useState<Record<number, boolean>>({ 0: true });
  const [correctionText, setCorrectionText] = useState('');
  const [showCorrectForm, setShowCorrectForm] = useState(false);
  const [blockReason, setBlockReason] = useState('Manual verification preferred');

  const toggleStep = (idx: number) => setExpandedSteps((p) => ({ ...p, [idx]: !p[idx] }));

  return (
    <div className="space-y-4">
      {/* Alert Storm Coalescing Banner */}
      {incident.coalesced_workloads && incident.coalesced_workloads.length > 0 && (
        <div className="flex items-start gap-3 rounded-[12px] border border-[#5e6ad2]/35 bg-[#5e6ad2]/10 p-3.5 text-xs text-[#d0d6e0]">
          <Layers className="mt-0.5 h-4 w-4 shrink-0 text-[#828fff]" />
          <div>
            <span className="font-medium text-[#f7f8f8]">
              Alert Storm Coalesced ({incident.coalesced_workloads.length} correlated alerts → 1 investigation):
            </span>{' '}
            {incident.coalesced_workloads.join(' · ')}
          </div>
        </div>
      )}

      {/* Summary & Verification Cards */}
      <div className="grid gap-3 sm:grid-cols-4">
        <div className="linear-panel p-3.5">
          <div className="text-[11px] uppercase tracking-[0.04em] text-[#8a8f98]">Model &amp; Mode</div>
          <div className="mt-1 flex items-center gap-1.5 text-sm font-medium text-[#f7f8f8]">
            <span>{incident.model}</span>
          </div>
          <div className="mt-0.5 text-xs text-[#27a644]">
            {incident.mode === 'live_gemini' ? 'Live Gemini API' : incident.mode}
            {incident.retries > 0 ? ` · ${incident.retries} retries (429)` : ''}
          </div>
        </div>

        <div className="linear-panel p-3.5">
          <div className="text-[11px] uppercase tracking-[0.04em] text-[#8a8f98]">Adversarial Verify</div>
          <div className="mt-1 text-sm font-medium text-[#f7f8f8]">
            {Math.round(incident.confidence * 100)}% confidence
          </div>
          <div className="mt-0.5 text-xs text-[#8a8f98]">
            Pre-verify: {Math.round(incident.pre_verify_confidence * 100)}% ·{' '}
            {incident.verified ? 'Verified ✓' : 'Unverified'}
          </div>
        </div>

        <div className="linear-panel p-3.5">
          <div className="text-[11px] uppercase tracking-[0.04em] text-[#8a8f98]">Evidence Grounding</div>
          <div className="mt-1 text-sm font-medium text-[#f7f8f8]">
            {incident.grounding && incident.grounding.total > 0
              ? `${incident.grounding.traced} / ${incident.grounding.total} traced`
              : incident.verified
                ? 'Verified in transcript'
                : 'Pending'}
          </div>
          <div className="mt-0.5 text-xs text-[#8a8f98]">
            {incident.recalled ? 'Instant Recall (KB hit)' : `${incident.steps.length} tool observations`}
          </div>
        </div>

        <div className="linear-panel p-3.5">
          <div className="text-[11px] uppercase tracking-[0.04em] text-[#8a8f98]">Efficiency &amp; Cost</div>
          <div className="mt-1 flex items-center gap-1 text-sm font-medium text-[#f7f8f8]">
            <Clock className="h-3.5 w-3.5 text-[#8a8f98]" />
            {incident.duration_ms} ms
          </div>
          <div className="mt-0.5 text-xs text-[#8a8f98]">
            {incident.usage.model_calls} calls · {(incident.usage.input_tokens + incident.usage.output_tokens).toLocaleString()} tok · $
            {incident.usage.cost_usd.toFixed(5)}
          </div>
        </div>
      </div>

      {/* API Error Banner */}
      {incident.api_error && (
        <div className="rounded-[12px] border border-rose-500/40 bg-rose-500/10 p-4 text-sm text-rose-200">
          <strong>API Failure State:</strong> {incident.api_error}
        </div>
      )}

      {/* Ranked Root Causes + Uncertainty + Human Diagnosis Review */}
      <div className="linear-panel p-5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            {incident.recalled && <Zap className="h-4 w-4 text-[#5e6ad2]" />}
            <h3 className="text-sm font-medium text-[#f7f8f8]">
              {incident.diagnosis_review.status === 'confirmed'
                ? 'Confirmed Diagnosis'
                : incident.diagnosis_review.status === 'corrected'
                  ? 'Human-Corrected Diagnosis'
                  : incident.diagnosis_review.status === 'rejected'
                    ? 'Rejected Hypothesis'
                    : 'Proposed Hypothesis (Awaiting Human Confirmation)'}
            </h3>
          </div>
          <span
            className={`rounded-full px-2.5 py-0.5 text-xs font-medium ${
              incident.diagnosis_review.status === 'confirmed'
                ? 'bg-[#27a644]/15 text-[#27a644]'
                : incident.diagnosis_review.status === 'corrected'
                  ? 'bg-[#5e6ad2]/20 text-[#828fff]'
                  : incident.diagnosis_review.status === 'rejected'
                    ? 'bg-rose-500/15 text-rose-300'
                    : 'bg-[#18191a] text-[#d0d6e0]'
            }`}
          >
            Review: {incident.diagnosis_review.status}
          </span>
        </div>

        {incident.diagnosis_review.corrected_cause && (
          <div className="mt-3 rounded-[8px] border border-[#5e6ad2]/30 bg-[#5e6ad2]/10 p-3 text-xs text-[#d0d6e0]">
            <strong className="text-[#f7f8f8]">Human Correction ({incident.diagnosis_review.reviewer}):</strong>{' '}
            {incident.diagnosis_review.corrected_cause}
          </div>
        )}

        <div className="mt-3 space-y-3">
          {incident.root_causes.map((rc, i) => (
            <div key={i} className="linear-inset p-4">
              <div className="flex flex-wrap items-start justify-between gap-2">
                <p className="text-sm font-medium text-[#f7f8f8]">
                  #{i + 1} {rc.summary}
                </p>
                <span className="shrink-0 rounded-full bg-[#27a644]/15 px-2.5 py-0.5 text-xs font-medium text-[#27a644]">
                  {Math.round(rc.confidence * 100)}%
                </span>
              </div>

              {rc.change_ref && (
                <div className="mt-2 inline-flex items-center gap-1.5 rounded-[6px] border border-[#5e6ad2]/30 bg-[#5e6ad2]/10 px-2.5 py-1 text-xs text-[#828fff]">
                  <GitCommit className="h-3.5 w-3.5" />
                  <span>Change provenance: </span>
                  <code className="font-medium text-[#f7f8f8]">{rc.change_ref}</code>
                </div>
              )}

              <div className="mt-3 space-y-1.5">
                <div className="text-[11px] font-medium uppercase tracking-[0.04em] text-[#8a8f98]">
                  Cited Telemetry Evidence
                </div>
                {rc.evidence.map((ev, j) => {
                  const ungrounded = rc.grounding?.ungrounded_indices?.includes(j);
                  return (
                    <div
                      key={j}
                      className={`flex items-start gap-2 rounded-[6px] border px-2.5 py-1.5 text-xs ${
                        ungrounded
                          ? 'border-rose-500/30 bg-rose-500/10 text-rose-200'
                          : 'border-[#23252a] bg-[#0f1011] text-[#d0d6e0]'
                      }`}
                    >
                      <span className="font-mono text-[11px] text-[#62666d]">[{j}]</span>
                      <span className="flex-1">{ev}</span>
                      {ungrounded ? (
                        <span className="shrink-0 text-[10px] font-medium text-rose-300">UNGROUNDED</span>
                      ) : (
                        <span className="shrink-0 text-[10px] font-medium text-[#27a644]">TRACED</span>
                      )}
                    </div>
                  );
                })}
              </div>

              {rc.suggested_action && (
                <div className="mt-3 rounded-[6px] border border-[#23252a] bg-[#0f1011] px-3 py-2 text-xs text-[#27a644]">
                  <strong>Next step (reversible={String(rc.reversible)}):</strong> {rc.suggested_action}
                </div>
              )}
            </div>
          ))}
        </div>

        {/* Uncertainty: Data Gaps, Ruled Out, Unresolved */}
        {(incident.data_gaps.length > 0 || incident.ruled_out.length > 0 || incident.unresolved.length > 0) && (
          <div className="mt-4 grid gap-3 sm:grid-cols-3">
            {incident.data_gaps.length > 0 && (
              <div className="rounded-[8px] border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-200">
                <div className="mb-1 flex items-center gap-1 font-medium">
                  <AlertTriangle className="h-3.5 w-3.5" /> Data Gaps (Missing Telemetry)
                </div>
                <ul className="list-disc space-y-1 pl-4">
                  {incident.data_gaps.map((g, i) => (
                    <li key={i}>{g}</li>
                  ))}
                </ul>
              </div>
            )}
            {incident.ruled_out.length > 0 && (
              <div className="linear-inset p-3 text-xs text-[#d0d6e0]">
                <div className="mb-1 font-medium text-[#f7f8f8]">Ruled Out</div>
                <ul className="list-disc space-y-1 pl-4 text-[#8a8f98]">
                  {incident.ruled_out.map((r, i) => (
                    <li key={i}>{r}</li>
                  ))}
                </ul>
              </div>
            )}
            {incident.unresolved.length > 0 && (
              <div className="linear-inset p-3 text-xs text-[#d0d6e0]">
                <div className="mb-1 font-medium text-[#f7f8f8]">Open Questions</div>
                <ul className="list-disc space-y-1 pl-4 text-[#8a8f98]">
                  {incident.unresolved.map((u, i) => (
                    <li key={i}>{u}</li>
                  ))}
                </ul>
              </div>
            )}
          </div>
        )}

        {/* Human Control: Confirm / Correct / Reject Diagnosis */}
        {incident.status === 'completed' && (
          <div className="mt-4 border-t border-[#23252a] pt-4">
            <div className="flex flex-wrap items-center gap-2">
              <span className="mr-2 text-xs font-medium text-[#8a8f98]">Human Diagnosis Verification:</span>
              <button
                disabled={busy}
                onClick={() => onReviewDiagnosis('confirmed')}
                className="inline-flex items-center gap-1 rounded-[8px] bg-[#27a644] px-3 py-1.5 text-xs font-medium text-white hover:bg-[#2ebf4f] disabled:opacity-50"
              >
                <CheckCircle2 className="h-3.5 w-3.5" /> Confirm Diagnosis
              </button>
              <button
                disabled={busy}
                onClick={() => setShowCorrectForm((v) => !v)}
                className="linear-btn-primary inline-flex items-center gap-1 px-3 py-1.5 text-xs disabled:opacity-50"
              >
                Correct Diagnosis
              </button>
              <button
                disabled={busy}
                onClick={() => onReviewDiagnosis('rejected', undefined, 'Rejected by on-call engineer')}
                className="inline-flex items-center gap-1 rounded-[8px] bg-rose-600/80 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
              >
                <XCircle className="h-3.5 w-3.5" /> Reject Diagnosis
              </button>
            </div>
            {showCorrectForm && (
              <div className="mt-3 flex gap-2">
                <input
                  value={correctionText}
                  onChange={(e) => setCorrectionText(e.target.value)}
                  placeholder="Enter the true root cause determined by the operator..."
                  className="flex-1 rounded-[8px] border border-[#23252a] bg-[#010102] px-3 py-1.5 text-xs text-[#f7f8f8] focus:border-[#5e69d1] focus:outline-none"
                />
                <button
                  disabled={busy || !correctionText.trim()}
                  onClick={async () => {
                    await onReviewDiagnosis('corrected', correctionText);
                    setShowCorrectForm(false);
                  }}
                  className="linear-btn-primary px-3 py-1.5 text-xs disabled:opacity-50"
                >
                  Save Correction
                </button>
              </div>
            )}
          </div>
        )}
      </div>

      {/* Human-Gated Proposed System Changes */}
      {incident.actions.length > 0 && (
        <div className="linear-panel p-5">
          <div className="flex items-center gap-2">
            <Shield className="h-4 w-4 text-[#5e6ad2]" />
            <h3 className="text-sm font-medium text-[#f7f8f8]">
              Guarded Remediation Actions (Fail-Closed · Explicit Human Approval Required)
            </h3>
          </div>
          <div className="mt-3 space-y-3">
            {incident.actions.map((act) => (
              <div key={act.id} className="linear-inset p-4">
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div>
                    <div className="flex items-center gap-2">
                      <code className="rounded-[6px] border border-[#23252a] bg-[#0f1011] px-2 py-0.5 text-xs font-medium text-[#828fff]">
                        {act.op}
                      </code>
                      <span className="text-xs text-[#8a8f98]">
                        Target: <code className="text-[#d0d6e0]">{act.target}</code> · reversible={String(act.reversible)} · blast_radius={act.blast_radius}
                      </span>
                    </div>
                    <p className="mt-1.5 text-sm font-medium text-[#f7f8f8]">{act.description}</p>
                  </div>
                  <span
                    className={`rounded-full px-2.5 py-0.5 text-xs font-medium uppercase ${
                      act.status === 'executed'
                        ? 'bg-[#27a644]/15 text-[#27a644]'
                        : act.status === 'blocked'
                          ? 'bg-rose-500/15 text-rose-300'
                          : 'bg-[#18191a] text-[#d0d6e0]'
                    }`}
                  >
                    {act.status}
                  </span>
                </div>

                {act.dry_run_preview && (
                  <pre className="mt-3 whitespace-pre-wrap rounded-[8px] border border-[#23252a] bg-[#0f1011] p-3 text-xs text-[#d0d6e0]">
                    {act.dry_run_preview}
                  </pre>
                )}

                {act.result_url && (
                  <div className="mt-2 text-xs text-[#27a644]">
                    Executed result: <code>{act.result_url}</code>
                  </div>
                )}

                {act.status === 'pending' && (
                  <div className="mt-3 flex flex-wrap items-center gap-2">
                    <button
                      disabled={busy}
                      onClick={() => onDryRunAction(act.id)}
                      className="linear-btn-secondary inline-flex items-center gap-1 px-3 py-1.5 text-xs"
                    >
                      <Eye className="h-3.5 w-3.5" /> Refresh Dry-Run
                    </button>
                    <button
                      disabled={busy}
                      onClick={() => onApproveAction(act.id)}
                      className="inline-flex items-center gap-1 rounded-[8px] bg-[#27a644] px-3 py-1.5 text-xs font-medium text-white hover:bg-[#2ebf4f]"
                    >
                      <CheckCircle2 className="h-3.5 w-3.5" /> Approve &amp; Execute
                    </button>
                    <input
                      value={blockReason}
                      onChange={(e) => setBlockReason(e.target.value)}
                      className="rounded-[8px] border border-[#23252a] bg-[#010102] px-2.5 py-1.5 text-xs text-[#d0d6e0] focus:border-[#5e69d1] focus:outline-none"
                      placeholder="Block reason..."
                    />
                    <button
                      disabled={busy}
                      onClick={() => onRejectAction(act.id, blockReason)}
                      className="inline-flex items-center gap-1 rounded-[8px] bg-rose-600/80 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500"
                    >
                      <ShieldAlert className="h-3.5 w-3.5" /> Block Action
                    </button>
                  </div>
                )}
              </div>
            ))}
          </div>
        </div>
      )}

      {/* ReAct Tool Execution Trace */}
      <div className="linear-panel p-5">
        <div className="mb-3 flex items-center gap-2">
          <Terminal className="h-4 w-4 text-[#5e6ad2]" />
          <h3 className="text-sm font-medium text-[#f7f8f8]">
            Evidence Gathering Trace ({incident.steps.length} tool calls)
          </h3>
        </div>
        {incident.steps.length === 0 ? (
          <p className="text-xs text-[#8a8f98]">
            {incident.recalled
              ? 'Skipped full ReAct loop via Instant Recall (verified directly against catalog entry).'
              : 'Waiting for tool calls...'}
          </p>
        ) : (
          <div className="space-y-2">
            {incident.steps.map((st, idx) => {
              const open = !!expandedSteps[idx];
              return (
                <div key={idx} className="linear-inset overflow-hidden">
                  <button
                    onClick={() => toggleStep(idx)}
                    className="flex w-full items-center justify-between px-3.5 py-2.5 text-left text-xs hover:bg-[#18191a]"
                  >
                    <div className="flex items-center gap-2">
                      {open ? <ChevronDown className="h-3.5 w-3.5 text-[#8a8f98]" /> : <ChevronRight className="h-3.5 w-3.5 text-[#8a8f98]" />}
                      <span className="rounded-[4px] border border-[#23252a] bg-[#0f1011] px-1.5 py-0.5 font-mono text-[11px] text-[#8a8f98]">
                        Step {st.step}
                      </span>
                      <code className="font-medium text-[#828fff]">{st.tool}</code>
                      <span className="max-w-xs truncate text-[#8a8f98]">{st.args}</span>
                    </div>
                    <span className="text-[11px] text-[#62666d]">{st.duration_ms} ms</span>
                  </button>
                  {open && (
                    <pre className="max-h-56 overflow-auto border-t border-[#23252a] bg-[#010102] p-3 text-xs leading-relaxed text-[#d0d6e0]">
                      {st.output}
                    </pre>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
