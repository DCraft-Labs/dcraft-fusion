import { useState, type ReactNode } from "react";
import { AgeBar } from "@/components/charts/age";
import { formatAge } from "@/components/charts/format";
import { OpCounts } from "@/components/charts/change-tape";
import { FooterAction, Panel, PanelNote, Segments, TABLE, TD, TH } from "@/components/charts/panel";
import { useSidePanels } from "@/components/charts/side-panels";
import { ErrorState } from "@/components/ui/error-state";
import { Progress } from "@/components/ui/progress";
import { SkeletonText } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { humanizeStatus, statusKind, type StatusKind } from "@/lib/status";
import { cn, formatCompact, formatDuration, formatNumber } from "@/lib/utils";
import { CommitLog } from "./CommitLog";
import type { FirstLoad } from "./CommitsTab";
import { Drawer } from "./Drawer";
import { EventList, type EventItem } from "./EventList";
import { findTable, secondsSince, type Activity, type ActivityCommit } from "./live-data";
import { isLoadRunning } from "./labels";
import { tableOf, type LoadProgress, type StreamRecord } from "@/lib/records";

/** Rows rendered in the overview; the Streams tab pages through the rest. */
const MAX_ROWS = 200;

interface OverviewProps {
  kind: StatusKind;
  streams: { data: StreamRecord[] | undefined; failed: boolean; error: unknown; retry: () => void; retrying: boolean };
  total: number;
  activity?: Activity;
  activityNote?: string;
  /** Per-table rows of the initial-load run. */
  loadTables: FirstLoad["tables"];
  loadProgress: LoadProgress | undefined;
  events: { items: EventItem[] | null | undefined; failed: boolean; error: unknown; retry: () => void; retrying: boolean };
  now: number;
  onOpenCommit: (c: ActivityCommit) => void;
  onTab: (tab: string) => void;
}

