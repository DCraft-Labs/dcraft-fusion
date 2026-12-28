import { formatLag, isFlowing, type connectionHealth } from "@/lib/status";
import { formatCompact } from "@/lib/utils";
import { type DataTableColumn } from "@/components/ui/data-table";
import { FlowPath } from "@/components/ui/flow-path";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";

export interface ConnectionSource {
  source_id: string;
  source_name: string;
  status: string;
  connector_type?: string;
}

export interface ConnectionDestination {
  destination_id: string;
  destination_name: string;
  status: string;
  connector_type?: string;
}

export interface Connection {
  connection_id: string;
  connection_name: string;
  source_id: string;
  destination_id: string;
  status: string;
  lag_seconds?: number | null;
  events_per_hour?: number | null;
  last_sync_at?: string | null;
  source?: ConnectionSource;
  destination?: ConnectionDestination;
}

export interface ConnectionStats {
  connection_id: string;
  events_per_hour?: number | null;
  lag_seconds?: number | null;
  lag_events?: number | null;
  initial_load_failed?: boolean;
  last_sync_at?: string | null;
}

export type StatsById = Map<string, { data: ConnectionStats | undefined; isLoading: boolean; failed: boolean }>;

/** `sortLive`: the live figures are only known for the rows on screen, so they sort only when that is all of them. */
export function connectionColumns(
  statsById: StatsById,
  healthOf: (c: Connection) => ReturnType<typeof connectionHealth>,
  sortLive: boolean,
): DataTableColumn<Connection>[] {
  return [
    {
      id: "name",
      header: "Connection",
      sortable: true,
      sortValue: (c) => c.connection_name ?? "",
      mobile: "primary",
      cell: (c) => {
        const { kind } = healthOf(c);
        const stats = statsById.get(c.connection_id)?.data;
        const live = isFlowing(kind) && (stats?.events_per_hour ?? 0) > 0;
        return (
          <div className="min-w-0 space-y-1">
            <div className="truncate font-medium text-foreground">{c.connection_name}</div>
            <FlowPath
              size="compact"
              live={live}
              status={kind}
              source={{
                name: c.source?.source_name ?? c.source_id,
                type: c.source?.connector_type,
              }}
              destination={{
                name: c.destination?.destination_name ?? c.destination_id,
                type: c.destination?.connector_type,
              }}
              className="text-xs"
            />
          </div>
        );
      },
    },
    {
      id: "status",
      header: "Status",
      sortable: true,
      sortValue: (c) => c.status ?? "",
      mobile: "status",
      width: "124px",
      cell: (c) => {
        const { kind, label } = healthOf(c);
        return <StatusBadge kind={kind} label={label} size="sm" variant="dot" pulse={isFlowing(kind)} />;
      },
    },
    {
      id: "events",
      header: "Events / hr",
      numeric: true,
      sortable: sortLive,
      sortValue: (c) => statsById.get(c.connection_id)?.data?.events_per_hour ?? c.events_per_hour ?? null,
      hideBelow: "lg",
      mobile: "secondary",
      width: "112px",
      cell: (c) => {
        const entry = statsById.get(c.connection_id);
        if (entry?.isLoading) return <Skeleton className="ml-auto h-3.5 w-12" />;
        if (entry?.failed) return <span className="text-faint">Unavailable</span>;
        const val = entry?.data?.events_per_hour ?? c.events_per_hour;
        return val != null ? formatCompact(val) : <span className="text-faint">—</span>;
      },
    },
    {
      id: "lag",
      header: "Lag",
      numeric: true,
      sortable: sortLive,
      sortValue: (c) => statsById.get(c.connection_id)?.data?.lag_seconds ?? c.lag_seconds ?? null,
      mobile: "secondary",
      width: "112px",
      cell: (c) => {
        const entry = statsById.get(c.connection_id);
        if (entry?.isLoading) return <Skeleton className="ml-auto h-3.5 w-10" />;
        if (entry?.failed) return <span className="text-faint">Unavailable</span>;
        return formatLag(entry?.data, "—");
      },
    },
    {
      id: "last_sync",
      header: "Last sync",
      sortable: sortLive,
      sortValue: (c) => statsById.get(c.connection_id)?.data?.last_sync_at ?? c.last_sync_at ?? null,
      hideBelow: "lg",
      mobile: "secondary",
      width: "120px",
      cell: (c) => {
        const entry = statsById.get(c.connection_id);
        if (entry?.isLoading) return <Skeleton className="h-3.5 w-14" />;
        if (entry?.failed) return <span className="text-faint">Unavailable</span>;
        const iso = entry?.data?.last_sync_at ?? c.last_sync_at;
        if (iso) return <RelativeTime date={iso} className="text-muted-foreground" />;
        return <span className="text-faint">not reported</span>;
      },
    },
  ];
}
