import { useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { SearchX, Send, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { toast } from "@/hooks/use-toast";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { KeyValue } from "@/components/ui/key-value";
import { InlineAlert } from "@/components/ui/inline-alert";
import { EmptyState } from "@/components/ui/empty-state";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { CopyableId } from "@/components/ui/copyable-id";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { DeliveriesTable } from "./components/DeliveriesTable";
import { QueryError } from "./components/QueryError";
import { CHANNEL_LABEL } from "./components/alert-options";
import { isNotFound, useRules, type Channel } from "./components/api";

/** Where messages go. The server never returns the secret part of a webhook address. */
function endpointText(config: Channel["config"]): string {
  if (config.recipients) return config.recipients.join(", ");
  return config.host ? `https://${config.host}/…` : "The saved address cannot be read";
}

interface TestResult {
  success: boolean;
  message: string;
}

export function AlertChannelDetailPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [confirmDelete, setConfirmDelete] = useState(false);

  const {
    data: channel,
    isLoading,
    isError,
    error,
    refetch,
  } = useQuery({
    queryKey: ["alerts", "channels", id],
    queryFn: () => api.get<Channel>(`/alerts/channels/${id}`).then((r) => r.data),
  });

  const rules = useRules();
  const ruleCount = rules.data?.filter((r) => !r.all_channels && r.notification_channel_ids.includes(id!)).length;

  const usedBy = ruleCount === undefined ? undefined : ruleCount + rules.data!.filter((r) => r.all_channels).length;

  const testMutation = useMutation({
    mutationFn: () => api.post<TestResult>(`/alerts/channels/${id}/test`, {}).then((r) => r.data),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["alerts", "channels", id] }),
  });

  const deleteMutation = useMutation({
    // The server refuses to delete a channel that rules use unless forced; the dialog says so first.
    mutationFn: () => api.delete(`/alerts/channels/${id}`, { params: ruleCount ? { force: true } : undefined }),
    onSuccess: () => {
      navigate("/alerts/channels");
      queryClient.invalidateQueries({ queryKey: ["alerts", "channels"], exact: true });
    },
    onError: (err) =>
      toast({ title: "Couldn't delete the channel", description: formatApiDetail(err), variant: "destructive" }),
  });

  if (isLoading) {
    return (
      <Page width="medium">
        <div className="space-y-3">
          <Skeleton className="h-4 w-24" />
          <Skeleton className="h-7 w-64 max-w-full" />
        </div>
        <Skeleton className="h-40 w-full" />
      </Page>
    );
  }

  if (!channel && isError && !isNotFound(error)) {
    return (
      <Page width="medium">
        <PageHeader back={{ to: "/alerts/channels", label: "Channels" }} title="Notification channel" />
        <QueryError what="this channel" error={error} onRetry={() => refetch()} />
      </Page>
    );
  }

  if (!channel) {
    return (
      <Page width="medium">
        <PageHeader back={{ to: "/alerts/channels", label: "Channels" }} title="Channel not found" />
        <EmptyState
          icon={<SearchX />}
          title="This channel doesn't exist"
          description="It may have been deleted, or the link is out of date."
          action={
            <Button asChild>
              <Link to="/alerts/channels">Back to channels</Link>
            </Button>
          }
        />
      </Page>
    );
  }

  const rateLimit = [
    channel.rate_limit_per_hour ? `${channel.rate_limit_per_hour}/hour` : null,
    channel.rate_limit_per_day ? `${channel.rate_limit_per_day}/day` : null,
  ]
    .filter(Boolean)
    .join(", ");

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: "/alerts/channels", label: "Channels" }}
        title={channel.channel_name}
        meta={
          <>
            <Badge variant="mono">{channel.channel_type}</Badge>
            <StatusBadge
              kind={channel.is_active ? "healthy" : "paused"}
              label={channel.is_active ? "Active" : "Disabled"}
            />
            <CopyableId value={channel.channel_id} label="channel ID" />
          </>
        }
        actions={
          <Button variant="outline" onClick={() => testMutation.mutate()} loading={testMutation.isPending}>
            <Send />
            Send test
          </Button>
        }
        secondaryActions={[
          {
            label: "Delete channel",
            icon: <Trash2 />,
            destructive: true,
            onSelect: () => setConfirmDelete(true),
          },
        ]}
      />

      {isError && <QueryError what="this channel" error={error} onRetry={() => refetch()} stale />}
      {rules.isError && <QueryError what="alert rules" error={rules.error} onRetry={() => rules.refetch()} />}
      {testMutation.data?.success && (
        <InlineAlert tone="success" title="Test message sent" onDismiss={() => testMutation.reset()}>
          {testMutation.data.message}
        </InlineAlert>
      )}
      {testMutation.data && !testMutation.data.success && (
        <InlineAlert tone="error" title="The test message was not delivered" onDismiss={() => testMutation.reset()}>
          {testMutation.data.message}
        </InlineAlert>
      )}
      {testMutation.isError && (
        <InlineAlert tone="error" title="Could not run the test" onDismiss={() => testMutation.reset()}>
          {formatApiDetail(testMutation.error)}
        </InlineAlert>
      )}

      {channel.channel_type === "pagerduty" && (
        <p className="text-ui text-muted-foreground">
          A test opens an incident and closes it at once, so the person on call may be called. PagerDuty calls once for an incident: when
          an escalation here repeats, it does not call again. Set who is called next in PagerDuty itself.
        </p>
      )}

      <Section title="Configuration">
        <KeyValue
          columns={3}
          items={[
            { label: "Type", value: CHANNEL_LABEL[channel.channel_type] ?? channel.channel_type },
            { label: "Endpoint", value: endpointText(channel.config), mono: true },
            { label: "Rate limit", value: rateLimit || "Unlimited" },
            {
              label: "Used by",
              value: usedBy === undefined ? "Unknown" : `${usedBy} ${usedBy === 1 ? "rule" : "rules"}`,
            },
            { label: "Created", value: <RelativeTime date={channel.created_at} /> },
            {
              label: "Last test",
              value: channel.last_test_at ? (
                <>
                  {channel.last_test_status ?? "unknown"}, <RelativeTime date={channel.last_test_at} />
                  {channel.last_test_error && <span className="block text-destructive">{channel.last_test_error}</span>}
                </>
              ) : (
                "Never tested"
              ),
            },
          ]}
        />
      </Section>

      <Section
        title="Recent deliveries"
        description="Alerts of rules that use this channel, and alerts the engine raises itself, such as copying that stopped."
      >
        <DeliveriesTable of="channels" id={channel.channel_id} />
      </Section>

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={setConfirmDelete}
        title={`Delete ${channel.channel_name}?`}
        description={
          ruleCount
            ? `${ruleCount} alert ${ruleCount === 1 ? "rule uses" : "rules use"} this channel and will stop sending notifications to it. Existing alerts are kept.`
            : "The channel is removed. Existing alerts are kept."
        }
        confirmLabel="Delete channel"
        onConfirm={() => deleteMutation.mutateAsync()}
      />
    </Page>
  );
}
