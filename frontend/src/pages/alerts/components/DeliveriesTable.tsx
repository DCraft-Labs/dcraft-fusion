import { Link } from "react-router-dom";
import { Send } from "lucide-react";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import type { StatusKind } from "@/lib/status";
import { QueryError } from "./QueryError";
import { useDeliveries, type Delivery } from "./api";

const STATUS: Record<Delivery["status"], { kind: StatusKind; label: string }> = {
  waiting: { kind: "lagging", label: "Waiting" },
  sent: { kind: "healthy", label: "Sent" },
  failed: { kind: "failed", label: "Failed" },
  skipped: { kind: "paused", label: "Not sent" },
};

const ACCEPTED: Record<Delivery["purpose"], string> = {
  raised: "Accepted by the receiver.",
  escalated: "Told because nobody had confirmed it. Accepted by the receiver.",
  confirmed: "Told that somebody confirmed it.",
  resolved: "Told that it is resolved.",
};

/** What was sent for one alert, or through one channel, and what is still being tried. */
export function DeliveriesTable({ of, id }: { of: "channels" | "alert"; id: string }) {
  const { data, isError, error, refetch } = useDeliveries(of, id);

  const columns: DataTableColumn<Delivery>[] = [
    of === "alert"
      ? {
          id: "to",
          header: "Channel",
          mobile: "primary",
          cell: (d) =>
            d.channel_id && d.channel_name ? (
              <Link to={`/alerts/channels/${d.channel_id}`} className="text-accent-text hover:underline">
                {d.channel_name}
              </Link>
            ) : (
              <span className="text-muted-foreground">Deleted {d.channel_type} channel</span>
            ),
        }
      : {
          id: "alert",
          header: "Alert",
          mobile: "primary",
          cell: (d) => (
            <Link to={`/alerts/${d.alert_id}`} className="block truncate text-accent-text hover:underline">
              {d.alert_title ?? d.alert_id}
            </Link>
          ),
        },
    {
      id: "status",
      header: "Status",
      width: "110px",
      mobile: "status",
      cell: (d) => <StatusBadge kind={STATUS[d.status].kind} label={STATUS[d.status].label} size="sm" />,
    },
    {
      id: "detail",
      header: "Details",
      mobile: "secondary",
      cell: (d) => (
        <span className="block text-muted-foreground">
          {d.error_message ?? (d.status === "waiting" ? "Will be sent shortly." : ACCEPTED[d.purpose])}
          {d.status === "waiting" && d.retry_count > 0 && (
            <>
              {" "}
              Tried {d.retry_count} {d.retry_count === 1 ? "time" : "times"}
              {d.next_attempt_at && <>, next <RelativeTime date={d.next_attempt_at} /></>}.
            </>
          )}
        </span>
      ),
    },
    {
      id: "when",
      header: "Last try",
      width: "110px",
      mobile: "secondary",
      cell: (d) =>
        d.last_attempt_at ? <RelativeTime date={d.last_attempt_at} /> : <span className="text-faint">Not yet</span>,
    },
  ];

  if (!data && isError) return <QueryError what="deliveries" error={error} onRetry={() => refetch()} />;
  return (
    <div className="space-y-3">
      {isError && <QueryError what="deliveries" error={error} onRetry={() => refetch()} stale />}
      <DataTable
        caption="Deliveries"
        data={data ?? []}
        columns={columns}
        rowKey={(d) => d.log_id}
        loading={!data}
        empty={
          <EmptyState
            variant="plain"
            size="sm"
            icon={<Send />}
            title={of === "alert" ? "Nobody was told" : "Nothing sent yet"}
            description={
              of === "alert"
                ? "No active channel applied to this alert when it was raised, or a suppression is holding it back."
                : "Alerts sent through this channel are listed here."
            }
          />
        }
      />
    </div>
  );
}
