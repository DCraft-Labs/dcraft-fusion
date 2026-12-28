import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { AlertTriangle, ArrowRight, Download, PanelRightOpen, Pause, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { formatRelative } from "@/lib/relative";
import { cn, formatCompact, formatNumber } from "@/lib/utils";
import { formatLag, type StatusKind } from "@/lib/status";
import { isStale, type WorkerHeartbeat } from "@/pages/monitoring/components/live";
import type { LiveStats } from "./live-data";
import { isLoadRunning } from "./labels";
import type { ConnectionRecord, LoadProgress } from "@/lib/records";

export interface Issue {
  id: string;
  tone: "failed" | "degraded" | "lagging" | "paused" | "healthy";
  title: string;
  text: string;
  action?: { label: string; onClick: () => void; loading?: boolean };
  onDismiss?: () => void;
}

/** One line in the band's header: banners never add a block above the content. */
function Callout({ issue, more, onDetails }: { issue: Issue; more: number; onDetails: () => void }) {
  const Icon = issue.tone === "paused" ? Pause : AlertTriangle;
  return (
    <div
      role={issue.tone === "failed" ? "alert" : "status"}
      className="flex h-8 min-w-0 flex-1 basis-64 items-center gap-2 rounded-md border pl-2.5 pr-1 text-ui @max-[640px]:basis-full"
      style={{
        color: `var(--status-${issue.tone})`,
        borderColor: `var(--status-${issue.tone}-line)`,
        background: `var(--status-${issue.tone}-soft)`,
      }}
    >
      <Icon className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="min-w-0 flex-1 truncate" title={`${issue.title}: ${issue.text}`}>
        <b className="font-semibold">{issue.title}</b> · {issue.text}
      </span>
      {issue.action && (
        <Button size="sm" variant="ghost" className="h-6 px-2 text-current" loading={issue.action.loading} onClick={issue.action.onClick}>
          {issue.action.label}
        </Button>
      )}
      <Button size="sm" variant="ghost" className="h-6 px-2 text-current" onClick={onDetails}>
        {more > 0 ? `+${more}` : <span className="@max-[640px]:sr-only">Details</span>}
        <PanelRightOpen />
      </Button>
      {issue.onDismiss && (
        <Button size="icon" variant="ghost" className="size-6 text-current" aria-label="Dismiss" onClick={issue.onDismiss}>
          <X />
        </Button>
      )}
    </div>
  );
}

type StageState = "ok" | "warn" | "fail" | "pause" | "load" | "unknown";

interface Stage {
  name: string;
  sub: string;
  value: string;
  state: StageState;
  href?: string;
}

const STAGE_COLOR: Record<StageState, string> = {
  ok: "var(--status-healthy)",
  warn: "var(--status-lagging)",
  fail: "var(--status-failed)",
  pause: "var(--status-paused)",
  load: "var(--status-initial)",
  unknown: "var(--border-strong)",
};

export interface PositionProps {
  connection: ConnectionRecord;
  kind: StatusKind;
  stats: LiveStats | undefined;
  statsFailed: boolean;
  statsLoading: boolean;
  captureStopped: boolean;
  worker: WorkerHeartbeat | undefined;
  workersFailed: boolean;
  loadProgress: LoadProgress | undefined;
  now: number;
  issues: Issue[];
  onDetails: () => void;
}

function connectionNames(connection: ConnectionRecord) {
  return {
    source: connection.source?.source_name ?? connection.source_id,
    destination: connection.destination?.destination_name ?? connection.destination_id,
  };
}

function loadFailedPhase(phase: string | undefined, stats: LiveStats | undefined) {
  return phase === "failed" || !!stats?.initial_load_failed;
}

function summary({ connection, kind, stats, statsFailed, statsLoading, captureStopped, loadProgress }: PositionProps): ReactNode {
  const raw = (connection.status ?? "").toLowerCase();
  const phase = loadProgress?.phase;
  if (raw === "draft" || raw === "inactive") return "Not copying until activated";
  if (raw === "completed") return "Copied once · changes since then are not followed";
  if (kind === "paused") return "Paused · changes wait at the source";
  if (captureStopped) return <span className="text-[var(--status-failed)]">Copying stopped</span>;
  // before the generic failure: a failed initial load also has kind "failed"
  if (loadFailedPhase(phase, stats)) return <span className="text-[var(--status-failed)]">Initial load failed</span>;
  if (kind === "failed") return <span className="text-[var(--status-failed)]">Connection failed</span>;
  if (isLoadRunning(phase))
    return loadProgress?.progress_pct != null ? `Initial load ${Math.round(loadProgress.progress_pct)}%` : "Initial load running";
  if (statsFailed) return "Lag unavailable";
  if (!stats) return statsLoading ? "Checking lag…" : "Lag unknown";
  const events = typeof stats.lag_events === "number" ? stats.lag_events : null;
  if (typeof stats.lag_seconds === "number") {
    return (
      <>
        <b className="num">{formatLag(stats)}</b> behind
        {events != null && (
          <>
            {" "}
            · <span className="num">{formatNumber(events)}</span> event{events === 1 ? "" : "s"}
          </>
        )}
      </>
    );
  }
  if (events != null) return events > 0 ? formatLag(stats) : "< 1 s behind";
  return "Lag unknown";
}

function stages({ connection, kind, stats, statsFailed, captureStopped, worker, workersFailed, loadProgress, now }: PositionProps): Stage[] {
  const names = connectionNames(connection);
  const phase = loadProgress?.phase;
  const failedLoad = loadFailedPhase(phase, stats);
  const loading = isLoadRunning(phase);
  const paused = kind === "paused";
  const lagging = kind === "lagging";
  const missing = statsFailed ? "unavailable" : "not reported";
  const eph = stats?.events_per_hour ?? 0;
  const beat = worker?.last_heartbeat_at ? formatRelative(new Date(worker.last_heartbeat_at), now) : null;

  const source: Stage = {
    name: "Source",
    sub: names.source,
    value: "position not reported",
    state: (kind === "healthy" || lagging) && eph > 0 ? "ok" : "unknown",
    href: `/sources/${connection.source_id}`,
  };

  const capture: Stage = {
    name: "Capture",
    sub: worker?.worker_id ?? (workersFailed ? "workers unavailable" : "no heartbeat reported"),
    value:
      [eph > 0 ? `${formatCompact(eph)}/hr` : null, beat ? `beat ${beat}` : null].filter(Boolean).join(" · ") || missing,
    state: paused
      ? "pause"
      : captureStopped
        ? "fail"
        : !worker
          ? "unknown"
          : /fail|error/i.test(worker.status ?? "")
            ? "fail"
            : isStale(worker, now)
              ? "warn"
              : "ok",
  };

  const waiting = stats?.lag_events;
  const queue: Stage = {
    name: "Queue",
    sub: "Redis stream",
    value: typeof waiting === "number" ? `${formatNumber(waiting)} waiting` : missing,
    state: typeof waiting !== "number" || paused ? "unknown" : "ok",
  };

  const lastCommit = stats?.last_commit_at ?? stats?.last_sync_at;
  const last = lastCommit ? `last ${formatRelative(new Date(lastCommit), now)}` : null;
  const chunks = Array.isArray(loadProgress?.partitions) ? loadProgress.partitions : [];
  const badChunk = chunks.find((p) => p.status === "failed" || p.status === "error");
  const sinkErrors = stats?.sink_errors ?? 0;
  const commit: Stage = {
    name: failedLoad || loading ? "Write" : "Commit",
    sub: failedLoad || loading ? "initial load" : "writer",
    value: failedLoad
      ? badChunk
        ? `chunk ${badChunk.chunk_seq} failed`
        : "failed"
      : loading
        ? `${formatCompact(loadProgress?.rows_written ?? 0)} rows written`
        : [last, sinkErrors > 0 ? `${formatCompact(sinkErrors)} errors` : null].filter(Boolean).join(" · ") || missing,
    state: failedLoad ? "fail" : loading ? "load" : lagging ? "warn" : paused ? "unknown" : last ? "ok" : "unknown",
  };

  // A zero here can also mean "never counted", so only a real count is shown.
  const rows = stats?.total_rows_synced ?? 0;
  const landed: Stage = {
    name: "Destination",
    sub: names.destination,
    value: rows > 0 ? `${formatCompact(rows)} changes applied` : missing,
    state: !failedLoad && rows > 0 ? "ok" : "unknown",
    href: `/destinations/${connection.destination_id}`,
  };

  return [source, capture, queue, commit, landed];
}

/** Pipeline position: where the data is, stage by stage, with the lag and any problem on one header row. */
export function PipelinePosition(props: PositionProps) {
  const { connection, issues, onDetails } = props;
  const list = stages(props);
  const flagged = list.findIndex((s) => s.state === "fail" || s.state === "warn" || s.state === "pause");
  const connected = (s: StageState) => s === "ok" || s === "warn" || s === "load";

  return (
    <section
      aria-label="Where the changes are"
      className="@container shrink-0 rounded-lg border border-border bg-card px-4 py-2.5 [@media(max-height:700px)]:py-1.5"
    >
      <div className="mb-2 flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5 [@media(max-height:700px)]:mb-1">
        <h2 className="whitespace-nowrap text-sm font-semibold @max-[640px]:sr-only">Pipeline position</h2>
        <span className="flex items-center gap-1.5 @max-[640px]:hidden" aria-hidden="true">
          <SystemIcon type={connection.source?.connector_type} category="source" size={14} framed={false} />
          <ArrowRight className="size-3 text-faint" />
          <SystemIcon type={connection.destination?.connector_type ?? "iceberg"} category="destination" size={14} framed={false} />
        </span>
        <span className="min-w-0 text-ui">{summary(props)}</span>
        {issues.length > 0 && <Callout issue={issues[0]} more={issues.length - 1} onDetails={onDetails} />}
      </div>
      <ol className="grid grid-cols-5 gap-x-3 @max-[640px]:gap-x-1.5">
        {list.map((s, i) => (
          <li key={s.name} className="min-w-0">
            <div className="relative flex h-5 items-center" aria-hidden="true">
              <span
                className={cn(
                  "relative z-[1] flex size-[18px] shrink-0 items-center justify-center rounded-full border-2 bg-card",
                  i === flagged && "ring-4 ring-[color-mix(in_oklch,var(--stage)_20%,transparent)]",
                )}
                style={{ borderColor: STAGE_COLOR[s.state], color: STAGE_COLOR[s.state], ["--stage" as string]: STAGE_COLOR[s.state] }}
              >
                {s.state === "fail" && <X className="size-3" />}
                {s.state === "warn" && <AlertTriangle className="size-2.5" />}
                {s.state === "pause" && <Pause className="size-2.5" />}
                {s.state === "load" && <Download className="size-2.5" />}
              </span>
              {i < list.length - 1 && (
                <span
                  className="absolute -right-2 left-6 top-[9px] h-0.5"
                  style={{ background: connected(s.state) && connected(list[i + 1].state) ? "var(--accent)" : "var(--border-strong)" }}
                />
              )}
            </div>
            <div className="mt-0.5 truncate text-ui font-semibold @max-[640px]:text-xs">
              {s.name}
              <span className="sr-only">: {s.state === "ok" ? "ok" : s.state === "unknown" ? "no status" : s.state}</span>
            </div>
            <div className="truncate text-xs text-faint @max-[640px]:hidden [@media(max-height:700px)]:hidden" title={s.sub}>
              {s.href ? (
                <Link to={s.href} className="hover:text-foreground hover:underline">
                  {s.sub}
                </Link>
              ) : (
                s.sub
              )}
            </div>
            <div
              className={cn(
                "truncate font-mono text-xs text-muted-foreground",
                s.state === "fail" && "text-[var(--status-failed)]",
                s.state === "warn" && "text-[var(--status-lagging)]",
              )}
              title={`${s.sub} · ${s.value}`}
            >
              {s.value}
            </div>
          </li>
        ))}
      </ol>
    </section>
  );
}
