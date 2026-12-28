import { useState } from "react";
import { Link, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { BellOff, Check, CheckCheck, SearchX } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { toast } from "@/hooks/use-toast";
import { Page } from "@/components/ui/page";
import { PageHeader, type PageAction } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { KeyValue } from "@/components/ui/key-value";
import { CodeBlock } from "@/components/ui/code-block";
import { CopyableId } from "@/components/ui/copyable-id";
import { RelativeTime } from "@/components/ui/relative-time";
import { EmptyState } from "@/components/ui/empty-state";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Label } from "@/components/ui/label";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { SeverityBadge } from "./components/SeverityBadge";
import { IncidentTimeline, RelatedAlerts } from "./components/Incident";
import { AlertStateBadge } from "./components/AlertStateBadge";
import { DeliveriesTable } from "./components/DeliveriesTable";
import { SeverityWhy } from "./components/SeverityRule";
import { QueryError } from "./components/QueryError";
import { alertTypeLabel } from "./components/alert-options";
import { isNotFound, useLookup, type Alert } from "./components/api";
import { buildAlertSuppressionPayload } from "./components/payloads";

export function AlertDetailPage() {
  const { id } = useParams<{ id: string }>();
  const queryClient = useQueryClient();

  const [confirmSuppress, setConfirmSuppress] = useState(false);
  const [suppressHours, setSuppressHours] = useState("1");
  const connections = useLookup("connection");

  const {
    data: alert,
    isLoading,
    isError,
    error,
    refetch,
  } = useQuery({
    queryKey: ["alerts", id],
    queryFn: () => api.get<Alert>(`/alerts/${id}`).then((r) => r.data),
    // Poll only once loaded, so a failed first load keeps its error and Retry on screen.
    refetchInterval: (query) => (query.state.data ? 15_000 : false),
  });

  const failed = (what: string) => (err: unknown) =>
    toast({ title: `Couldn't ${what} the alert`, description: formatApiDetail(err), variant: "destructive" });
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["alerts"] });

  const acknowledgeMutation = useMutation({
    mutationFn: () => api.post(`/alerts/${id}/acknowledge`, {}),
    onSuccess: refresh,
    onError: failed("acknowledge"),
  });

  const resolveMutation = useMutation({
    mutationFn: () => api.post(`/alerts/${id}/resolve`, {}),
    onSuccess: refresh,
    onError: failed("resolve"),
  });

  // There is no per-alert suppress endpoint; this creates a suppression for the alert's connection.
  const suppressMutation = useMutation({
    mutationFn: () =>
      api.post(
        "/alerts/suppressions",
        buildAlertSuppressionPayload(alert!.title, alert!.connection_id!, Number(suppressHours)),
      ),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["alerts", "suppressions"] });
      toast({ title: "Suppression created", description: "See Alerts, Suppressions." });
    },
  });

  if (isLoading) {
    return (
      <Page width="medium">
        <div className="space-y-3">
          <Skeleton className="h-4 w-20" />
          <Skeleton className="h-7 w-72 max-w-full" />
          <Skeleton className="h-4 w-48" />
        </div>
        <Skeleton className="h-40 w-full" />
      </Page>
    );
  }

  if (!alert && isError && !isNotFound(error)) {
    return (
      <Page width="medium">
        <PageHeader back={{ to: "/alerts", label: "Alerts" }} title="Alert" />
        <QueryError what="this alert" error={error} onRetry={() => refetch()} />
      </Page>
    );
  }

  if (!alert) {
    return (
      <Page width="medium">
        <PageHeader back={{ to: "/alerts", label: "Alerts" }} title="Alert not found" />
        <EmptyState
          icon={<SearchX />}
          title="This alert doesn't exist"
          description="It may have been removed, or the link is out of date."
          action={
            <Button asChild>
              <Link to="/alerts">Back to alerts</Link>
            </Button>
          }
        />
      </Page>
    );
  }

  const isActive = alert.status === "active";
  const isAcknowledged = alert.status === "acknowledged";
  const open = alert.status !== "resolved";
  const busy = acknowledgeMutation.isPending || resolveMutation.isPending || suppressMutation.isPending;

  const secondaryActions: PageAction[] = [];
  if (isActive) {
    secondaryActions.push({
      label: "Resolve",
      icon: <CheckCheck />,
      onSelect: () => resolveMutation.mutate(),
      loading: resolveMutation.isPending,
      disabled: busy,
    });
  }
  if (open && alert.connection_id) {
    secondaryActions.push({
      label: "Suppress connection",
      icon: <BellOff />,
      onSelect: () => {
        suppressMutation.reset();
        setConfirmSuppress(true);
      },
      loading: suppressMutation.isPending,
      disabled: busy,
    });
  }

  const primary = isActive ? (
    <Button onClick={() => acknowledgeMutation.mutate()} loading={acknowledgeMutation.isPending} disabled={busy}>
      <Check />
      Acknowledge
    </Button>
  ) : isAcknowledged ? (
    <Button onClick={() => resolveMutation.mutate()} loading={resolveMutation.isPending} disabled={busy}>
      <CheckCheck />
      Resolve
    </Button>
  ) : undefined;

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: "/alerts", label: "Alerts" }}
        title={alert.title}
        meta={
          <>
            <SeverityBadge severity={alert.severity} size="md" />
            <AlertStateBadge status={alert.status} size="md" />
            {alert.triggered_at && (
              <span>
                Fired <RelativeTime date={alert.triggered_at} />
              </span>
            )}
            <CopyableId value={alert.alert_id} label="alert ID" />
          </>
        }
        actions={primary}
        secondaryActions={secondaryActions}
      />

      {isError && <QueryError what="this alert" error={error} onRetry={() => refetch()} stale />}

      <div className="grid grid-cols-1 gap-8 lg:grid-cols-[minmax(0,1fr)_18rem]">
        <div className="min-w-0 space-y-8">
          <Section title="What triggered it">
            <div className="space-y-5">
              <div className="space-y-1">
                <p className="text-sm text-foreground">{alert.message}</p>
              </div>
              <KeyValue
                columns={2}
                items={[
                  { label: "Type", value: alertTypeLabel(alert.alert_type) },
                  { label: "Severity", value: <SeverityWhy type={alert.alert_type} byRule={!!alert.alert_context?.rule_id} /> },
                  {
                    label: "Connection",
                    value: alert.connection_id ? (
                      <Link to={`/connections/${alert.connection_id}`} className="text-accent-text hover:underline">
                        {connections.nameOf(alert.connection_id)}
                      </Link>
                    ) : (
                      "None"
                    ),
                  },
                  ...(alert.resolution_notes ? [{ label: "Resolution notes", value: alert.resolution_notes }] : []),
                ]}
              />
            </div>
          </Section>

          <RelatedAlerts id={alert.alert_id} />

          <Section title="Who was told">
            <DeliveriesTable of="alert" id={alert.alert_id} />
          </Section>

          {alert.alert_context && (
            <Section title="Context">
              <CodeBlock code={alert.alert_context} language="json" title="Alert context" />
            </Section>
          )}
        </div>

        <Section title="Timeline" className="min-w-0">
          <IncidentTimeline id={alert.alert_id} status={alert.status} />
        </Section>
      </div>

      <ConfirmDialog
        open={confirmSuppress}
        onOpenChange={setConfirmSuppress}
        title="Suppress this connection's alerts?"
        description={`All alerts for ${alert.connection_id ? connections.nameOf(alert.connection_id) : "this connection"} will stay in this list, but nobody is told while the suppression lasts.`}
        confirmLabel="Suppress alerts"
        onConfirm={() => suppressMutation.mutateAsync()}
      >
        <div className="space-y-1.5">
          <Label htmlFor="suppress-hours">For how long</Label>
          <Select value={suppressHours} onValueChange={setSuppressHours}>
            <SelectTrigger id="suppress-hours"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="1">1 hour</SelectItem>
              <SelectItem value="4">4 hours</SelectItem>
              <SelectItem value="24">24 hours</SelectItem>
            </SelectContent>
          </Select>
        </div>
        {suppressMutation.isError && (
          <InlineAlert tone="error" title="Couldn't suppress alerts">
            {formatApiDetail(suppressMutation.error)}
          </InlineAlert>
        )}
      </ConfirmDialog>
    </Page>
  );
}
