import { useState } from "react";
import { Link, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { BellOff, BellRing, Clock, SearchX } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { toast } from "@/hooks/use-toast";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { SeverityBadge } from "./components/SeverityBadge";
import { conditionText, humanize } from "./components/alert-options";
import { QueryError } from "./components/QueryError";
import { isNotFound, useChannels, useLookup, type Evaluation, type LookupKind, type Rule } from "./components/api";

export function AlertRuleDetailPage() {
  const { id } = useParams<{ id: string }>();
  const queryClient = useQueryClient();

  const [confirmMute, setConfirmMute] = useState(false);

  const {
    data: rule,
    isLoading,
    isError,
    error,
    refetch,
  } = useQuery({
    queryKey: ["alerts", "rules", id],
    queryFn: () => api.get<Rule>(`/alerts/rules/${id}`).then((r) => r.data),
  });

  const evaluations = useQuery({
    queryKey: ["alerts", "rules", id, "evaluations"],
    queryFn: () =>
      api.get<{ evaluations: Evaluation[] }>(`/alerts/rules/${id}/evaluations`).then((r) => r.data.evaluations),
    enabled: !!id,
  });

  const channels = useChannels();

  const scopeKind: LookupKind | null =
    rule && (rule.scope_type === "connection" || rule.scope_type === "source" || rule.scope_type === "destination")
      ? rule.scope_type
      : null;
  const scopeList = useLookup(scopeKind ?? "connection", !!scopeKind);

  const toggleMutation = useMutation({
    mutationFn: () => api.patch(`/alerts/rules/${id}`, { is_active: !rule!.is_active }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["alerts", "rules"] }),
    onError: (err) =>
      toast({ title: "Couldn't update the rule", description: formatApiDetail(err), variant: "destructive" }),
  });

  if (isLoading) {
    return (
      <Page width="medium">
        <div className="space-y-3">
          <Skeleton className="h-4 w-20" />
          <Skeleton className="h-7 w-64 max-w-full" />
        </div>
        <Skeleton className="h-40 w-full" />
      </Page>
    );
  }

  if (!rule && isError && !isNotFound(error)) {
    return (
      <Page width="medium">
        <PageHeader back={{ to: "/alerts/rules", label: "Rules" }} title="Alert rule" />
        <QueryError what="this rule" error={error} onRetry={() => refetch()} />
      </Page>
    );
  }

  if (!rule) {
    return (
      <Page width="medium">
        <PageHeader back={{ to: "/alerts/rules", label: "Rules" }} title="Rule not found" />
        <EmptyState
          icon={<SearchX />}
          title="This rule doesn't exist"
          description="It may have been deleted, or the link is out of date."
          action={
            <Button asChild>
              <Link to="/alerts/rules">Back to rules</Link>
            </Button>
          }
        />
      </Page>
    );
  }

  const condition = conditionText(rule);
  const channelIds = rule.notification_channel_ids;
  const scopeId = rule.connection_id ?? rule.source_id ?? rule.destination_id;
  const scopeText =
    rule.scope_type === "global"
      ? "All connections"
      : `${humanize(rule.scope_type)}${scopeKind && scopeId ? `: ${scopeList.nameOf(scopeId)}` : ""}`;

  const evaluationColumns: DataTableColumn<Evaluation>[] = [
    {
      id: "when",
      header: "Evaluated",
      mobile: "primary",
      cell: (e) => <RelativeTime date={e.evaluated_at} />,
    },
    {
      id: "value",
      header: "Worst value",
      numeric: true,
      mono: true,
      mobile: "secondary",
      cell: (e) => e.evaluated_value ?? <span className="text-faint">n/a</span>,
    },
    {
      id: "threshold",
      header: "Threshold",
      numeric: true,
      mono: true,
      mobile: "secondary",
      cell: (e) => e.threshold_value ?? <span className="text-faint">n/a</span>,
    },
    {
      id: "result",
      header: "Result",
      width: "110px",
      mobile: "status",
      cell: (e) => {
        if (e.evaluation_error) return <StatusBadge kind="neutral" label="Unknown" size="sm" />;
        if (e.triggered) return <StatusBadge kind="failed" label="Fired" size="sm" />;
        return <StatusBadge kind={e.condition_met ? "lagging" : "healthy"} label={e.condition_met ? "Over limit" : "OK"} size="sm" />;
      },
    },
  ];

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: "/alerts/rules", label: "Rules" }}
        title={rule.rule_name}
        description={rule.description ?? undefined}
        meta={
          <>
            <SeverityBadge severity={rule.severity} size="md" />
            <StatusBadge kind={rule.is_active ? "healthy" : "paused"} label={rule.is_active ? "Active" : "Muted"} />
          </>
        }
        actions={
          <Button
            variant="outline"
            onClick={() => (rule.is_active ? setConfirmMute(true) : toggleMutation.mutate())}
            loading={toggleMutation.isPending}
          >
            {rule.is_active ? <BellOff /> : <BellRing />}
            {rule.is_active ? "Mute rule" : "Activate rule"}
          </Button>
        }
      />

      {isError && <QueryError what="this rule" error={error} onRetry={() => refetch()} stale />}

      {rule.condition_problem && (
        <InlineAlert tone="error" title="This rule cannot raise alerts">
          {rule.condition_problem}
        </InlineAlert>
      )}

      <Tabs defaultValue="configuration" className="space-y-6">
        <TabsList>
          <TabsTrigger value="configuration">Configuration</TabsTrigger>
          <TabsTrigger value="evaluations">Evaluations</TabsTrigger>
        </TabsList>

        <TabsContent value="configuration" className="space-y-8">
          <Section title="Condition">
            <div className="space-y-5">
              {condition && (
                <p className="rounded-lg border border-border bg-surface-1 px-4 py-3 font-mono text-sm text-foreground">
                  {condition}
                </p>
              )}
              <KeyValue
                columns={3}
                items={[
                  { label: "Last checked", value: rule.last_evaluated_at ? <RelativeTime date={rule.last_evaluated_at} /> : "Not yet" },
                  { label: "Scope", value: scopeText },
                  { label: "Must hold for", value: `${rule.evaluation_window_minutes} minutes` },
                ]}
              />
            </div>
          </Section>

          <Section title="Who gets told">
            {channels.isError && (
              <QueryError what="notification channels" error={channels.error} onRetry={() => channels.refetch()} className="mb-3" />
            )}
            {rule.all_channels ? (
              <p className="text-ui text-muted-foreground">
                Every active channel, also those added later.{" "}
                {channels.data?.length === 0 && "There is none yet, so the alert is only shown here. "}
                <Link to="/alerts/channels" className="text-accent-text hover:underline">Channels</Link>
              </p>
            ) : channelIds.length === 0 ? (
              <EmptyState
                size="sm"
                icon={<BellOff />}
                title="No channels attached"
                description="This rule raises alerts in the console but doesn't notify anyone. Attach a channel to page or message your team."
                action={
                  <Button asChild variant="outline" size="sm">
                    <Link to="/alerts/channels">Manage channels</Link>
                  </Button>
                }
              />
            ) : (
              <div className="flex flex-wrap gap-2">
                {channelIds.map((ref) => {
                  const ch = channels.data?.find((c) => c.channel_id === ref);
                  return ch ? (
                    <Link key={ref} to={`/alerts/channels/${ch.channel_id}`} className="max-w-full rounded-full outline-offset-2">
                      <Badge variant="outline" className="max-w-full hover:bg-surface-3">
                        <span className="truncate">{ch.channel_name}</span>
                        <span className="shrink-0 text-muted-foreground">{ch.channel_type}</span>
                      </Badge>
                    </Link>
                  ) : (
                    <Badge key={ref} variant="outline" className="font-mono">
                      {ref}
                    </Badge>
                  );
                })}
              </div>
            )}
          </Section>

          <Section title="Behavior">
            <KeyValue
              columns={2}
              items={[
                {
                  label: "Auto-resolve",
                  value: !rule.auto_resolve
                    ? "Resolved manually"
                    : rule.auto_resolve_after_minutes
                      ? `After the condition has been clear for ${rule.auto_resolve_after_minutes} minutes`
                      : "When the condition clears",
                },
                {
                  label: "Rest after an alert",
                  value: rule.cooldown_minutes ? `${rule.cooldown_minutes} minutes` : "None",
                },
              ]}
            />
          </Section>
        </TabsContent>

        <TabsContent value="evaluations" className="space-y-3">
          {evaluations.isError && (
            <QueryError
              what="evaluations"
              error={evaluations.error}
              onRetry={() => evaluations.refetch()}
              stale={!!evaluations.data}
            />
          )}
          {(evaluations.data || !evaluations.isError) && (
            <DataTable
              caption="Recent evaluations"
              data={evaluations.data ?? []}
              columns={evaluationColumns}
              rowKey={(e) => e.evaluation_id}
              loading={!evaluations.data}
              empty={
                <EmptyState
                  variant="plain"
                  size="sm"
                  icon={<Clock />}
                  title="No evaluations yet"
                  description="The rule is checked every minute. Results of the last 7 days are kept."
                />
              }
            />
          )}
        </TabsContent>
      </Tabs>

      <ConfirmDialog
        open={confirmMute}
        onOpenChange={setConfirmMute}
        title={`Mute ${rule.rule_name}?`}
        description="The rule stops raising alerts until you activate it again."
        confirmLabel="Mute rule"
        onConfirm={() => toggleMutation.mutateAsync()}
      />
    </Page>
  );
}
