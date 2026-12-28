import { Link, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { ArrowUpRight, Database, RefreshCw } from "lucide-react";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { CopyableId } from "@/components/ui/copyable-id";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { FlowPath } from "@/components/ui/flow-path";
import { LiveDot } from "@/components/ui/live-dot";
import { MetricStrip, type Metric } from "@/components/ui/metric-strip";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { useCaptureStops } from "@/pages/connections/components/use-capture-stops";
import { connectionHealth, formatLag, isFlowing } from "@/lib/status";
import { loadFailed } from "@/lib/query-client";
import { DetailLoadError, ErrorState, StaleNotice } from "@/components/ui/error-state";
import { formatCompact, formatDuration, formatNumber, formatRate } from "@/lib/utils";
import { LiveChart, type LivePoint } from "./components/LiveChart";
import { LIVE_MS, useLiveSeries, useWorkers, type ConnectionStats } from "./components/live";

interface CheckpointItem {
  checkpoint_id: string;
  worker_id: string | null;
  binlog_file: string | null;
  binlog_position: number | null;
  lsn: string | null;
  resume_token: string | null;
  checkpoint_at: string;
}

interface ConnectionDetail {
  connection_id: string;
  connection_name: string;
  status: string;
  source?: { source_id?: string; source_name?: string; connector_type?: string } | null;
  destination?: { destination_id?: string; destination_name?: string; connector_type?: string } | null;
}

export function ConnectionHealthPage() {
  const { id } = useParams<{ id: string }>();

  const connQuery = useQuery<ConnectionDetail>({
    queryKey: ["connections", id],
    queryFn: () => api.get(`/connections/${id}`).then((r) => r.data),
    enabled: !!id,
  });
  const conn = connQuery.data;

  const statsQuery = useQuery<ConnectionStats>({
    queryKey: ["connections", id, "stats"],
    queryFn: () => api.get(`/connections/${id}/stats`).then((r) => r.data),
    enabled: !!id,
    refetchInterval: LIVE_MS,
  });

  const workersQuery = useWorkers();
  const heartbeat = workersQuery.data?.find((w) => w.connection_id === id)?.last_heartbeat_at;

  const checkpointsQuery = useQuery<CheckpointItem[]>({
    queryKey: ["monitoring", "connections", id, "checkpoints"],
    queryFn: () => api.get(`/monitoring/connections/${id}/checkpoints`).then((r) => r.data?.checkpoints ?? []),
    enabled: !!id,
    refetchInterval: 15000,
  });
  const checkpoints = checkpointsQuery.data ?? [];
  const cpFailed = loadFailed(checkpointsQuery);
  const cpLoading = checkpointsQuery.isLoading && !cpFailed;

  const statsFailed = statsQuery.isError || loadFailed(statsQuery);
  const statsLoading = statsQuery.isLoading && !statsFailed;
  const stats = statsFailed ? undefined : statsQuery.data;
  // The server reports a rate per hour; shown per second it matches the rest of the console.
  const eps = typeof stats?.events_per_hour === "number" ? stats.events_per_hour / 3600 : null;
  const lag = stats?.lag_seconds ?? null;
  const stamp = stats ? statsQuery.dataUpdatedAt : 0;
  // useLiveSeries appends once per stamp, so a fresh object each render is fine.
  const sample: LivePoint | null = stamp ? { t: stamp, eps, lag } : null;
  const livePoints = useLiveSeries(sample, stamp);

  const { data: stops } = useCaptureStops();
  const { kind, label } = conn
    ? connectionHealth(conn.status, { stats, statsFailed, captureStopped: stops?.has(conn.connection_id) })
    : { kind: "neutral" as const, label: undefined };

  const metrics: Metric[] = [
    {
      id: "lag",
      label: "Lag",
      value: formatLag(stats, statsFailed ? "Unavailable" : "Unknown"),
      hint: lag !== null && stats?.lag_events != null ? `${formatNumber(stats.lag_events)} events behind` : undefined,
      live: true,
    },
    {
      id: "eps",
      label: "Throughput",
      value: statsFailed ? "Unavailable" : formatRate(eps),
      live: true,
    },
    {
      id: "hour",
      label: "Events / hr",
      value: typeof stats?.events_per_hour === "number" ? formatCompact(stats.events_per_hour) : statsFailed ? "Unavailable" : "—",
    },
    {
      id: "rows",
      label: "Changes applied",
      value: typeof stats?.total_rows_synced === "number" ? formatCompact(stats.total_rows_synced) : statsFailed ? "Unavailable" : "—",
      hint: stats?.last_sync_at ? <>Last commit <RelativeTime date={stats.last_sync_at} /></> : stats ? "No commit reported" : undefined,
    },
  ];

  const checkpointColumns: DataTableColumn<CheckpointItem>[] = [
    {
      id: "worker",
      header: "Worker",
      mobile: "primary",
      mono: true,
      cell: (c) => c.worker_id ?? "—",
    },
    {
      id: "position",
      header: "Position",
      mono: true,
      cell: (c) =>
        c.lsn
          ? `LSN ${c.lsn}`
          : c.binlog_file
            ? `${c.binlog_file}:${c.binlog_position ?? 0}`
            : c.resume_token
              ? `${c.resume_token.slice(0, 16)}…`
              : "—",
    },
    {
      id: "at",
      header: "Recorded",
      cell: (c) => <RelativeTime date={c.checkpoint_at} className="text-muted-foreground" />,
    },
  ];

  const refreshAll = () => {
    statsQuery.refetch();
    workersQuery.refetch();
    checkpointsQuery.refetch();
  };

  if (!conn) {
    return (
      <Page>
        {connQuery.isLoading ? (
          <Skeleton className="h-40 w-full" />
        ) : (
          <DetailLoadError
            error={connQuery.error}
            what="Connection"
            backTo="/monitoring"
            backLabel="Back to monitoring"
            onRetry={() => connQuery.refetch()}
          />
        )}
      </Page>
    );
  }

  return (
    <Page>
      <PageHeader
        back={{ to: "/monitoring", label: "Monitoring" }}
        title={conn.connection_name}
        meta={
          <>
            <StatusBadge kind={kind} label={label} />
            {id && <CopyableId value={id} label="connection ID" />}
            {!statsFailed && <LiveDot tone="flow" label="Metrics every 5s · checkpoints every 15s" />}
            {heartbeat && (
              <span>
                Heartbeat <RelativeTime date={heartbeat} />
              </span>
            )}
          </>
        }
        actions={
          <>
            <Button variant="outline" size="sm" onClick={refreshAll} loading={statsQuery.isFetching && !statsLoading}>
              <RefreshCw />
              Refresh
            </Button>
            {id && (
              <Button size="sm" variant="outline" asChild>
                <Link to={`/connections/${id}`}>
                  Connection details
                  <ArrowUpRight />
                </Link>
              </Button>
            )}
          </>
        }
      />

      {conn?.source && conn?.destination && (
        <FlowPath
          size="large"
          status={kind}
          live={isFlowing(kind) && (eps ?? 0) > 0}
          source={{
            name: conn.source.source_name ?? "Source",
            type: conn.source.connector_type,
            href: conn.source.source_id ? `/sources/${conn.source.source_id}` : undefined,
          }}
          destination={{
            name: conn.destination.destination_name ?? "Destination",
            type: conn.destination.connector_type,
            href: conn.destination.destination_id ? `/destinations/${conn.destination.destination_id}` : undefined,
          }}
        />
      )}

      <StaleNotice queries={[statsQuery, checkpointsQuery]} />

      <MetricStrip aria-label="Connection health" loading={statsLoading} metrics={metrics} />

      <Section variant="panel" title="Throughput and lag" description="Live samples collected every 5 seconds while this page is open.">
        {statsFailed ? (
          <ErrorState
            variant="plain"
            title="Live metrics unavailable"
            error={statsQuery.error}
            onRetry={refreshAll}
            retrying={statsQuery.isFetching}
          />
        ) : (
        <LiveChart
          aria-label="Connection throughput and lag"
          data={livePoints}
          series={[
            { key: "eps", label: "Events / s", color: 1, format: (v) => formatRate(v), kind: "area" },
            { key: "lag", label: "Lag", color: 2, format: (v) => formatDuration(v), kind: "line" },
          ]}
        />
        )}
      </Section>

      <Section variant="panel" flush title="Checkpoints">
        <DataTable
          variant="bare"
          data={checkpoints}
          columns={checkpointColumns}
          rowKey={(c) => c.checkpoint_id}
          loading={cpLoading}
          error={cpFailed || (checkpointsQuery.isError && checkpoints.length === 0) ? (checkpointsQuery.error ?? true) : undefined}
          onRetry={() => checkpointsQuery.refetch()}
          caption="Connection checkpoints"
          empty={
            <EmptyState
              variant="plain"
              size="sm"
              icon={<Database />}
              title="No checkpoints recorded"
              description="Checkpoints appear once a worker records how far it has read (LSN, binlog position or MongoDB resume token) for this connection."
            />
          }
        />
      </Section>
    </Page>
  );
}
