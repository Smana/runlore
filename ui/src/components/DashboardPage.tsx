import { useState } from 'react';
import { ArrowRight, Infinity as InfinityIcon, Radar, RefreshCw, Send } from 'lucide-react';
import type { IncidentRecord, MCPServerView, SystemState } from '../types';
import { type MascotMood, RunLoreMascotMatrix } from './RunLoreMascot';

interface Props {
  state: SystemState | null;
  incidents: IncidentRecord[];
  mcpServers: MCPServerView[];
  connectorsCount: number;
  busy: boolean;
  onRefresh: () => Promise<void>;
  onSelectIncident: (id: string) => void;
  onStartChatRCA: (req: {
    alert_name: string;
    namespace: string;
    workload: string;
    severity: string;
    prompt: string;
  }) => Promise<void>;
  onNavigate: (page: 'investigations' | 'mcp' | 'models' | 'faults' | 'slack_prs') => void;
}

type CategoryKey = 'compute' | 'networking' | 'storage' | 'monitoring';

const CATEGORIES: { id: CategoryKey; label: string }[] = [
  { id: 'compute', label: 'Compute & Clusters' },
  { id: 'networking', label: 'Networking & Security' },
  { id: 'storage', label: 'Storage & Databases' },
  { id: 'monitoring', label: 'Monitoring & Operations' },
];

const STARTER_PROMPTS: Record<
  CategoryKey,
  { text: string; alert: string; ns: string; workload: string }[]
> = {
  compute: [
    {
      text: 'Investigate checkoutservice CrashLoopBackOff after bad image rollout',
      alert: 'KubePodCrashLooping',
      ns: 'boutique',
      workload: 'checkoutservice',
    },
    {
      text: 'Inspect Harbor container registry readiness probe failures',
      alert: 'HarborProbeFailure',
      ns: 'tooling',
      workload: 'harbor-core',
    },
  ],
  networking: [
    {
      text: 'Diagnose Cilium NetworkPolicy blocking paymentservice egress',
      alert: 'PaymentGatewayErrors',
      ns: 'boutique',
      workload: 'paymentservice',
    },
    {
      text: 'Trace ingress-nginx 502 spike and upstream DNS timeouts',
      alert: 'ShippingServiceHigh5xx',
      ns: 'boutique',
      workload: 'shippingservice',
    },
  ],
  storage: [
    {
      text: 'Locate OOMKilled pods & StatefulSet PVC attachment stalls',
      alert: 'StatefulSetPodPending',
      ns: 'demo',
      workload: 'redis-cart',
    },
    {
      text: 'Check PostgreSQL connection pool drop causing latency',
      alert: 'HttpLatencyP99High',
      ns: 'apps',
      workload: 'orders-api',
    },
  ],
  monitoring: [
    {
      text: 'Correlate alert storm across adservice & recommendationservice',
      alert: 'CurrencyGrpcUnavailable',
      ns: 'boutique',
      workload: 'currencyservice',
    },
    {
      text: 'Review Prometheus burn rate & verified KB recall history',
      alert: 'KubeContainerOOMKilled',
      ns: 'boutique',
      workload: 'cartservice',
    },
  ],
};

const CLOUD_TARGETS = [
  { id: 'k8s', label: 'Kubernetes', ns: 'boutique', logo: '/logos/kubernetes.svg' },
  { id: 'gcp', label: 'GCP · GKE', ns: 'boutique', logo: '/logos/gcp.svg' },
  { id: 'aws', label: 'AWS · EKS', ns: 'apps', logo: '/logos/aws.ico' },
  { id: 'azure', label: 'Azure · AKS', ns: 'demo', logo: '/logos/azure.ico' },
];

