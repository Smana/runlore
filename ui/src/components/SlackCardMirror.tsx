import { useState } from 'react';
import {
  BellOff,
  CheckCircle2,
  GitPullRequest,
  Hash,
  MessageSquarePlus,
  Send,
  ThumbsDown,
  ThumbsUp,
  XCircle,
} from 'lucide-react';
import type { IncidentRecord } from '../types';
import { RunLoreMascotIcon } from './RunLoreMascot';

interface Props {
  incident: IncidentRecord;
  onSlackAction: (req: {
    incident_id: string;
    action: 'approve' | 'reject' | 'feedback_up' | 'feedback_down' | 'silence' | 'thread_reply';
    action_id?: string;
    window?: string;
    text?: string;
  }) => Promise<void>;
  busy: boolean;
}

export function SlackCardMirror({ incident, onSlackAction, busy }: Props) {
  const [replyText, setReplyText] = useState('@fulcrum ');
  const [silenceWindow, setSilenceWindow] = useState('1h');
  const card = incident.slack_card;

  if (!card) {
    return (
      <div className="linear-panel p-6 text-sm text-[#8a8f98]">
        Slack Block Kit card will appear here once the investigation completes.
      </div>
    );
  }

  const topCause = incident.root_causes[0];
  const pendingAction = incident.actions.find((a) => a.status === 'pending');

  return (
    <div className="space-y-4">
      <div className="linear-panel flex flex-wrap items-center justify-between gap-2 px-4 py-3 text-xs">
        <div className="flex items-center gap-2 text-[#d0d6e0]">
          <Hash className="h-4 w-4 text-[#5e6ad2]" />
          <span className="font-medium text-[#f7f8f8]">{card.channel}</span>
          <span className="text-[#62666d]">ts:{card.message_ts}</span>
        </div>
        <div className="flex items-center gap-2">
          <span
            className={`rounded-full px-2.5 py-0.5 font-medium ${
              card.delivered_live
                ? 'bg-[#27a644]/15 text-[#27a644]'
                : 'bg-[#5e6ad2]/15 text-[#828fff]'
            }`}
          >
            {card.delivered_live ? 'Delivered to Live Slack Webhook' : 'Interactive Block Kit Mirror'}
          </span>
        </div>
      </div>

      {/* Slack Block Kit Card */}
      <div className="linear-panel p-5">
        <div className="flex items-start gap-3">
          <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-[8px] border border-[#23252a] bg-[#010102]">
            <RunLoreMascotIcon mood={incident.recalled ? 'recalled' : 'ready'} size={22} />
          </div>
          <div className="min-w-0 flex-1 space-y-3">
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-semibold text-[#f7f8f8]">Fulcrum</span>
              <span className="rounded-[4px] border border-[#23252a] bg-[#18191a] px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide text-[#d0d6e0]">
                APP
              </span>
              <span className="text-xs text-[#62666d]">
                {incident.completed_at ? new Date(incident.completed_at).toLocaleTimeString() : 'just now'}
              </span>
            </div>

            {incident.recalled && (
              <div className="rounded-[8px] border border-[#27a644]/30 bg-[#27a644]/10 px-3 py-2 text-xs text-[#d0d6e0]">
                ⚡ <strong className="text-[#f7f8f8]">Instant recall</strong> — answered from your merged knowledge
                base entry (<code>{incident.recalled_entry}</code>), re-checked by the adversarial verify pass.
              </div>
            )}

            {/* Card Accent Strip */}
            <div className="space-y-3 border-l-4 border-[#5e6ad2] pl-4">
              <div>
                <h3 className="text-base font-medium text-[#f7f8f8]">{incident.title}</h3>
                <div className="mt-1.5 flex flex-wrap items-center gap-2 text-xs">
                  <span
                    className={`rounded-full px-2.5 py-0.5 font-medium ${
                      incident.verdict === 'action_required'
                        ? 'bg-rose-500/15 text-rose-300'
                        : incident.verdict === 'action_suggested'
                          ? 'bg-amber-500/15 text-amber-300'
                          : 'bg-[#18191a] text-[#d0d6e0]'
                    }`}
                  >
                    Verdict: {incident.verdict || 'inconclusive'}
                  </span>
                  <span className="rounded-full bg-[#27a644]/15 px-2.5 py-0.5 font-medium text-[#27a644]">
                    Confidence {Math.round(incident.confidence * 100)}%
                    {incident.verified ? ' · verified' : ''}
                  </span>
                  {incident.grounding && incident.grounding.total > 0 && (
                    <span className="rounded-full bg-[#5e6ad2]/15 px-2.5 py-0.5 text-[#828fff]">
                      Grounded {incident.grounding.traced}/{incident.grounding.total}
                    </span>
                  )}
                </div>
              </div>

              {topCause && (
                <div className="space-y-1.5 text-sm text-[#d0d6e0]">
                  <p className="font-medium text-[#f7f8f8]">{topCause.summary}</p>
                  {topCause.change_ref && (
                    <p className="text-xs text-[#828fff]">
                      <span className="font-medium text-[#8a8f98]">What changed:</span>{' '}
                      <code className="rounded bg-[#141516] px-1.5 py-0.5 text-[#d0d6e0]">{topCause.change_ref}</code>
                    </p>
                  )}
                  <ul className="list-disc space-y-1 pl-5 text-xs text-[#8a8f98]">
                    {topCause.evidence.map((ev, i) => (
                      <li key={i}>{ev}</li>
                    ))}
                  </ul>
                  {topCause.suggested_action && (
                    <p className="linear-inset px-2.5 py-1.5 text-xs text-[#27a644]">
                      → <strong>Suggested:</strong> {topCause.suggested_action}
                    </p>
                  )}
                </div>
              )}

              {/* Footer metadata */}
              <div className="flex flex-wrap items-center gap-3 text-[11px] text-[#8a8f98]">
                <span>
                  {incident.usage.model_calls} model calls · {incident.usage.input_tokens.toLocaleString()} in /{' '}
                  {incident.usage.output_tokens.toLocaleString()} out tokens · ${incident.usage.cost_usd.toFixed(5)}
                </span>
                {incident.pull_request && (
                  <span className="inline-flex items-center gap-1 text-[#828fff]">
                    <GitPullRequest className="h-3.5 w-3.5" />
                    PR #{incident.pull_request.number} ({incident.pull_request.state})
                  </span>
                )}
              </div>
            </div>

            {/* Interactive Slack Controls */}
            <div className="flex flex-wrap items-center gap-2 pt-1">
              {pendingAction && (
                <>
                  <button
                    disabled={busy}
                    onClick={() =>
                      onSlackAction({
                        incident_id: incident.id,
                        action: 'approve',
                        action_id: pendingAction.id,
                      })
                    }
                    className="inline-flex items-center gap-1.5 rounded-[8px] bg-[#27a644] px-3 py-1.5 text-xs font-medium text-white hover:bg-[#2ebf4f] disabled:opacity-50"
                  >
                    <CheckCircle2 className="h-3.5 w-3.5" />
                    Approve ({pendingAction.op})
                  </button>
                  <button
                    disabled={busy}
                    onClick={() =>
                      onSlackAction({
                        incident_id: incident.id,
                        action: 'reject',
                        action_id: pendingAction.id,
                      })
                    }
                    className="inline-flex items-center gap-1.5 rounded-[8px] bg-rose-600/80 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
                  >
                    <XCircle className="h-3.5 w-3.5" />
                    Reject
                  </button>
                </>
              )}

              <button
                disabled={busy}
                onClick={() => onSlackAction({ incident_id: incident.id, action: 'feedback_up' })}
                className={`inline-flex items-center gap-1 rounded-[8px] border px-2.5 py-1.5 text-xs font-medium transition ${
                  card.feedback_vote === 'up'
                    ? 'border-[#27a644]/50 bg-[#27a644]/15 text-[#27a644]'
                    : 'border-[#23252a] bg-[#141516] text-[#d0d6e0] hover:border-[#34343a]'
                }`}
              >
                <ThumbsUp className="h-3.5 w-3.5" />
                Accurate
              </button>
              <button
                disabled={busy}
                onClick={() => onSlackAction({ incident_id: incident.id, action: 'feedback_down' })}
                className={`inline-flex items-center gap-1 rounded-[8px] border px-2.5 py-1.5 text-xs font-medium transition ${
                  card.feedback_vote === 'down'
                    ? 'border-rose-500/60 bg-rose-500/15 text-rose-300'
                    : 'border-[#23252a] bg-[#141516] text-[#d0d6e0] hover:border-[#34343a]'
                }`}
              >
                <ThumbsDown className="h-3.5 w-3.5" />
                Off-base
              </button>

              {!card.silenced_until ? (
                <div className="inline-flex items-center gap-1">
                  <select
                    value={silenceWindow}
                    onChange={(e) => setSilenceWindow(e.target.value)}
                    className="rounded-[8px] border border-[#23252a] bg-[#141516] px-2 py-1.5 text-xs text-[#d0d6e0] focus:outline-none"
                  >
                    <option value="1h">1h</option>
                    <option value="4h">4h</option>
                    <option value="24h">24h</option>
                  </select>
                  <button
                    disabled={busy}
                    onClick={() =>
                      onSlackAction({
                        incident_id: incident.id,
                        action: 'silence',
                        window: silenceWindow,
                      })
                    }
                    className="linear-btn-secondary inline-flex items-center gap-1 px-2.5 py-1.5 text-xs"
                  >
                    <BellOff className="h-3.5 w-3.5 text-amber-400" />
                    Silence
                  </button>
                </div>
              ) : (
                <span className="inline-flex items-center gap-1 rounded-full bg-amber-500/15 px-2.5 py-1 text-xs text-amber-300">
                  <BellOff className="h-3.5 w-3.5" />
                  Silenced by @{card.silenced_by} until {new Date(card.silenced_until).toLocaleTimeString()}
                </span>
              )}
            </div>

            {/* Thread Replies + @runlore Capture */}
            <div className="mt-4 space-y-2 border-t border-[#23252a] pt-3">
              <div className="flex items-center gap-1.5 text-xs font-medium text-[#8a8f98]">
                <MessageSquarePlus className="h-3.5 w-3.5 text-[#5e6ad2]" />
                Thread Replies ({card.thread_replies.length}) — mention <code className="text-[#828fff]">@fulcrum</code> to capture note into KB PR
              </div>
              {card.thread_replies.map((rep) => (
                <div
                  key={rep.id}
                  className={`rounded-[8px] px-3 py-2 text-xs ${
                    rep.role === 'runlore'
                      ? 'border border-[#5e6ad2]/30 bg-[#5e6ad2]/10 text-[#d0d6e0]'
                      : 'linear-inset text-[#d0d6e0]'
                  }`}
                >
                  <div className="flex items-center justify-between text-[11px] text-[#8a8f98]">
                    <span className="font-medium text-[#f7f8f8]">@{rep.author}</span>
                    <span>{new Date(rep.timestamp).toLocaleTimeString()}</span>
                  </div>
                  <p className="mt-1 whitespace-pre-wrap">{rep.text}</p>
                </div>
              ))}
              <form
                onSubmit={async (e) => {
                  e.preventDefault();
                  if (!replyText.trim()) return;
                  await onSlackAction({
                    incident_id: incident.id,
                    action: 'thread_reply',
                    text: replyText,
                  });
                  setReplyText('@fulcrum ');
                }}
                className="flex gap-2 pt-1"
              >
                <input
                  value={replyText}
                  onChange={(e) => setReplyText(e.target.value)}
                  placeholder="@fulcrum Add resolution context for the KB PR..."
                  className="flex-1 rounded-[8px] border border-[#23252a] bg-[#010102] px-3 py-1.5 text-xs text-[#f7f8f8] placeholder:text-[#62666d] focus:border-[#5e69d1] focus:outline-none"
                />
                <button
                  type="submit"
                  disabled={busy}
                  className="linear-btn-primary inline-flex items-center gap-1 px-3 py-1.5 text-xs disabled:opacity-50"
                >
                  <Send className="h-3.5 w-3.5" />
                  Reply
                </button>
              </form>
            </div>
          </div>
        </div>
      </div>

      {/* Raw Block Kit JSON Toggle */}
      <details className="linear-panel p-3 text-xs">
        <summary className="cursor-pointer font-medium text-[#8a8f98] hover:text-[#f7f8f8]">
          Inspect Raw Slack Block Kit JSON (generated by Fulcrum <code>internal/notify/slack.go</code>)
        </summary>
        <pre className="mt-2 max-h-64 overflow-auto rounded-[8px] border border-[#23252a] bg-[#010102] p-3 text-[11px] text-[#d0d6e0]">
          {JSON.stringify(card.payload, null, 2)}
        </pre>
      </details>
    </div>
  );
}
