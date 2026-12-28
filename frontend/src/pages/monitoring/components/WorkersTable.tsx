import { CircleAlert, Cpu, ScrollText } from "lucide-react";
import { Button } from "@/components/ui/button";
import { ConnectorIcon } from "@/components/ui/connector-icon";
import { CONNECTOR_LABEL, connectorKind } from "@/components/ui/connector-kind";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { statusKind } from "@/lib/status";
import { formatNumber } from "@/lib/utils";
import { isStale, type WorkerHeartbeat } from "./live";

interface WorkersTableProps {
  workers: WorkerHeartbeat[] | undefined;
  loading?: boolean;
  /** Set when the request failed. */
  error?: unknown;
  onRetry?: () => void;
  /** Open this worker's logs (pod name or worker id). */
  onLogs?: (target: string) => void;
  variant?: "panel" | "bare";
}

function engineOf(w: WorkerHeartbeat) {
  const kind = connectorKind(w.worker_id);
  return kind === "generic" ? null : kind;
}

function WorkerStatus({ w }: { w: WorkerHeartbeat }) {
  if (isStale(w)) return <StatusBadge kind="degraded" label="Stale" variant="dot" />;
  const kind = statusKind(w.status);
  return (
    <StatusBadge
      kind={kind}
      label={w.status ? w.status.charAt(0).toUpperCase() + w.status.slice(1) : undefined}
      variant="dot"
      pulse={kind === "healthy"}
    />
  );
}

/** Worker heartbeats: who is alive, how recently, and whether it is erroring. */
export function WorkersTable({ workers, loading, error, onRetry, onLogs, variant = "panel" }: WorkersTableProps) {

  const columns: DataTableColumn<WorkerHeartbeat>[] = [
    {
      id: "worker",
      header: "Worker",
      mobile: "primary",
      sortable: true,
      sortValue: (w) => w.worker_id,
      cell: (w) => (
        <span className="flex min-w-0 items-center gap-2.5">
          {engineOf(w) ? (
            <ConnectorIcon type={w.worker_id} size={16} label={CONNECTOR_LABEL[engineOf(w)!]} />
          ) : (
            <Cpu className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
          )}
          <span className="min-w-0 truncate font-mono text-xs text-foreground" title={w.worker_id}>
            {w.worker_id}
          </span>
        </span>
      ),
    },
    {
      id: "status",
      header: "Status",
      mobile: "status",
      width: "120px",
      sortable: true,
      sortValue: (w) => (isStale(w) ? 1 : 0),
      cell: (w) => <WorkerStatus w={w} />,
    },
    {
      id: "heartbeat",
      header: "Last heartbeat",
      mobileLabel: "Heartbeat",
      sortable: true,
      sortValue: (w) => (w.last_heartbeat_at ? new Date(w.last_heartbeat_at) : null),
      cell: (w) => <RelativeTime date={w.last_heartbeat_at} className="text-muted-foreground" />,
    },
    {
      id: "role",
      header: "Role",
      hideBelow: "lg",
      mobile: "hidden",
      cell: (w) => <span className="text-muted-foreground">{w.worker_type ?? "Worker"}</span>,
    },
    {
      id: "events",
      header: "Events",
      numeric: true,
      sortable: true,
      sortValue: (w) => w.events_processed ?? 0,
      cell: (w) => (w.events_processed ? formatNumber(w.events_processed) : <span className="text-faint">—</span>),
    },
    {
      id: "errors",
      header: "Errors",
      numeric: true,
      sortable: true,
      sortValue: (w) => w.errors_count ?? 0,
      cell: (w) =>
        (w.errors_count ?? 0) > 0 ? (
          <span className="inline-flex items-center gap-1 font-medium text-[var(--status-failed)]">
            <CircleAlert className="size-3.5" aria-hidden="true" />
            {formatNumber(w.errors_count)}
          </span>
        ) : (
          <span className="text-faint">—</span>
        ),
    },
  ];

  columns.push({
    id: "last_error",
    header: "Last error",
    hideBelow: "xl",
    mobile: "hidden",
    cell: (w) =>
      w.last_error ? (
        <span className="block max-w-[260px] truncate text-[var(--status-failed)]" title={w.last_error}>
          {w.last_error}
        </span>
      ) : (
        <span className="text-faint">None</span>
      ),
  });

  return (
    <DataTable
      data={workers}
      columns={columns}
      rowKey={(w) => w.heartbeat_id}
      loading={loading}
      error={error}
      onRetry={onRetry}
      variant={variant}
      caption="Capture workers"
      defaultSort={{ id: "status", desc: true }}
      rowActions={
        onLogs
          ? (w) => (
              <Button variant="ghost" size="sm" onClick={() => onLogs(w.pod_name || w.worker_id)} aria-label={`Logs for ${w.worker_id}`}>
                <ScrollText />
                <span className="hidden sm:inline">Logs</span>
              </Button>
            )
          : undefined
      }
      empty={
        <EmptyState
          variant="plain"
          size="sm"
          icon={<Cpu />}
          title="No workers have reported in"
          description="Capture workers send a heartbeat every few seconds once they start. If a connection is active and nothing appears here, check the worker pods."
        />
      }
    />
  );
}
