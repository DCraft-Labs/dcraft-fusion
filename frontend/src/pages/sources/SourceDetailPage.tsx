import { useMemo, useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, Circle, Pencil, Plug, Radar, RefreshCw, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { useAllConnections } from "@/hooks/use-connections";
import { DetailLoadError, ErrorState, StaleNotice } from "@/components/ui/error-state";
import { notify } from "@/lib/toast";
import { formatApiDetail } from "@/lib/api-errors";
import { formatCompact, formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { KeyValue } from "@/components/ui/key-value";
import { MetricStrip } from "@/components/ui/metric-strip";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { InlineAlert } from "@/components/ui/inline-alert";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { connectorKind, CONNECTOR_LABEL } from "@/components/ui/connector-kind";
import { CopyableId } from "@/components/ui/copyable-id";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { ReachabilityBadge, ResourceStatusBadge } from "@/pages/connectors/components/StatusChips";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { UsedByConnections } from "@/pages/connectors/components/UsedByConnections";
import { configItems, connectionsForSource, type ConnectionRow } from "@/pages/connectors/components/connector-meta";
import { AbilityBadge } from "@/pages/connect/AbilityBadge";
import { settingItems, settingsOf, useConnector } from "@/pages/connect/api";
import { WebhookAddress } from "@/pages/connect/WebhookAddress";
import { SourceReading } from "@/pages/platform/capture/SourceReading";
import { CaptureStopped } from "@/pages/connections/components/CaptureStopped";
import { useCaptureStops } from "@/pages/connections/components/use-capture-stops";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { SourceRights } from "@/pages/platform/rights/SourceRights";
import { SchemaBrowser } from "./components/SchemaBrowser";
import { tablesFromCache, type SchemaTable } from "./components/schema-tables";

export function SourceDetailPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [confirmDelete, setConfirmDelete] = useState(false);

  const sourceQuery = useQuery({
    queryKey: ["sources", id],
    queryFn: () => api.get(`/sources/${id}`).then((r) => r.data),
  });
  const { data: source, isLoading } = sourceQuery;
  const connector = useConnector("source", source?.connector_definition_type);

  const {
    data: schema,
    error: schemaError,
    isError: schemaFailed,
    refetch: refetchSchema,
    isFetching: schemaFetching,
  } = useQuery({
    queryKey: ["sources", id, "schema"],
    queryFn: () => api.get(`/sources/${id}/schemas`).then((r) => r.data),
    enabled: false,
  });

  const statsQuery = useQuery({
    queryKey: ["sources", id, "stats"],
    queryFn: () => api.get(`/sources/${id}/stats`).then((r) => r.data),
  });
  const stats = statsQuery.data;
  const statsFailed = loadFailed(statsQuery);

  const connsQuery = useAllConnections<ConnectionRow>();
  const allConnections = connsQuery.data;
  const connsFailed = loadFailed(connsQuery);
  const connectionsLoading = connsQuery.isLoading && !connsFailed;

  const stopsQuery = useCaptureStops();

  const testMutation = useMutation({
    mutationFn: () => api.post(`/sources/${id}/test-connection`).then((r) => r.data),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["sources", id] }),
  });

  const deleteMutation = useMutation({
    mutationFn: () => api.delete(`/sources/${id}`),
    onSuccess: () => navigate("/sources"),
  });

  const discoverMutation = useMutation({
    mutationFn: () => api.post(`/sources/${id}/discover`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["sources", id] });
      refetchSchema();
      notify.success("Schemas discovered");
    },
    onError: (err) => notify.error("Discovery failed", { description: formatApiDetail(err) }),
  });

  const tables: SchemaTable[] = useMemo(
    () => (schema?.tables?.length ? schema.tables : tablesFromCache(source?.discovery_cache)),
    [schema, source],
  );

  const connections = useMemo(() => connectionsForSource(allConnections ?? [], id), [allConnections, id]);

  // Every connection of a source gets the same message.
  const stop = connections.filter((c) => c.status === "active").map((c) => stopsQuery.data?.get(c.connection_id)).find(Boolean);

  if (isLoading) {
    return (
      <Page>
        <Skeleton className="h-4 w-24" />
        <div className="flex items-center gap-3">
          <Skeleton className="size-10 rounded-lg" />
          <div className="space-y-2">
            <Skeleton className="h-6 w-56" />
            <Skeleton className="h-4 w-40" />
          </div>
        </div>
        <Skeleton className="h-20 w-full" />
        <Skeleton className="h-56 w-full" />
      </Page>
    );
  }
  if (!source) {
    return (
      <Page>
        <DetailLoadError
          error={sourceQuery.error}
          what="Source"
          backTo="/sources"
          backLabel="Back to sources"
          onRetry={() => sourceQuery.refetch()}
        />
      </Page>
    );
  }

  const type: string = source.connector_definition_type ?? "";
  const typeLabel = source.connector_definition_name ?? CONNECTOR_LABEL[connectorKind(type)];
  const ssh = source.ssh_config ?? {};
  const connectionPassed = source.connection_test_status === "success";
  const totalTables = tables.length;
  const schemasDiscovered = !!source.last_discovery_at && totalTables > 0;

  const settings = settingsOf(source);
  const connectionItems = settings ? settingItems(settings, connector) : [
    { label: "Host", value: source.host, mono: true, copy: source.host ?? undefined },
    { label: "Port", value: source.port, mono: true },
    { label: "Database", value: source.database_name, mono: true },
    { label: "Username", value: source.username, mono: true },
    { label: "Password", value: source.password ? "••••••••" : null, mono: true },
    { label: "TLS", value: source.ssl_enabled ? `On${source.ssl_config?.ssl_mode ? ` · ${source.ssl_config.ssl_mode}` : ""}` : "Off" },
    {
      label: "SSH tunnel",
      value: ssh.tunnel_host ? `${ssh.tunnel_host}:${ssh.tunnel_port ?? 22}` : "Off",
      mono: !!ssh.tunnel_host,
    },
  ];
  // no worker reads replication_slot: capture names the slot and publication after the source
  const captureItems = configItems(source.config, ["connect", "replication_slot"]);

  return (
    <Page>
      <PageHeader
        back={{ to: "/sources", label: "Sources" }}
        icon={<SystemIcon type={type} category="source" size={20} />}
        title={source.source_name}
        meta={
          <>
            <ResourceStatusBadge status={source.status} size="sm" />
            <span>{typeLabel}</span>
            <AbilityBadge connector={connector} />
            <ReachabilityBadge status={source.connection_test_status} at={source.connection_test_at} />
            <CopyableId value={source.source_id ?? id ?? ""} label="source ID" />
          </>
        }
        actions={
          <Button onClick={() => testMutation.mutate()} loading={testMutation.isPending}>
            <Plug />
            Test connection
          </Button>
        }
        secondaryActions={[
          { label: "Discover tables", icon: <Radar />, onSelect: () => discoverMutation.mutate(), loading: discoverMutation.isPending },
          { label: "Edit", icon: <Pencil />, href: `/sources/${id}/edit` },
          { label: "Delete", icon: <Trash2 />, destructive: true, onSelect: () => setConfirmDelete(true) },
        ]}
      />

      {(testMutation.isSuccess || testMutation.isError) && (
        <TestOutcome subject="Source" data={testMutation.data} error={testMutation.error} onDismiss={() => testMutation.reset()} />
      )}

      {stop && <CaptureStopped alert={stop} />}

      <StaleNotice queries={[sourceQuery, statsQuery, connsQuery, stopsQuery]} />

      {loadFailed(stopsQuery) && <ErrorState size="sm" title="Couldn't check whether copying stopped" error={stopsQuery.error} onRetry={() => stopsQuery.refetch()} />}

      {source.status === "draft" && (
        <InlineAlert tone="warning" title="Draft: finish these checks and the source activates automatically">
          <ul className="mt-1.5 space-y-1.5">
            <li className="flex items-start gap-2">
              {connectionPassed ? <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-success" /> : <Circle className="mt-0.5 size-4 shrink-0 text-muted-foreground" />}
              <span className="min-w-0">
                Test the connection
                {!connectionPassed && source.connection_test_status === "failure" && (
                  <span className="block break-words text-destructive">Last test failed: {source.connection_test_error || "check the credentials"}</span>
                )}
                {!connectionPassed && !source.connection_test_status && <span className="text-muted-foreground"> · not tested yet</span>}
              </span>
            </li>
            <li className="flex items-start gap-2">
              {schemasDiscovered ? <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-success" /> : <Circle className="mt-0.5 size-4 shrink-0 text-muted-foreground" />}
              <span className="min-w-0">
                Discover tables
                <span className="text-muted-foreground">
                  {" "}
                  · {schemasDiscovered ? `${totalTables} table${totalTables !== 1 ? "s" : ""} found` : source.last_discovery_at ? "no tables found" : "not discovered yet"}
                </span>
              </span>
            </li>
          </ul>
        </InlineAlert>
      )}

      <MetricStrip
        aria-label="Source activity"
        metrics={[
          {
            label: "Connections",
            value: stats?.total_connections != null || allConnections ? formatNumber(stats?.total_connections ?? connections.length) : "—",
            hint: stats ? `${formatNumber(stats.active_connections)} active` : statsFailed ? "Stats unavailable" : undefined,
          },
          { label: "Tables discovered", value: formatNumber(totalTables), hint: source.last_discovery_at ? <RelativeTime date={source.last_discovery_at} /> : "Not discovered" },
          { label: "Changes applied", value: formatCompact(stats?.changes_applied), hint: statsFailed ? "Unavailable" : stats && stats.changes_applied == null ? "Not reported" : undefined },
          { label: "Last commit", value: stats?.last_commit_at ? <RelativeTime date={stats.last_commit_at} /> : "—", hint: statsFailed ? "Unavailable" : stats && !stats.last_commit_at ? "Not reported" : undefined },
        ]}
      />

      <Tabs defaultValue="overview">
        <TabsList>
          <TabsTrigger value="overview">Overview</TabsTrigger>
          <TabsTrigger value="schema">Schema{totalTables > 0 ? ` (${totalTables})` : ""}</TabsTrigger>
        </TabsList>

        <TabsContent value="overview" className="space-y-8 pt-2">
          <Section variant="panel" title="Connection" actions={<Button variant="ghost" size="sm" asChild><Link to={`/sources/${id}/edit`}><Pencil />Edit</Link></Button>}>
            <KeyValue columns={3} items={connectionItems} />
          </Section>

          {settings && id && type.toLowerCase() === "webhook" && <WebhookAddress id={id} />}

          {captureItems.length > 0 && (
            <Section variant="panel" title="Other settings">
              <KeyValue columns={3} items={captureItems} />
            </Section>
          )}

          {id && <SourceReading sourceId={id} />}

          {settings && id && <SourceRights id={id} type={type} />}

          {source.connection_test_status === "failure" && source.connection_test_error && (
            <InlineAlert tone="error" title="Last connection test failed">
              <p className="break-words">{source.connection_test_error}</p>
            </InlineAlert>
          )}

          <Section variant="panel" flush title="Connections using this source" description="Connections that read changes from it.">
            <UsedByConnections
              connections={connections}
              loading={connectionsLoading}
              error={connsFailed ? (connsQuery.error ?? true) : undefined}
              onRetry={() => connsQuery.refetch()}
              side="source"
              self={{ name: source.source_name, type }}
            />
          </Section>
        </TabsContent>

        <TabsContent value="schema" className="space-y-4 pt-2">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="text-ui text-muted-foreground">
              {source.last_discovery_at ? (
                <>
                  Discovered <RelativeTime date={source.last_discovery_at} />
                </>
              ) : (
                "Not discovered yet"
              )}
            </p>
            <div className="flex items-center gap-2">
              <Button variant="ghost" size="sm" onClick={() => refetchSchema()} loading={schemaFetching}>
                <RefreshCw />
                Reload
              </Button>
              <Button variant="outline" size="sm" onClick={() => discoverMutation.mutate()} loading={discoverMutation.isPending}>
                <Radar />
                Discover tables
              </Button>
            </div>
          </div>
          {schemaFailed && (
            <ErrorState
              size="sm"
              title="Couldn't reload the schema"
              error={schemaError}
              onRetry={() => refetchSchema()}
              retrying={schemaFetching}
            />
          )}
          {(!schemaFailed || tables.length > 0) && <SchemaBrowser tables={tables} />}
        </TabsContent>
      </Tabs>

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={setConfirmDelete}
        title={`Delete ${source.source_name}?`}
        description={
          !allConnections
            ? "Couldn't check which connections use this source. If any do, deleting it can stop their copying."
            : connections.length > 0
            ? `${connections.length} connection(s) use this source. Deleting it can stop their copying.`
            : "This removes the source and its discovered schema. It cannot be undone."
        }
        confirmLabel="Delete source"
        onConfirm={async () => {
          try {
            await deleteMutation.mutateAsync();
          } catch (err) {
            notify.error("Could not delete source", { description: formatApiDetail(err) });
            throw err;
          }
        }}
      />
    </Page>
  );
}
