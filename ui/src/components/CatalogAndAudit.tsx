import { BookOpen, ShieldCheck } from 'lucide-react';
import type { AuditEntry, CatalogEntryView } from '../types';

interface Props {
  entries: CatalogEntryView[];
  auditLog: AuditEntry[];
}

export function CatalogAndAudit({ entries, auditLog }: Props) {
  return (
    <div className="grid gap-5 lg:grid-cols-2">
      {/* Live OKF Knowledge Catalog */}
      <div className="linear-panel p-5">
        <div className="mb-3 flex items-center justify-between">
          <div className="flex items-center gap-2">
            <BookOpen className="h-4 w-4 text-[#5e6ad2]" />
            <h3 className="text-sm font-medium text-[#f7f8f8]">
              OKF Knowledge Catalog ({entries.length})
            </h3>
          </div>
          <span className="text-xs text-[#8a8f98]">Merged PRs power Instant Recall</span>
        </div>

        {entries.length === 0 ? (
          <p className="rounded-[8px] border border-dashed border-[#23252a] bg-[#010102] p-4 text-xs text-[#8a8f98]">
            No entries merged into the local catalog yet. Investigate an incident, inspect its drafted OKF PR, and click{' '}
            <strong className="text-[#f7f8f8]">Merge PR into KB Catalog</strong> to close the learning loop.
          </p>
        ) : (
          <div className="space-y-2.5">
            {entries.map((e) => (
              <div key={e.path} className="linear-inset p-3.5 text-xs">
                <div className="flex items-start justify-between gap-2">
                  <div>
                    <div className="font-medium text-[#f7f8f8]">{e.title}</div>
                    <div className="mt-1 text-[#8a8f98]">
                      <code className="text-[#828fff]">{e.path}</code> · Resource:{' '}
                      <code className="text-[#d0d6e0]">{e.resource}</code>
                    </div>
                  </div>
                  <span className="shrink-0 rounded-full bg-[#27a644]/15 px-2.5 py-0.5 text-[11px] font-medium text-[#27a644]">
                    Recalls: {e.recalls} · Trust {e.trust_factor.toFixed(2)}
                  </span>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* Tamper-Evident Audit Chain */}
      <div className="linear-panel p-5">
        <div className="mb-3 flex items-center justify-between">
          <div className="flex items-center gap-2">
            <ShieldCheck className="h-4 w-4 text-[#5e6ad2]" />
            <h3 className="text-sm font-medium text-[#f7f8f8]">
              Hash-Chained Audit Log ({auditLog.length})
            </h3>
          </div>
          <span className="text-xs text-[#8a8f98]">All approvals, blocks, &amp; reviews</span>
        </div>

        {auditLog.length === 0 ? (
          <p className="rounded-[8px] border border-dashed border-[#23252a] bg-[#010102] p-4 text-xs text-[#8a8f98]">
            No audit events recorded yet.
          </p>
        ) : (
          <div className="max-h-96 space-y-2 overflow-auto">
            {auditLog.map((a) => (
              <div key={a.seq} className="linear-inset p-3 text-xs">
                <div className="flex items-center justify-between">
                  <span className="font-medium text-[#f7f8f8]">
                    #{a.seq} {a.actor} → <code className="text-[#828fff]">{a.op}</code>
                  </span>
                  <span
                    className={`rounded-full px-2 py-0.5 text-[10px] font-medium uppercase ${
                      a.decision === 'executed' || a.decision === 'merged' || a.decision === 'confirmed'
                        ? 'bg-[#27a644]/15 text-[#27a644]'
                        : a.decision === 'blocked' || a.decision === 'denied' || a.decision === 'rejected'
                          ? 'bg-rose-500/15 text-rose-300'
                          : 'bg-[#18191a] text-[#d0d6e0]'
                    }`}
                  >
                    {a.decision}
                  </span>
                </div>
                <div className="mt-1 flex items-center justify-between text-[11px] text-[#8a8f98]">
                  <span className="truncate">
                    {a.target} {a.reason ? `— ${a.reason}` : ''}
                  </span>
                  <code className="ml-2 shrink-0 text-[#62666d]">sha256:{a.hash}</code>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
