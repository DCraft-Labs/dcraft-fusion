import { Link } from "react-router-dom";
import { Cable, Plus } from "lucide-react";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { FlowPath } from "@/components/ui/flow-path";
import { StatusBadge } from "@/components/ui/status-badge";
import { RelativeTime } from "@/components/ui/relative-time";
import { EmptyState } from "@/components/ui/empty-state";
import { Button } from "@/components/ui/button";
import { isFlowing, statusKind } from "@/lib/status";
import type { ConnectionRow } from "./connector-meta";

interface Props {
  connections: ConnectionRow[];
  loading?: boolean;
  /** Set when the connections request failed. */
  error?: unknown;
  onRetry?: () => void;
  /** Which side this page represents: used for the empty-state copy and the create link. */
  side: "source" | "destination";
  /** Fallback names/types for the page's own endpoint when the connection row omits them. */
  self: { name: string; type?: string | null };
}

/** Connections that read from / write to this source or destination, each with a compact flow. */
export function UsedByConnections({ connections, loading, error, onRetry, side, self }: Props) {
  const columns: DataTableColumn<ConnectionRow>[] = [
    {
      id: "name",
      header: "Connection",
      cell: (c) => <span className="font-medium">{c.connection_name}</span>,
      sortable: true,
      sortValue: (c) => c.connection_name,
      mobile: "primary",
    },
    {
      id: "flow",
      header: "Flow",
      cell: (c) => {
        const kind = statusKind(c.status);
        const src = { name: c.source?.source_name ?? (side === "source" ? self.name : "Source"), type: c.source?.connector_type ?? (side === "source" ? self.type : null) };
        const dst = { name: c.destination?.destination_name ?? (side === "destination" ? self.name : "Destination"), type: c.destination?.connector_type ?? (side === "destination" ? self.type : null) };
        return <FlowPath source={src} destination={dst} live={isFlowing(kind) && kind === "healthy"} status={kind} />;
      },
      mobile: "hidden",
      hideBelow: "lg",
    },
    {
      id: "status",
      header: "Status",
      cell: (c) => <StatusBadge kind={statusKind(c.status)} variant="dot" size="sm" label={c.status ? c.status.charAt(0).toUpperCase() + c.status.slice(1) : undefined} />,
      mobile: "status",
      width: "130px",
    },
    {
      id: "created",
      header: "Created",
      cell: (c) => <RelativeTime date={c.created_at} />,
      sortable: true,
      sortValue: (c) => (c.created_at ? new Date(c.created_at).getTime() : 0),
      hideBelow: "xl",
      mobileLabel: "Created",
      mobile: "secondary",
    },
  ];

  return (
    <DataTable
      variant="bare"
      caption={side === "source" ? "Connections reading from this source" : "Connections writing to this destination"}
      data={connections}
      columns={columns}
      rowKey={(c) => c.connection_id}
      rowHref={(c) => `/connections/${c.connection_id}`}
      loading={loading}
      error={error}
      onRetry={onRetry}
      skeletonRows={3}
      empty={
        <EmptyState
          variant="plain"
          size="sm"
          icon={<Cable />}
          title="No connections yet"
          description={
            side === "source"
              ? "A connection streams this source's changes into a destination. Nothing reads from it yet."
              : "A connection streams a source's changes into this destination. Nothing writes to it yet."
          }
          action={
            <Button size="sm" asChild>
              <Link to="/connections/new">
                <Plus />
                New connection
              </Link>
            </Button>
          }
        />
      }
    />
  );
}