function TablesPanel({ kind, streams, total, activity, activityNote, loadTables, now, onTab, className }: OverviewProps & { className: string }) {
  const rows = (streams.data ?? []).slice(0, MAX_ROWS);
  const count = streams.data ? streams.data.length : total || undefined;
  return (
    <Panel
      title="Tables"
      count={count != null ? formatNumber(count) : undefined}
      className={className}
      footer={
        <>
          <span className="min-w-0 truncate" title={activity ? undefined : activityNote}>
            {(streams.data?.length ?? 0) > MAX_ROWS
              ? `First ${MAX_ROWS} of ${formatNumber(streams.data!.length)}`
              : activity
                ? "Data age = time since the table's last commit"
                : "Data age: not reported"}
          </span>
          <FooterAction onClick={() => onTab("streams")}>Tables</FooterAction>
        </>
      }
    >
      {streams.failed ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load tables" error={streams.error} onRetry={streams.retry} retrying={streams.retrying} />
      ) : !streams.data ? (
        <SkeletonText lines={4} className="p-4" />
      ) : rows.length === 0 ? (
        <PanelNote>No tables chosen.</PanelNote>
      ) : (
        <table className={TABLE}>
          <caption className="sr-only">Tables replicated by this connection</caption>
          <thead>
            <tr>
              <th className={TH}>Table → destination</th>
              <th className={`${TH} w-32 @max-[420px]:w-24`}>Data age</th>
              <th className={`${TH} w-40 @max-[520px]:hidden`}>{activity ? "Last hour" : "Initial load"}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((s) => {
              const schema = s.source_schema_name;
              const table = tableOf(s);
              const live = findTable(activity?.tables, schema, table);
              const run = loadTables.find((t) => t.table_name === table || t.table_name === `${schema}.${table}`);
              const age = secondsSince(live?.last_commit_at, now);
              const dest = live?.destination_table ?? s.destination_table_name ?? table;
              const runStatus = run ? statusKind(run.status) : null;
              return (
                <tr key={s.stream_id ?? `${schema}.${table}`}>
                  <td className={TD}>
                    <div className="truncate font-mono text-ui" title={schema ? `${schema}.${table}` : table}>
                      {table}
                      {s.is_enabled === false && <span className="ml-1.5 font-sans text-xs text-muted-foreground">disabled</span>}
                    </div>
                    <div className="truncate text-xs text-faint" title={dest}>
                      <span className="font-mono">{dest}</span>
                    </div>
                  </td>
                  <td className={TD}>
                    {age != null ? (
                      <span className="flex items-center gap-2">
                        <span className="num min-w-12 whitespace-nowrap font-semibold">{formatAge(age)}</span>
                        <AgeBar seconds={age} kind={kind} className="w-12 shrink-0 @max-[420px]:hidden" />
                      </span>
                    ) : runStatus === "failed" ? (
                      <span className="text-[var(--status-failed)]">load failed</span>
                    ) : (
                      <span className="block truncate text-xs text-faint" title={activityNote}>
                        {activity ? "no commit reported" : "not reported"}
                      </span>
                    )}
                  </td>
                  <td className={`${TD} truncate whitespace-nowrap @max-[520px]:hidden`}>
                    {activity ? (
                      live ? (
                        <OpCounts inserts={live.inserts_1h} updates={live.updates_1h} deletes={live.deletes_1h} />
                      ) : (
                        <span className="text-faint">—</span>
                      )
                    ) : run ? (
                      <span className={cn("num text-xs", runStatus === "failed" && "text-[var(--status-failed)]")} title={run.error ?? undefined}>
                        {humanizeStatus(run.status)} · {formatCompact(run.rows_inserted ?? 0)} rows
                      </span>
                    ) : (
                      <span className="text-xs text-faint">not reported</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </Panel>
  );
}

function LoadPanel({ progress, actions, className }: { progress: LoadProgress; actions: ReactNode; className: string }) {
  const partitions = Array.isArray(progress.partitions) ? progress.partitions : [];
  const facts: Array<[string, string]> = [
    ["Rows written", formatNumber(progress.rows_written ?? 0)],
    ["Estimated", progress.rows_estimated != null ? formatNumber(progress.rows_estimated) : "not reported"],
    ["ETA", progress.eta_seconds != null ? formatDuration(progress.eta_seconds) : "not reported"],
    ["Throughput", progress.throughput_rows_per_sec != null ? `${formatCompact(progress.throughput_rows_per_sec)} rows/s` : "not reported"],
  ];
  return (
    <Panel
      title="Initial load"
      count={progress.progress_pct != null ? `${Math.round(progress.progress_pct)}%` : humanizeStatus(progress.phase)}
      actions={actions ?? <StatusBadge kind="initial" label="Running" size="sm" />}
      className={className}
    >
      <div className="space-y-3 px-4 pb-3">
        <Progress value={progress.progress_pct} tone="initial" size="md" label="Initial load progress" />
        <dl className="grid grid-cols-2 gap-2 text-ui @min-[420px]:grid-cols-4">
          {facts.map(([k, v]) => (
            <div key={k} className="min-w-0">
              <dt className="type-label">{k}</dt>
              <dd className="num truncate font-semibold" title={v}>
                {v}
              </dd>
            </div>
          ))}
        </dl>
        {partitions.length > 0 && (
          <ul className="space-y-1.5 border-t border-border-subtle pt-2" aria-label="Partitions">
            {partitions.map((p) => (
              <li key={p.chunk_seq} className="flex items-center gap-2.5 text-xs">
                <span className="num w-8 shrink-0 font-mono text-muted-foreground">#{p.chunk_seq}</span>
                <Progress
                  value={p.progress_pct}
                  tone={p.status === "failed" ? "failed" : p.status === "completed" ? "healthy" : "initial"}
                  size="sm"
                  label={`Partition ${p.chunk_seq}`}
                  className="min-w-0 flex-1"
                />
                <span className="num shrink-0 text-right text-muted-foreground @max-[420px]:hidden">
                  {formatNumber(p.rows_written ?? 0)}
                  {p.rows_estimated != null ? ` / ${formatNumber(p.rows_estimated)}` : ""}
                </span>
                <StatusBadge kind={statusKind(p.status)} label={humanizeStatus(p.status)} size="sm" variant="plain" />
              </li>
            ))}
          </ul>
        )}
      </div>
    </Panel>
  );
}

export function OverviewTab(props: OverviewProps) {
  const { activity, activityNote, loadProgress, events, onOpenCommit, onTab } = props;
  const [segment, setSegment] = useState<"tables" | "commits" | "events">("tables");
  const [allEvents, setAllEvents] = useState(false);
  const side = useSidePanels(["commits", "events"], [isLoadRunning(loadProgress?.phase) ? "Load" : "Commits", "Events"]);
  const loading = isLoadRunning(loadProgress?.phase);
  const show = (s: typeof segment) => cn(segment !== s && "max-lg:hidden");
  const items = events.items;

  return (
    <>
      <Segments
        label="Overview panels"
        value={segment}
        onChange={setSegment}
        options={[["tables", "Tables"], ["commits", loading ? "Initial load" : "Commits"], ["events", "Events"]]}
      />
      <div className="grid min-h-0 flex-1 grid-cols-1 grid-rows-[minmax(0,1fr)] gap-3 lg:grid-cols-[minmax(0,1.25fr)_minmax(0,1fr)]">
        <TablesPanel {...props} className={show("tables")} />
        <div className={side.column}>
          {loading && loadProgress ? (
            <LoadPanel progress={loadProgress} actions={side.toggle} className={cn(show("commits"), side.hidden("commits"))} />
          ) : (
            <Panel
              title="Recent commits"
              count={activity?.commits.length || undefined}
              className={cn(show("commits"), side.hidden("commits"))}
              actions={side.toggle}
              footer={
                <>
                  <span className="min-w-0 truncate">{activity?.commits.length ? "Open a commit for its tables" : "From the writer"}</span>
                  <FooterAction onClick={() => onTab("commits")}>All commits</FooterAction>
                </>
              }
            >
              <CommitLog commits={activity?.commits ?? []} note={activityNote} onOpen={onOpenCommit} />
            </Panel>
          )}
          <Panel
            title="Events of this connection"
            count={items?.length || undefined}
            className={cn(show("events"), side.hidden("events"))}
            actions={side.toggle}
            footer={
              <>
                <span>Newest first</span>
                {!!items?.length && <FooterAction onClick={() => setAllEvents(true)}>View all</FooterAction>}
              </>
            }
          >
            {events.failed ? (
              <ErrorState variant="plain" size="sm" title="Couldn't load the events" error={events.error} onRetry={events.retry} retrying={events.retrying} />
            ) : items === undefined ? (
              <SkeletonText lines={3} className="p-4" />
            ) : items === null ? (
              <PanelNote>Not reported by this server.</PanelNote>
            ) : items.length === 0 ? (
              <PanelNote>No events recorded.</PanelNote>
            ) : (
              <EventList items={items} />
            )}
          </Panel>
        </div>
      </div>
      <Drawer open={allEvents} onClose={() => setAllEvents(false)} title="Events of this connection">
        <div className="-mx-4">
          <EventList items={items ?? []} wrap />
        </div>
      </Drawer>
    </>
  );
}
