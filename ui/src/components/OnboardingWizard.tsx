import { useState } from 'react';
import { AlertTriangle, Check, ExternalLink, KeyRound, Sparkles, X } from 'lucide-react';
import type { ComposioConnectResult, ComposioStatus, ConnectorView } from '../types';
import { RunLoreMascotIcon } from './RunLoreMascot';

interface Props {
  connectors: ConnectorView[];
  composio: ComposioStatus | null;
  busy: boolean;
  onConfigureComposio: (apiKey: string) => Promise<void>;
  onConnectConnector: (body: {
    id: string;
    connected: boolean;
    endpoint?: string;
    account_label?: string;
  }) => Promise<void>;
  onConnectComposio: (body: { connector_id: string; toolkit: string }) => Promise<ComposioConnectResult>;
  onFinish: () => void;
  onClose: () => void;
}

const STEP_CONFIG: {
  title: string;
  subtitle: string;
  warning?: string;
  ids: string[];
}[] = [
  {
    title: 'Incident response,',
    subtitle:
      'Fulcrum monitors your infrastructure, traces GitOps diffs, verifies root cause, and gates fixes behind human approval.',
    ids: [],
  },
  {
    title: 'Which alerting platforms should trigger Fulcrum?',
    subtitle: 'These tools deliver webhooks when incidents occur so Fulcrum can launch root cause analysis.',
    warning:
      'Without at least one alerting platform connected, Fulcrum relies on manual fault triggers in Fault Suite.',
    ids: ['pagerduty', 'opsgenie', 'incidentio', 'servicenow', 'bigpanda', 'grafana'],
  },
  {
    title: 'Which monitoring tools does your team use?',
    subtitle: 'Fulcrum queries alerts, metrics, traces, and logs from your observability stack.',
    ids: ['grafana', 'datadog', 'netdata', 'splunk', 'elastic', 'dynatrace', 'coroot', 'newrelic', 'sentry'],
  },
  {
    title: 'Connect your infrastructure',
    subtitle: 'Allow read-only resource inspection and GitOps change correlation across your clusters and clouds.',
    warning:
      'All queries run read-only with secret redaction. No ambient cluster tokens leave the server.',
    ids: ['kubectl', 'gcp', 'azure', 'aws', 'cloudflare', 'tailscale', 'flyio', 'mcp-server'],
  },
  {
    title: 'Connect code & runbooks',
    subtitle: 'Correlate bad pull requests and keep living OKF Markdown runbooks synchronized.',
    ids: ['github', 'gitlab', 'bitbucket', 'jira', 'confluence', 'notion'],
  },
  {
    title: 'Where should Fulcrum send updates?',
    subtitle: 'Post verified root causes, evidence citations, and interactive fix approvals in real time.',
    ids: ['slack', 'teams', 'google-chat'],
  },
];

