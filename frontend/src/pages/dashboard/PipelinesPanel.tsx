import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { ArrowDown, ArrowUp } from "lucide-react";
import { ChangeTape, OpCounts, OpLegend } from "@/components/charts/change-tape";
import { FooterAction, Panel, TABLE, TD, TH } from "@/components/charts/panel";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { formatLag, LAG_THRESHOLD_SECONDS, statusToken } from "@/lib/status";
import { cn, formatCompact, formatNumber } from "@/lib/utils";
import { severity, type PipelineRow } from "./model";

type SortKey = "name" | "events" | "lag" | "synced";
type Filter = "all" | "attention" | "healthy";

const lastSync = (r: PipelineRow) => r.stats?.last_sync_at ?? r.conn.last_sync_at;

const SORT: Record<SortKey, (r: PipelineRow) => string | number> = {
  name: (r) => r.conn.connection_name.toLowerCase(),
  events: (r) => r.stats?.events_per_hour ?? -1,
  lag: (r) => r.stats?.lag_seconds ?? Number.POSITIVE_INFINITY,
  synced: (r) => (lastSync(r) ? Date.parse(lastSync(r)!) : 0),
};

const paused = "bg-[repeating-linear-gradient(90deg,transparent_0_5px,var(--surface-3)_5px_7px)]";

function Changes({ row, peak }: { row: PipelineRow; peak: number }) {
  const minutes = row.activity?.minutes ?? [];
  const sums = minutes.reduce((a, m) => ({ i: a.i + m.inserts, u: a.u + m.updates, d: a.d + m.deletes }), { i: 0, u: 0, d: 0 });
  const eph = row.stats?.events_per_hour ?? 0;
  const rate = eph > 0 ? `${formatCompact(eph)}/hr` : null;

  if (sums.i + sums.u + sums.d > 0) {
    return (
      <>
        <ChangeTape minutes={minutes} peak={peak} scale="sqrt" className="h-6" />
        <div className="flex min-w-0 gap-2 overflow-hidden text-xs">
          <OpCounts inserts={sums.i} updates={sums.u} deletes={sums.d} />
          {rate && <span className="num truncate text-faint">{rate}</span>}
        </div>
      </>
    );
  }
  if (row.health.label === "Initial load failed") return <div className="truncate text-xs text-[var(--status-failed)]">Nothing committed · initial load failed</div>;
  if (row.health.kind === "paused") return <div className={cn("truncate rounded-sm px-2 py-1.5 text-xs text-muted-foreground", paused)}>Paused</div>;
  if (row.activity) return <div className="truncate text-xs text-muted-foreground">No changes in the last 60 min</div>;
  return (
    <div className="min-w-0 text-xs">
      {rate && <div className="num truncate">{rate}</div>}
      <div className="truncate text-faint" title={row.activityNote}>
        activity not reported
      </div>
    </div>
  );
}

function Behind({ row }: { row: PipelineRow }) {
  const { stats, health, statsFailed } = row;
  const text = (s: string) => <div className="truncate text-xs text-muted-foreground" title={s}>{s}</div>;
  if (health.label === "Initial load failed") return text("Initial load failed");
  if (health.kind === "paused") {
    const n = stats?.lag_events;
    return text(n ? `Held · ${formatNumber(n)} waiting` : health.label);
  }
  if (health.kind === "draft" || health.kind === "failed") return text(health.label);
  if (health.kind === "initial") return text("Snapshot running");
  if (statsFailed) return text("Lag unavailable");
  if (!stats) return text("Checking…");
  const events = stats.lag_events;
  if (typeof stats.lag_seconds !== "number") return text(formatLag(stats, "Lag unknown"));
  const warn = health.kind === "lagging";
  const pct = Math.min(100, Math.max(3, (stats.lag_seconds / (LAG_THRESHOLD_SECONDS * 2)) * 100));
  return (
    <div className="min-w-0">
      <div className="relative h-1.5 rounded-full bg-surface-3" aria-hidden="true">
        <span
          className="absolute inset-y-0 left-0 rounded-full"
          style={{ width: `${pct}%`, background: `var(--status-${warn ? "lagging" : "healthy"})` }}
        />
        <span className="absolute -inset-y-[3px] left-1/2 border-l border-dashed border-faint" />
      </div>
      <div className="mt-1 truncate text-xs">
        <b className={cn("num font-semibold", warn && "text-[var(--status-lagging)]")}>{formatLag(stats)}</b>{" "}
        <span className="num text-muted-foreground">
          {typeof events === "number" ? `· ${formatCompact(events)} queued` : lastSync(row) ? <>· <RelativeTime date={lastSync(row)} /></> : null}
        </span>
      </div>
    </div>
  );
}

