import { useState } from "react";
import { AgeSawtooth } from "@/components/charts/age";
import { ChangeTape, OpCounts, OpLegend } from "@/components/charts/change-tape";
import { Panel, PanelNote, Segments } from "@/components/charts/panel";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { humanizeStatus, statusKind } from "@/lib/status";
import { cn, formatDuration } from "@/lib/utils";
import type { WorkerHeartbeat } from "@/pages/monitoring/components/live";
import { secondsSince, type Activity } from "./live-data";


interface HealthProps {
  activity?: Activity;
  activityNote?: string;
  workers: WorkerHeartbeat[];
  workersFailed: boolean;
  now: number;
}

export function HealthTab({ activity, activityNote, workers, workersFailed, now }: HealthProps) {
  const [segment, setSegment] = useState<"changes" | "age" | "worker">("changes");
  const show = (s: typeof segment) => cn(segment !== s && "max-lg:hidden");

  const minutes = activity?.minutes ?? [];
  const sums = minutes.reduce((a, m) => ({ i: a.i + m.inserts, u: a.u + m.updates, d: a.d + m.deletes }), { i: 0, u: 0, d: 0 });
  const quiet = secondsSince(activity?.updated_at, now);
  const commitTimes = (activity?.commits ?? []).map((c) => Date.parse(c.at));

  return (
    <>
      <Segments label="Health panels" value={segment} onChange={setSegment} options={[["changes", "Changes"], ["age", "Data age"], ["worker", "Worker"]]} />
      <div className="grid min-h-0 flex-1 grid-cols-1 grid-rows-[minmax(0,1fr)] gap-3 lg:grid-rows-[minmax(0,0.85fr)_minmax(0,1fr)]">
        <Panel
          title="Changes, last 60 min"
          actions={activity ? <OpLegend className="@max-[480px]:hidden" /> : undefined}
          className={show("changes")}
          bodyClassName="flex flex-col"
          footer={
            activity ? (
              <>
                <OpCounts inserts={sums.i} updates={sums.u} deletes={sums.d} />
                {quiet != null && quiet > 60 && (
                  <span className="min-w-0 truncate text-[var(--status-lagging)]">writer last reported {formatDuration(Math.round(quiet))} ago</span>
                )}
              </>
            ) : undefined
          }
        >
          {sums.i + sums.u + sums.d > 0 ? (
            <ChangeTape minutes={minutes} className="min-h-0 flex-1 px-4 pb-1" />
          ) : (
            <PanelNote>{activity ? "No changes in the last 60 minutes." : activityNote}</PanelNote>
          )}
        </Panel>
        <div className="grid min-h-0 grid-cols-[minmax(0,1.25fr)_minmax(0,1fr)] gap-3 max-lg:contents">
          <Panel title="Data age" count="time since last commit" className={show("age")} bodyClassName="flex flex-col">
            {commitTimes.length > 0 ? (
              <AgeSawtooth commitTimes={commitTimes} now={now} />
            ) : (
              <PanelNote>{activity ? "No commits reported yet." : activityNote}</PanelNote>
            )}
          </Panel>
          <Panel title="Capture workers" count={workers.length || undefined} className={show("worker")}>
            {workersFailed ? (
              <PanelNote>Couldn't load worker heartbeats.</PanelNote>
            ) : workers.length === 0 ? (
              <PanelNote>No capture worker has reported.</PanelNote>
            ) : (
              <ul className="divide-y divide-border-subtle border-t border-border-subtle">
                <li className="px-4 py-2 text-xs text-muted-foreground">Workers do not say which connections they read for.</li>
                {workers.map((w) => (
                  <li key={w.heartbeat_id} className="px-4 py-2 text-ui">
                    <div className="flex min-w-0 items-center gap-2">
                      <span className="min-w-0 flex-1 truncate font-mono text-xs" title={w.worker_id}>
                        {w.worker_id}
                      </span>
                      <StatusBadge kind={statusKind(w.status)} label={humanizeStatus(w.status)} size="sm" />
                    </div>
                    <div className="truncate text-xs text-muted-foreground">
                      Heartbeat <RelativeTime date={w.last_heartbeat_at} />
                    </div>
                    {w.last_error && <div className="line-clamp-2 text-xs text-[var(--status-failed)]" title={w.last_error}>{w.last_error}</div>}
                  </li>
                ))}
              </ul>
            )}
          </Panel>
        </div>
      </div>
    </>
  );
}