export function DashboardPage({
  state,
  incidents,
  mcpServers,
  connectorsCount,
  busy,
  onRefresh,
  onSelectIncident,
  onStartChatRCA,
  onNavigate,
}: Props) {
  const [prompt, setPrompt] = useState('');
  const [agentMode, setAgentMode] = useState<'agent' | 'ask'>('agent');
  const [rcaEnabled, setRcaEnabled] = useState(true);
  const [activeCat, setActiveCat] = useState<CategoryKey>('networking');
  const [targetIdx, setTargetIdx] = useState(0);

  const activeTarget = CLOUD_TARGETS[targetIdx];
  const totalMCPTools = mcpServers.reduce((acc, s) => acc + s.tools.length, 0);
  const nativeToolCount = 6;
  const totalTools = totalMCPTools + nativeToolCount;

  const toolBars = [
    { name: 'fulcrum/native-sre-tools', count: nativeToolCount },
    ...mcpServers.map((s) => ({
      name: `fulcrum/${s.id === 'runlore-local' ? 'builtin-mcp' : s.id}`,
      count: s.tools.length,
    })),
  ].sort((a, b) => b.count - a.count);

  const maxBar = Math.max(...toolBars.map((b) => b.count), 1);
  const completedCount = incidents.filter((i) => i.status === 'completed').length;
  const latestIncident = incidents[0];

  let mascotMood: MascotMood = 'ready';
  let mascotStatus = 'READY · WATCHING CLUSTERS';
  if (latestIncident) {
    if (latestIncident.status === 'investigating') {
      mascotMood = 'investigating';
      mascotStatus = `TRACING · ${latestIncident.workload.toUpperCase()}`;
    } else if (latestIncident.status === 'failed') {
      mascotMood = 'alert';
      mascotStatus = `ALERT · ${latestIncident.alert_name.toUpperCase()}`;
    } else if (latestIncident.recalled) {
      mascotMood = 'recalled';
      mascotStatus = 'INSTANT RECALL · KB HIT';
    }
  }

  const handleSubmitChat = async (e?: React.FormEvent) => {
    e?.preventDefault();
    const clean = prompt.trim();
    if (!clean || busy) return;
    await onStartChatRCA({
      alert_name: rcaEnabled ? 'CustomRCAInvestigation' : 'AdHocTelemetryQuery',
      namespace: activeTarget.ns,
      workload: 'checkoutservice',
      severity: 'critical',
      prompt: `[mode=${agentMode}, rca=${rcaEnabled}, provider=${activeTarget.label}] ${clean}`,
    });
    setPrompt('');
  };

  return (
    <div className="space-y-6">
      {/* Top Action Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2 text-xs text-[#8a8f98]">
          <span className="font-mono uppercase tracking-[0.06em] text-[#5e6ad2]">New Chat</span>
          <span>·</span>
          <span>Fulcrum Change-Aware SRE Console</span>
        </div>
        <button
          onClick={() => onRefresh()}
          className="linear-btn-secondary inline-flex items-center gap-2 px-3 py-1.5 text-xs"
        >
          <RefreshCw className="h-3.5 w-3.5 text-[#8a8f98]" />
          Refresh
        </button>
      </div>

      {/* AURORA-STYLE "NEW CHAT" INTERACTIVE RCA COMMAND HERO (matching Screenshot 3) */}
      <div className="linear-panel-lg px-6 py-8">
        <div className="mx-auto max-w-3xl text-center">
          <h1 className="text-[28px] font-semibold tracking-[-0.025em] text-[#f7f8f8] sm:text-[34px]">
            Troubleshooting App Performance?
          </h1>
          <p className="mt-1.5 text-xs text-[#8a8f98]">
            Ask Lory to trace GitOps diffs, Kubernetes events, Prometheus metrics, or any connected MCP tool.
          </p>

          {/* Aurora Input Box */}
          <form
            onSubmit={handleSubmitChat}
            className="mt-6 rounded-[12px] border border-[#23252a] bg-[#010102] p-3 text-left transition focus-within:border-[#5e6ad2]"
          >
            <div className="flex items-center gap-2">
              <input
                value={prompt}
                onChange={(e) => setPrompt(e.target.value)}
                placeholder="Ask anything... (e.g. Why is checkoutservice throwing HTTP 502 after the last PR?)"
                className="w-full bg-transparent px-2 py-2 text-sm text-[#f7f8f8] placeholder:text-[#62666d] focus:outline-none"
              />
              <button
                type="submit"
                disabled={busy || !prompt.trim()}
                title="Run Investigation"
                className="linear-btn-primary inline-flex h-8 w-8 shrink-0 items-center justify-center disabled:opacity-40"
              >
                <Send className="h-3.5 w-3.5" />
              </button>
            </div>

            {/* Bottom Controls Row matching Screenshot 3 */}
            <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-[#23252a] pt-2.5 text-xs">
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => setAgentMode((m) => (m === 'agent' ? 'ask' : 'agent'))}
                  className="inline-flex items-center gap-1.5 rounded-[6px] border border-[#23252a] bg-[#141516] px-2.5 py-1 text-[11px] font-medium text-[#f7f8f8] hover:border-[#34343a]"
                >
                  <InfinityIcon className="h-3.5 w-3.5 text-[#5e6ad2]" />
                  {agentMode === 'agent' ? 'Agent' : 'Ask Read-Only'}
                </button>
                <button
                  type="button"
                  onClick={() => setRcaEnabled((r) => !r)}
                  className={`inline-flex items-center gap-1.5 rounded-[6px] border px-2.5 py-1 text-[11px] font-medium transition ${
                    rcaEnabled
                      ? 'border-[#5e6ad2]/60 bg-[#5e6ad2]/15 text-[#828fff]'
                      : 'border-[#23252a] bg-[#141516] text-[#8a8f98]'
                  }`}
                >
                  <Radar className="h-3.5 w-3.5" />
                  RCA
                </button>
              </div>

              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => onNavigate('models')}
                  className="inline-flex items-center gap-1.5 rounded-[6px] border border-[#23252a] bg-[#141516] px-2.5 py-1 text-[11px] text-[#d0d6e0] hover:border-[#34343a]"
                >
                  <img src="/logos/google.svg" alt="Gemini" className="h-3.5 w-3.5 object-contain" />
                  <span className="font-mono">{state?.gemini_model ?? 'gemini-2.5-flash'}</span>
                </button>
                <button
                  type="button"
                  onClick={() => setTargetIdx((i) => (i + 1) % CLOUD_TARGETS.length)}
                  title="Switch cluster / cloud target"
                  className="inline-flex items-center gap-1.5 rounded-[6px] border border-[#23252a] bg-[#141516] px-2.5 py-1 text-[11px] text-[#d0d6e0] hover:border-[#5e6ad2]"
                >
                  <img src={activeTarget.logo} alt={activeTarget.label} className="h-3.5 w-3.5 rounded-sm bg-white object-contain p-0.5" />
                  <span>{activeTarget.label}</span>
                </button>
              </div>
            </div>
          </form>

          {/* Suggested Prompts under Category Tabs (matching Screenshot 3) */}
          <div className="mt-5 grid gap-2 text-left sm:grid-cols-2">
            {STARTER_PROMPTS[activeCat].map((item) => (
              <button
                key={item.text}
                disabled={busy}
                onClick={() =>
                  onStartChatRCA({
                    alert_name: item.alert,
                    namespace: item.ns,
                    workload: item.workload,
                    severity: 'critical',
                    prompt: item.text,
                  })
                }
                className="flex items-start gap-2 rounded-[8px] border border-transparent px-3 py-2 text-xs text-[#8a8f98] transition hover:border-[#23252a] hover:bg-[#141516] hover:text-[#f7f8f8] disabled:opacity-50"
              >
                <ArrowRight className="mt-0.5 h-3.5 w-3.5 shrink-0 text-[#5e6ad2]" />
                <span>{item.text}</span>
              </button>
            ))}
          </div>

          <div className="mt-4 flex flex-wrap items-center justify-center gap-2">
            {CATEGORIES.map((cat) => (
              <button
                key={cat.id}
                onClick={() => setActiveCat(cat.id)}
                className={`rounded-full px-3 py-1 text-[11px] font-medium transition ${
                  activeCat === cat.id
                    ? 'bg-[#5e6ad2] text-white'
                    : 'border border-[#23252a] bg-[#141516] text-[#8a8f98] hover:text-[#f7f8f8]'
                }`}
              >
                {cat.label}
              </button>
            ))}
          </div>
        </div>
      </div>

      {/* Top 4 KPI Cards */}
      <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
        <button
          onClick={() => onNavigate('investigations')}
          className="linear-panel p-5 text-left transition hover:border-[#34343a] hover:bg-[#141516]"
        >
          <div className="text-xs font-medium text-[#8a8f98]">Investigations</div>
          <div className="mt-3 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">{incidents.length}</div>
          <div className="mt-1 text-xs text-[#62666d]">{completedCount} verified &amp; ready</div>
        </button>

        <button
          onClick={() => onNavigate('models')}
          className="linear-panel p-5 text-left transition hover:border-[#34343a] hover:bg-[#141516]"
        >
          <div className="text-xs font-medium text-[#8a8f98]">Gemini Configurations</div>
          <div className="mt-3 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">4</div>
          <div className="mt-1 text-xs text-[#62666d]">
            {state?.gemini_configured ? `Live ${state.gemini_model}` : `Replay (${state?.gemini_model ?? 'gemini-2.5-flash'})`}
          </div>
        </button>

        <button
          onClick={() => onNavigate('mcp')}
          className="linear-panel p-5 text-left transition hover:border-[#34343a] hover:bg-[#141516]"
        >
          <div className="text-xs font-medium text-[#8a8f98]">Connectors &amp; MCP</div>
          <div className="mt-3 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">{connectorsCount}</div>
          <div className="mt-1 text-xs text-[#62666d]">{mcpServers.length} active MCP servers</div>
        </button>

        <button
          onClick={() => onNavigate('mcp')}
          className="linear-panel p-5 text-left transition hover:border-[#34343a] hover:bg-[#141516]"
        >
          <div className="text-xs font-medium text-[#8a8f98]">Tools discovered</div>
          <div className="mt-3 text-3xl font-semibold tracking-[-0.025em] text-[#f7f8f8]">{totalTools}</div>
          <div className="mt-1 text-xs text-[#62666d]">
            {totalMCPTools} MCP + {nativeToolCount} native
          </div>
        </button>
      </div>

      {/* Bottom Split: Tool Bars + Recent Sessions + Lory Mascot */}
      <div className="grid gap-5 lg:grid-cols-12">
        <div className="linear-panel p-6 lg:col-span-5">
          <div className="flex items-center justify-between">
            <h2 className="text-sm font-medium text-[#f7f8f8]">Discovered tools per MCP server</h2>
            <button onClick={() => onNavigate('mcp')} className="text-xs font-medium text-[#5e6ad2] hover:text-[#828fff]">
              Open MCP →
            </button>
          </div>
          <div className="mt-5 space-y-3.5">
            {toolBars.map((bar) => {
              const pct = Math.max(12, Math.round((bar.count / maxBar) * 100));
              return (
                <div key={bar.name} className="grid grid-cols-12 items-center gap-3 text-xs">
                  <div className="col-span-5 truncate text-right font-mono text-[#d0d6e0]">{bar.name}</div>
                  <div className="col-span-7 flex items-center gap-2.5">
                    <div style={{ width: `${pct}%` }} className="h-4 rounded-r-[4px] bg-[#5e6ad2]" />
                    <span className="font-mono text-[#d0d6e0]">{bar.count}</span>
                  </div>
                </div>
              );
            })}
          </div>
        </div>

        <div className="linear-panel p-6 lg:col-span-4">
          <div className="flex items-center justify-between">
            <h2 className="text-sm font-medium text-[#f7f8f8]">Recent sessions</h2>
            <button onClick={() => onNavigate('faults')} className="text-xs font-medium text-[#5e6ad2] hover:text-[#828fff]">
              + Fault Suite
            </button>
          </div>
          <div className="mt-4 divide-y divide-[#23252a]">
            {incidents.length === 0 ? (
              <div className="py-8 text-center text-xs text-[#62666d]">
                Ask a question above or inject a fault to begin.
              </div>
            ) : (
              incidents.slice(0, 5).map((inc) => (
                <button
                  key={inc.id}
                  onClick={() => onSelectIncident(inc.id)}
                  className="flex w-full items-center justify-between gap-2 py-3 text-left transition hover:bg-[#141516]"
                >
                  <div className="min-w-0">
                    <div className="truncate text-xs font-medium text-[#f7f8f8]">{inc.title}</div>
                    <div className="text-[11px] text-[#62666d]">
                      {inc.namespace}/{inc.workload}
                    </div>
                  </div>
                  <span
                    className={`shrink-0 rounded-full px-2 py-0.5 text-[10px] font-medium ${
                      inc.recalled
                        ? 'bg-[#5e6ad2]/20 text-[#828fff]'
                        : inc.status === 'completed'
                          ? 'bg-[#27a644]/15 text-[#27a644]'
                          : 'bg-[#18191a] text-[#d0d6e0]'
                    }`}
                  >
                    {inc.recalled ? 'Recall' : inc.status === 'completed' ? 'Ready' : inc.status}
                  </span>
                </button>
              ))
            )}
          </div>
        </div>

        <div className="linear-panel flex flex-col justify-between p-5 lg:col-span-3">
          <div className="text-[11px] font-mono uppercase tracking-[0.05em] text-[#8a8f98]">Lory Sentinel</div>
          <div className="mt-2">
            <RunLoreMascotMatrix mood={mascotMood} statusLabel={mascotStatus} />
          </div>
        </div>
      </div>
    </div>
  );
}