export function PipelinesPanel({
  rows,
  loading,
  total,
  summary,
  className,
}: {
  rows: PipelineRow[];
  loading: boolean;
  /** Connections in the workspace (rows may be capped). */
  total: number;
  summary: string;
  className?: string;
}) {
  const navigate = useNavigate();
  const [filter, setFilter] = useState<Filter>("all");
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean } | null>(null);

  const attention = rows.filter((r) => severity(r) < 5);
  const healthy = rows.filter((r) => r.health.kind === "healthy");
  const shown = [...(filter === "attention" ? attention : filter === "healthy" ? healthy : rows)].sort((a, b) => {
    if (!sort) return severity(a) - severity(b) || (b.stats?.events_per_hour ?? 0) - (a.stats?.events_per_hour ?? 0);
    const x = SORT[sort.key](a);
    const y = SORT[sort.key](b);
    const r = x === y ? 0 : x < y ? -1 : 1;
    return sort.desc ? -r : r;
  });
  const peak = Math.max(1, ...rows.flatMap((r) => r.activity?.minutes.map((m) => m.inserts + m.updates + m.deletes) ?? []));
  const hasTape = rows.some((r) => r.activity);

  const header = (key: SortKey, label: string, cls: string) => (
    <th className={cn(TH, cls)} aria-sort={sort?.key === key ? (sort.desc ? "descending" : "ascending") : "none"}>
      <button
        type="button"
        className="inline-flex max-w-full items-center gap-1 hover:text-foreground"
        onClick={() => setSort(sort?.key !== key ? { key, desc: false } : !sort.desc ? { key, desc: true } : null)}
      >
        <span className="truncate">{label}</span>
        {sort?.key === key && (sort.desc ? <ArrowDown className="size-3" /> : <ArrowUp className="size-3" />)}
      </button>
    </th>
  );

  return (
    <Panel
      title="Connections"
      count={<span title={summary}>{summary}</span>}
      className={className}
      actions={
        <>
          <div role="group" aria-label="Filter pipelines" className="flex gap-0.5">
            {([["all", "All"], ["attention", loading ? "Attention" : `Attention ${attention.length}`], ["healthy", "Healthy"]] as const).map(([key, label]) => (
              <button
                key={key}
                type="button"
                aria-pressed={filter === key}
                onClick={() => setFilter(key)}
                className={cn(
                  "h-7 whitespace-nowrap rounded-md border px-2 text-xs font-medium @max-[420px]:px-1.5",
                  filter === key ? "border-border-strong text-foreground" : "border-transparent text-muted-foreground hover:text-foreground",
                )}
              >
                {label}
              </button>
            ))}
          </div>
          {hasTape && <OpLegend className="@max-[860px]:hidden" />}
        </>
      }
      footer={
        <>
          <span className="num min-w-0 truncate">
            {loading ? "Loading connections…" : `${shown.length} of ${total} connection${total === 1 ? "" : "s"}${sort ? "" : " · problems first"}`}
          </span>
          <FooterAction to="/connections">All connections</FooterAction>
        </>
      }
    >
      <table className={TABLE}>
        <caption className="sr-only">Pipelines</caption>
        <thead>
          <tr>
            {header("name", "Connection", "w-[38%] @max-[430px]:w-[48%]")}
            {header("events", hasTape ? "Changes, 60 min" : "Events / hr", "@max-[430px]:hidden")}
            {header("lag", "Behind source", "w-40 @max-[430px]:w-auto")}
            {header("synced", "Last write", "w-24 @max-[760px]:hidden")}
          </tr>
        </thead>
        <tbody>
          {loading
            ? Array.from({ length: 4 }).map((_, i) => (
                <tr key={i}>
                  <td className={TD} colSpan={4}>
                    <Skeleton className="my-2 h-4 w-3/5" />
                  </td>
                </tr>
              ))
            : shown.map((r) => {
                const source = r.conn.source?.source_name ?? "Source";
                const path = `${source} → ${r.conn.destination?.destination_name ?? "Destination"}${
                  r.transforms ? ` · ${r.transforms} transform${r.transforms === 1 ? "" : "s"}` : ""
                }`;
                return (
                  <tr
                    key={r.conn.connection_id}
                    className="cursor-pointer hover:bg-surface-3"
                    onClick={(e) => !(e.target as HTMLElement).closest("a") && navigate(`/connections/${r.conn.connection_id}`)}
                  >
                    <td className={TD}>
                      <Link
                        to={`/connections/${r.conn.connection_id}`}
                        className="flex min-w-0 items-center gap-1.5 font-medium"
                        title={`${r.conn.connection_name} · ${r.health.label}`}
                      >
                        <span className="size-2 shrink-0 rounded-full" style={{ background: `var(--status-${statusToken(r.health.kind)})` }} aria-hidden="true" />
                        <span className="truncate">{r.conn.connection_name}</span>
                        <span className="sr-only">{r.health.label}</span>
                      </Link>
                      <div className="flex min-w-0 items-center gap-1 text-xs text-muted-foreground" title={path}>
                        <SystemIcon type={r.conn.source?.connector_type} category="source" size={12} framed={false} />
                        <span className="truncate">{path}</span>
                      </div>
                    </td>
                    <td className={cn(TD, "@max-[430px]:hidden")}>
                      <Changes row={r} peak={peak} />
                    </td>
                    <td className={TD}>
                      <Behind row={r} />
                    </td>
                    <td className={cn(TD, "truncate whitespace-nowrap text-xs text-muted-foreground @max-[760px]:hidden")}>
                      <RelativeTime date={lastSync(r)} fallback="—" />
                    </td>
                  </tr>
                );
              })}
          {!loading && shown.length === 0 && (
            <tr>
              <td className={cn(TD, "text-muted-foreground")} colSpan={4}>
                No {filter === "healthy" ? "healthy connections" : "connections need attention"}.
              </td>
            </tr>
          )}
        </tbody>
      </table>
    </Panel>
  );
}