export function OnboardingWizard({
  connectors,
  composio,
  busy,
  onConfigureComposio,
  onConnectConnector,
  onConnectComposio,
  onFinish,
  onClose,
}: Props) {
  const [step, setStep] = useState(0);
  const [useComposio, setUseComposio] = useState(true);
  const [composioKeyInput, setComposioKeyInput] = useState('');
  const [lastLink, setLastLink] = useState<{ url: string; label: string; msg: string } | null>(null);

  const totalSteps = STEP_CONFIG.length;
  const connMap = new Map(connectors.map((c) => [c.id, c]));
  const current = STEP_CONFIG[step];
  const progressPct = Math.round(((step + 1) / totalSteps) * 100);
  const connectedCount = connectors.filter((c) => c.status === 'connected').length;

  const handleToggleTile = async (c: ConnectorView) => {
    setLastLink(null);
    const isConnected = c.status === 'connected';
    if (isConnected) {
      await onConnectConnector({ id: c.id, connected: false });
      return;
    }
    if (useComposio && c.composio_slug) {
      const res = await onConnectComposio({ connector_id: c.id, toolkit: c.composio_slug });
      if (res.redirect_url) {
        setLastLink({ url: res.redirect_url, label: c.name, msg: res.message });
      }
      return;
    }
    await onConnectConnector({ id: c.id, connected: true, account_label: 'production' });
  };

  return (
    <div className="fixed inset-0 z-50 flex flex-col bg-[#010102] text-[#f7f8f8]">
      {/* Subtle Aurora + Linear Top Glow & Progress Bar */}
      <div className="relative border-b border-[#23252a] bg-[#010102]">
        <div className="h-[3px] w-full bg-[#141516]">
          <div
            style={{ width: `${progressPct}%` }}
            className="h-full bg-[#27a644] transition-all duration-300"
          />
        </div>
        <div className="mx-auto flex max-w-4xl items-center justify-between px-6 py-3 text-xs">
          <div className="flex items-center gap-2.5">
            <div className="flex h-6 w-6 items-center justify-center rounded-[5px] border border-[#23252a] bg-[#0f1011]">
              <RunLoreMascotIcon mood="ready" size={16} />
            </div>
            <span className="font-semibold tracking-[-0.02em] text-[#f7f8f8]">Fulcrum</span>
            <span className="rounded-full border border-[#23252a] bg-[#141516] px-2 py-0.5 text-[10px] text-[#8a8f98]">
              {connectedCount} connected
            </span>
          </div>
          <div className="flex items-center gap-4">
            <span className="font-mono text-[11px] text-[#8a8f98]">
              Step {step} of {totalSteps - 1}
            </span>
            <button onClick={onClose} title="Exit setup" className="text-[#8a8f98] hover:text-[#f7f8f8]">
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>
      </div>

      {/* Main Centered Canvas */}
      <div className="flex-1 overflow-y-auto px-6 py-10">
        <div className="mx-auto max-w-3xl">
          {step === 0 ? (
            <div className="space-y-6 pt-4">
              <div className="flex items-center gap-3">
                <div className="flex h-11 w-11 items-center justify-center rounded-[10px] border border-[#23252a] bg-[#0f1011]">
                  <RunLoreMascotIcon mood="ready" size={28} />
                </div>
                <span className="text-lg font-semibold tracking-[-0.02em] text-[#f7f8f8]">Fulcrum</span>
              </div>

              <h1 className="text-[40px] font-semibold leading-[1.08] tracking-[-0.03em] text-[#f7f8f8]">
                {current.title}
                <br />
                <span className="text-[#27a644]">automated.</span>
              </h1>

              <p className="max-w-xl text-sm leading-relaxed text-[#8a8f98]">{current.subtitle}</p>

              {/* Composio Managed Auth Bar */}
              <div className="linear-panel space-y-3 p-5">
                <div className="flex flex-wrap items-center justify-between gap-3">
                  <div className="flex items-center gap-2.5">
                    <Sparkles className="h-4 w-4 text-[#5e6ad2]" />
                    <div>
                      <div className="text-xs font-semibold text-[#f7f8f8]">
                        Connect tools via Composio Managed OAuth
                      </div>
                      <div className="text-[11px] text-[#8a8f98]">
                        {composio?.configured
                          ? 'Live Composio v3.1 API key active for 1-click OAuth links.'
                          : 'Sandbox 1-click mode active. Add COMPOSIO_API_KEY for live OAuth redirects.'}
                      </div>
                    </div>
                  </div>
                  <label className="flex items-center gap-2 text-xs text-[#d0d6e0]">
                    <input
                      type="checkbox"
                      checked={useComposio}
                      onChange={(e) => setUseComposio(e.target.checked)}
                      className="rounded border-[#34343a] bg-[#141516] accent-[#27a644]"
                    />
                    Prefer Composio OAuth
                  </label>
                </div>

                <div className="flex flex-wrap gap-2 pt-1">
                  <div className="relative flex-1">
                    <KeyRound className="pointer-events-none absolute left-3 top-2.5 h-3.5 w-3.5 text-[#62666d]" />
                    <input
                      type="password"
                      value={composioKeyInput}
                      onChange={(e) => setComposioKeyInput(e.target.value)}
                      placeholder={
                        composio?.configured
                          ? 'COMPOSIO_API_KEY configured server-side (enter new key to rotate)'
                          : 'Optional: paste COMPOSIO_API_KEY (kept in server memory only)'
                      }
                      className="w-full rounded-[8px] border border-[#23252a] bg-[#010102] py-2 pl-9 pr-3 text-xs text-[#f7f8f8] placeholder:text-[#62666d] focus:border-[#5e6ad2] focus:outline-none"
                    />
                  </div>
                  <button
                    disabled={busy || !composioKeyInput.trim()}
                    onClick={async () => {
                      await onConfigureComposio(composioKeyInput.trim());
                      setComposioKeyInput('');
                    }}
                    className="linear-btn-secondary px-3.5 py-2 text-xs disabled:opacity-40"
                  >
                    Save Key
                  </button>
                </div>
              </div>
            </div>
          ) : (
            <div className="space-y-5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div>
                  <h1 className="text-[26px] font-semibold leading-[1.2] tracking-[-0.025em] text-[#f7f8f8]">
                    {current.title}
                  </h1>
                  <p className="mt-1.5 text-sm text-[#8a8f98]">{current.subtitle}</p>
                </div>
                <label className="flex items-center gap-1.5 rounded-full border border-[#23252a] bg-[#0f1011] px-3 py-1 text-[11px] text-[#d0d6e0]">
                  <input
                    type="checkbox"
                    checked={useComposio}
                    onChange={(e) => setUseComposio(e.target.checked)}
                    className="rounded border-[#34343a] accent-[#27a644]"
                  />
                  Composio OAuth
                </label>
              </div>

              {current.warning && (
                <div className="flex items-start gap-2.5 rounded-[10px] border border-amber-500/30 bg-amber-500/10 p-3.5 text-xs text-amber-200">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                  <span>
                    <strong className="font-semibold">Important:</strong> {current.warning}
                  </span>
                </div>
              )}

              {lastLink && (
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-[10px] border border-[#27a644]/40 bg-[#27a644]/10 p-3 text-xs text-[#d0d6e0]">
                  <span>
                    <strong className="text-[#f7f8f8]">{lastLink.label}:</strong> {lastLink.msg}
                  </span>
                  <a
                    href={lastLink.url}
                    target="_blank"
                    rel="noreferrer"
                    className="inline-flex items-center gap-1 font-medium text-[#27a644] hover:underline"
                  >
                    Open Composio Link <ExternalLink className="h-3 w-3" />
                  </a>
                </div>
              )}

              <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
                {current.ids.map((id) => {
                  const c = connMap.get(id);
                  if (!c) return null;
                  const isConnected = c.status === 'connected';
                  return (
                    <button
                      key={c.id}
                      disabled={busy}
                      onClick={() => handleToggleTile(c)}
                      className={`linear-panel flex flex-col justify-between p-4 text-left transition ${
                        isConnected
                          ? 'border-[#27a644]/60 bg-[#141516]'
                          : 'hover:border-[#34343a] hover:bg-[#141516]'
                      }`}
                    >
                      <div className="flex items-start justify-between gap-2">
                        <div className="flex items-center gap-3">
                          <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-[8px] bg-white p-1.5">
                            {c.icon_path ? (
                              <img src={c.icon_path} alt={c.name} className="h-full w-full object-contain" />
                            ) : (
                              <Sparkles className="h-4 w-4 text-[#5e6ad2]" />
                            )}
                          </div>
                          <div>
                            <div className="text-xs font-semibold text-[#f7f8f8]">{c.name}</div>
                            {useComposio && c.composio_slug && (
                              <span className="font-mono text-[10px] text-[#828fff]">via Composio</span>
                            )}
                          </div>
                        </div>
                        {isConnected && (
                          <span className="inline-flex h-5 w-5 items-center justify-center rounded-full bg-[#27a644] text-white">
                            <Check className="h-3 w-3" />
                          </span>
                        )}
                      </div>
                      <p className="mt-2.5 line-clamp-2 text-[11px] leading-relaxed text-[#8a8f98]">{c.detail}</p>
                    </button>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      </div>

      {/* Bottom Bar (Back / Skip / White Continue CTA matching Aurora Onboarding!) */}
      <div className="border-t border-[#23252a] bg-[#010102] px-6 py-4">
        <div className="mx-auto flex max-w-3xl items-center justify-between">
          <div>
            {step > 0 && (
              <button
                onClick={() => setStep((s) => Math.max(0, s - 1))}
                className="linear-btn-secondary px-4 py-2 text-xs"
              >
                Back
              </button>
            )}
          </div>

          <button onClick={onFinish} className="text-xs font-medium text-[#62666d] hover:text-[#d0d6e0]">
            Skip
          </button>

          <button
            onClick={() => {
              if (step < totalSteps - 1) {
                setStep((s) => s + 1);
              } else {
                onFinish();
              }
            }}
            className="rounded-[8px] bg-[#f7f8f8] px-5 py-2 text-xs font-semibold text-[#010102] transition hover:bg-white"
          >
            {step === totalSteps - 1 ? 'Launch Workbench' : 'Continue'}
          </button>
        </div>
      </div>
    </div>
  );
}
