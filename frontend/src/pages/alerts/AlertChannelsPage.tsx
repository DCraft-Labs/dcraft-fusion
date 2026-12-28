import { Link } from "react-router-dom";
import { Bell, Plus } from "lucide-react";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StatusBadge } from "@/components/ui/status-badge";
import { AlertsSubnav } from "./components/AlertsSubnav";
import { QueryError } from "./components/QueryError";
import { CHANNEL_LABEL } from "./components/alert-options";
import { useChannels, type Channel } from "./components/api";

function formatRateLimit(ch: Channel): string {
  const parts: string[] = [];
  if (ch.rate_limit_per_hour) parts.push(`${ch.rate_limit_per_hour}/hr`);
  if (ch.rate_limit_per_day) parts.push(`${ch.rate_limit_per_day}/day`);
  return parts.length ? parts.join(", ") : "Unlimited";
}

export function AlertChannelsPage() {
  const { data: channels, isError, error, refetch } = useChannels();

  const columns: DataTableColumn<Channel>[] = [
    {
      id: "name",
      header: "Channel",
      mobile: "primary",
      sortable: true,
      sortValue: (c) => c.channel_name,
      cell: (c) => <span className="font-medium">{c.channel_name}</span>,
    },
    {
      id: "type",
      header: "Type",
      width: "150px",
      sortable: true,
      sortValue: (c) => c.channel_type,
      cell: (c) => <Badge variant="mono">{CHANNEL_LABEL[c.channel_type] ?? c.channel_type}</Badge>,
      mobile: "secondary",
      mobileLabel: "Type",
    },
    {
      id: "test",
      header: "Last test",
      width: "130px",
      mobile: "secondary",
      mobileLabel: "Last test",
      cell: (c) =>
        c.last_test_status ? (
          <StatusBadge
            kind={c.last_test_status === "sent" ? "healthy" : "failed"}
            label={c.last_test_status === "sent" ? "Sent" : "Failed"}
            variant="plain"
            size="sm"
          />
        ) : (
          <span className="text-muted-foreground">Never tested</span>
        ),
    },
    {
      id: "rate",
      header: "Rate limit",
      hideBelow: "lg",
      mobile: "secondary",
      mobileLabel: "Rate limit",
      cell: (c) => <span className="num text-muted-foreground">{formatRateLimit(c)}</span>,
    },
    {
      id: "status",
      header: "Status",
      width: "110px",
      mobile: "status",
      sortable: true,
      sortValue: (c) => c.is_active,
      cell: (c) => (
        <StatusBadge
          kind={c.is_active ? "healthy" : "paused"}
          label={c.is_active ? "Active" : "Disabled"}
          size="sm"
        />
      ),
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Notification channels"
        actions={
          <Button asChild>
            <Link to="/alerts/channels/new">
              <Plus />
              Create channel
            </Link>
          </Button>
        }
      />
      <AlertsSubnav />

      {isError && <QueryError what="notification channels" error={error} onRetry={() => refetch()} stale={!!channels} />}

      {(channels || !isError) && (
        <DataTable
          caption="Notification channels"
          data={channels ?? []}
          columns={columns}
          rowKey={(c) => c.channel_id}
          rowHref={(c) => `/alerts/channels/${c.channel_id}`}
          loading={!channels}
          defaultSort={{ id: "name" }}
          empty={
            <EmptyState
              variant="plain"
              icon={<Bell />}
              title="No notification channels yet"
              description="Until there is a channel, alerts are only shown here. A channel sends them to PagerDuty, Microsoft Teams, Slack, email or a webhook."
              action={
                <Button asChild>
                  <Link to="/alerts/channels/new">Create a channel</Link>
                </Button>
              }
            />
          }
        />
      )}
    </Page>
  );
}
