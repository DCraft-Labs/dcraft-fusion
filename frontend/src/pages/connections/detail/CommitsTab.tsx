import { useState } from "react";
import { History, RefreshCw } from "lucide-react";
import { FooterAction, Panel, PanelNote, TABLE, TD, TH } from "@/components/charts/panel";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { humanizeStatus, statusKind } from "@/lib/status";
import { formatDuration, formatNumber } from "@/lib/utils";
import { CommitLog } from "./CommitLog";
import { Drawer } from "./Drawer";
import type { ActivityCommit } from "./live-data";

/** The one-time copy of the tables, as `GET /connections/{id}/runs` returns it. */
export interface FirstLoad {
  id: string;
  status: string;
  records_inserted: number;
  duration: number | null;
  started_at: string | null;
  completed_at: string | null;
  tables: Array<{
    table_name: string;
    rows_inserted: number;
    status: string;
    started_at: string | null;
    completed_at: string | null;
    error: string | null;
  }>;
  tables_total: number;
  tables_truncated: boolean;
}

function tableSeconds(t: FirstLoad["tables"][number]) {
  if (!t.started_at || !t.completed_at) return "—";
  return formatDuration((new Date(t.completed_at).getTime() - new Date(t.started_at).getTime()) / 1000);
}

function LoadTables({ load }: { load: FirstLoad }) {
  const failed = load.tables.filter((t) => t.error);
  return (
    <div className="space-y-3">
      {failed.map((t) => (
        <InlineAlert key={t.table_name} tone="error" title={t.table_name}>
          {t.error}
        </InlineAlert>
      ))}
      <table className={TABLE}>
        <caption className="sr-only">Tables of the first load</caption>
        <thead>
          <tr>
            <th className={TH}>Table</th>
            <th className={`${TH} w-28`}>Status</th>
            <th className={`${TH} w-24 text-right`}>Rows</th>
            <th className={`${TH} w-24 text-right max-sm:hidden`}>Duration</th>
          </tr>
        </thead>
        <tbody>
          {load.tables.map((t, i) => (
            <tr key={`${t.table_name}-${i}`}>
              <td className={`${TD} font-mono text-xs [overflow-wrap:anywhere]`}>{t.table_name}</td>
              <td className={TD}>
                <StatusBadge kind={statusKind(t.status)} label={humanizeStatus(t.status)} size="sm" variant="plain" />
              </td>
              <td className={`${TD} num text-right`}>{formatNumber(t.rows_inserted)}</td>
              <td className={`${TD} num text-right max-sm:hidden`}>{tableSeconds(t)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {load.tables_truncated && (
        <p className="text-xs text-muted-foreground">
          Showing {formatNumber(load.tables.length)} of {formatNumber(load.tables_total)} table parts.
        </p>
      )}
    </div>
  );
}

interface CommitsProps {
  load: FirstLoad | undefined;
  loading: boolean;
  failed: boolean;
  onRetry: () => void;
  retrying: boolean;
  commits: ActivityCommit[];
  /** Why there are no commits to show, when that is known. */
  note?: string;
  onOpenCommit: (c: ActivityCommit) => void;
}

/** Every commit to the lake, with the first load of the tables below it. */
export function CommitsTab({ load, loading, failed, onRetry, retrying, commits, note, onOpenCommit }: CommitsProps) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <Panel
        title="Commits"
        count={commits.length ? `${commits.length} · newest first` : undefined}
        className="flex-1"
        footer={commits.length ? <span className="min-w-0 truncate">Open a commit for its per-table counts</span> : undefined}
      >
        {commits.length ? (
          <CommitLog commits={commits} onOpen={onOpenCommit} detailed />
        ) : (
          <PanelNote>{note ?? "No commits reported yet. They appear once a change has reached the destination."}</PanelNote>
        )}
      </Panel>
      <div className="flex min-h-11 shrink-0 items-center gap-2 rounded-lg border border-border bg-card px-4 text-ui">
        <History className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
        <b className="whitespace-nowrap font-semibold">First load</b>
        {failed ? (
          <>
            <span className="min-w-0 truncate text-muted-foreground">Couldn't load its status</span>
            <Button size="sm" variant="outline" className="ml-auto" loading={retrying} onClick={onRetry}>
              <RefreshCw className="size-4" />
              Retry
            </Button>
          </>
        ) : loading ? (
          <span className="text-muted-foreground">Loading…</span>
        ) : !load ? (
          <span className="min-w-0 truncate text-muted-foreground">Not started, or not tracked for this connection</span>
        ) : (
          <>
            <StatusBadge kind={statusKind(load.status)} label={humanizeStatus(load.status)} size="sm" />
            <span className="num min-w-0 truncate text-muted-foreground max-sm:hidden">
              {formatNumber(load.records_inserted)} rows
              {load.duration != null ? ` · ${formatDuration(load.duration)}` : ""}
              {load.started_at ? (
                <>
                  {" · started "}
                  <RelativeTime date={load.started_at} />
                </>
              ) : null}
            </span>
            <span className="ml-auto">
              <FooterAction onClick={() => setOpen(true)}>Details</FooterAction>
            </span>
          </>
        )}
      </div>
      <Drawer open={open && !!load} onClose={() => setOpen(false)} title="First load">
        {load && <LoadTables load={load} />}
      </Drawer>
    </>
  );
}
