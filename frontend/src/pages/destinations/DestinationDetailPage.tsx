import { useMemo, useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, Circle, Pencil, Plug, ShieldCheck, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { useAllConnections } from "@/hooks/use-connections";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { notify } from "@/lib/toast";
import { formatApiDetail } from "@/lib/api-errors";
import { formatCompact, formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { KeyValue, type KeyValueItem } from "@/components/ui/key-value";
import { MetricStrip } from "@/components/ui/metric-strip";
import { CodeBlock } from "@/components/ui/code-block";
import { InlineAlert } from "@/components/ui/inline-alert";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { connectorKind, CONNECTOR_LABEL } from "@/components/ui/connector-kind";
import { CopyableId } from "@/components/ui/copyable-id";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { ReachabilityBadge, ResourceStatusBadge } from "@/pages/connectors/components/StatusChips";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { AbilityBadge } from "@/pages/connect/AbilityBadge";
import { settingItems, settingsOf, testDestination, useConnector } from "@/pages/connect/api";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { MoveWriter } from "@/pages/platform/connect/MoveWriter";
import { UsedByConnections } from "@/pages/connectors/components/UsedByConnections";
import { configItems, connectionsForDestination, isPostgresType, type ConnectionRow } from "@/pages/connectors/components/connector-meta";

export function DestinationDetailPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [confirmDelete, setConfirmDelete] = useState(false);

  const destinationQuery = useQuery({
    queryKey: ["destinations", id],
    queryFn: () => api.get(`/destinations/${id}`).then((r) => r.data),
  });
  const { data: destination, isLoading } = destinationQuery;
  const settings = settingsOf(destination);
  const connector = useConnector("destination", settings ? destination?.connector_definition?.connector_type : null);

  const statsQuery = useQuery({
    queryKey: ["destinations", id, "stats"],
    queryFn: () => api.get(`/destinations/${id}/stats`).then((r) => r.data),
    enabled: !!id,
  });
  const stats = statsQuery.data;
  const statsFailed = loadFailed(statsQuery);

  const connsQuery = useAllConnections<ConnectionRow>();
  const allConnections = connsQuery.data;
  const connsFailed = loadFailed(connsQuery);
  const connectionsLoading = connsQuery.isLoading && !connsFailed;

  const testMutation = useMutation({
    mutationFn: () => testDestination(id!, destination),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["destinations", id] }),
  });

  const validatePermsMutation = useMutation({
    mutationFn: () => api.post(`/destinations/${id}/validate-write-permissions`).then((r) => r.data),
    onSuccess: (d) => {
      queryClient.invalidateQueries({ queryKey: ["destinations", id] });
      const ok = d?.ok === true || d?.has_write_permissions === true;
      if (ok) notify.success("Write permissions verified");
      else notify.error("Write permissions check failed", { description: d?.message ?? d?.error });
    },
    onError: (err) => notify.error("Could not validate write permissions", { description: formatApiDetail(err) }),
  });

  const deleteMutation = useMutation({
    mutationFn: () => api.delete(`/destinations/${id}`),
    onSuccess: () => navigate("/destinations"),
  });

  const connections = useMemo(() => connectionsForDestination(allConnections ?? [], id), [allConnections, id]);

  if (isLoading) {
    return (
      <Page>
        <Skeleton className="h-4 w-28" />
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
  if (!destination) {
    return (
      <Page>
        <DetailLoadError
          error={destinationQuery.error}
          what="Destination"
          backTo="/destinations"
          backLabel="Back to destinations"
          onRetry={() => destinationQuery.refetch()}
        />
      </Page>
    );
  }

  const connectorType: string = destination.connector_definition?.connector_type ?? "";
  // Unknown engines show their raw type rather than a generic "Database".
  const typeLabel =
    connector?.name ??
    destination.connector_definition?.connector_name ??
    (connectorKind(connectorType) === "generic" && connectorType ? connectorType : CONNECTOR_LABEL[connectorKind(connectorType)]);
  const connCfg: Record<string, string | undefined> = destination.connection_config ?? {};
  const extraCfg: Record<string, string | undefined> = destination.config ?? {};
  const ssh = destination.ssh_config ?? {};
  const isPg = isPostgresType(connectorType);
  // Catalog fields only make sense for Iceberg (or, with no type, a config that has a catalog).
  const isIceberg = connectorKind(connectorType) === "iceberg" || (!connectorType && !!connCfg.catalog_type);
  const connectionPassed = destination.connection_test_status === "success";
  const writePermsOk = destination.connection_config?.write_permissions_validated === true;

  const pgItems: KeyValueItem[] = [
    { label: "Host", value: destination.host, mono: true, copy: destination.host ?? undefined },
    { label: "Port", value: destination.port, mono: true },
    { label: "Database", value: destination.database_name, mono: true },
    { label: "Schema", value: destination.schema_name ?? extraCfg.schema_name, mono: true },
    { label: "Username", value: destination.username, mono: true },
    { label: "Password", value: destination.password ? "••••••••" : null, mono: true },
    { label: "TLS", value: destination.ssl_enabled ? "On" : "Off" },
    { label: "SSH tunnel", value: ssh.tunnel_host ? `${ssh.tunnel_host}:${ssh.tunnel_port ?? 22} · stored, not used` : "Off", mono: !!ssh.tunnel_host },
  ];

  const lakeItems: KeyValueItem[] = [
    { label: "Catalog type", value: connCfg.catalog_type, mono: true },
    { label: "Catalog name", value: connCfg.catalog_name, mono: true },
    { label: "Namespace", value: connCfg.namespace, mono: true },
    { label: "Warehouse", value: connCfg.warehouse, mono: true, copy: connCfg.warehouse ?? undefined, span: 2 },
    {
      label: "Catalog URI",
      value: connCfg.nessie_uri ?? connCfg.catalog_uri ?? connCfg.hive_uri ?? connCfg.sql_catalog_uri,
      mono: true,
      copy: connCfg.nessie_uri ?? connCfg.catalog_uri ?? connCfg.hive_uri ?? undefined,
    },
    ...(connCfg.nessie_ref ? [{ label: "Nessie ref", value: connCfg.nessie_ref, mono: true }] : []),
    ...(connCfg.s3_endpoint ? [{ label: "S3 endpoint", value: connCfg.s3_endpoint, mono: true, copy: connCfg.s3_endpoint, span: 2 as const }] : []),
    ...(connCfg.s3_region || connCfg.aws_region ? [{ label: "Region", value: connCfg.s3_region ?? connCfg.aws_region, mono: true }] : []),
    ...(connCfg.auth_mode ? [{ label: "Auth mode", value: connCfg.auth_mode, mono: true }] : []),
    ...(connCfg.parquet_compression ? [{ label: "Compression", value: connCfg.parquet_compression, mono: true }] : []),
    ...(connCfg.format_version ? [{ label: "Format version", value: `v${connCfg.format_version}`, mono: true }] : []),
    { label: "Write permissions", value: writePermsOk ? "Verified" : "Not verified" },
  ];

  const otherItems: KeyValueItem[] = [
    ...(destination.host
      ? [
          { label: "Host", value: destination.host, mono: true, copy: destination.host },
          { label: "Port", value: destination.port, mono: true },
          { label: "Database", value: destination.database_name, mono: true },
          { label: "Username", value: destination.username, mono: true },
          { label: "Password", value: destination.password ? "••••••••" : null, mono: true },
          { label: "TLS", value: destination.ssl_enabled ? "On" : "Off" },
        ]
      : []),
    ...configItems(connCfg, ["write_permissions_validated"]),
    { label: "Write permissions", value: writePermsOk ? "Verified" : "Not verified" },
  ];

  const remainingLakeItems = settings
    ? []
    : isPg
    ? configItems(extraCfg, ["schema_name", "write_mode", "schema_mapping", "snapshot_mode", "moved_at", "old_streams"])
    : !isIceberg
      ? configItems(extraCfg, ["schema_mapping"])
    : configItems(connCfg, [
        "catalog_type",
        "catalog_name",
        "namespace",
        "warehouse",
        "nessie_uri",
        "catalog_uri",
        "hive_uri",
        "sql_catalog_uri",
        "nessie_ref",
        "s3_endpoint",
        "s3_region",
        "aws_region",
        "auth_mode",
        "cdc_apply_strategy",
        "parquet_compression",
        "format_version",
        "snapshot_mode",
        "write_permissions_validated",
      ]);

  const schemaMapping = extraCfg.schema_mapping;
  const hasSchemaMapping = schemaMapping && typeof schemaMapping === "object" && Object.keys(schemaMapping).length > 0;

  return (
    <Page>
      <PageHeader
        back={{ to: "/destinations", label: "Destinations" }}
        icon={<SystemIcon type={connectorType} category="destination" size={20} />}
        title={destination.destination_name}
        meta={
          <>
            <ResourceStatusBadge status={destination.status} size="sm" />
            <span>{typeLabel}</span>
            <AbilityBadge connector={connector} />
            <ReachabilityBadge status={destination.connection_test_status} at={destination.connection_test_at} />
            <CopyableId value={destination.destination_id ?? id ?? ""} label="destination ID" />
          </>
        }
        actions={
          <Button onClick={() => testMutation.mutate()} loading={testMutation.isPending}>
            <Plug />
            Test connection
          </Button>
        }
        secondaryActions={[
          ...(settings
            ? []
            : [{ label: "Validate write permissions", icon: <ShieldCheck />, onSelect: () => validatePermsMutation.mutate(), loading: validatePermsMutation.isPending }]),
          { label: "Edit", icon: <Pencil />, href: `/destinations/${id}/edit` },
          { label: "Delete", icon: <Trash2 />, destructive: true, onSelect: () => setConfirmDelete(true) },
        ]}
      />

      {(testMutation.isSuccess || testMutation.isError) && (
        <TestOutcome subject="Destination" data={testMutation.data} error={testMutation.error} onDismiss={() => testMutation.reset()} />
      )}

      {isPg && <MoveWriter destinationId={id!} name={destination.destination_name} />}

      <StaleNotice queries={[destinationQuery, statsQuery, connsQuery]} />

      {destination.status === "draft" && !settings && (
        <InlineAlert tone="warning" title="Draft: finish these checks and the destination activates automatically">
          <ul className="mt-1.5 space-y-1.5">
            <li className="flex items-start gap-2">
              {connectionPassed ? <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-success" /> : <Circle className="mt-0.5 size-4 shrink-0 text-muted-foreground" />}
              <span className="min-w-0">
                Test the connection
                {!connectionPassed && (destination.connection_test_status === "failed" || destination.connection_test_status === "failure") && (
                  <span className="block break-words text-destructive">Last test failed: {destination.connection_test_error || "check the credentials"}</span>
                )}
                {!connectionPassed && !destination.connection_test_status && <span className="text-muted-foreground"> · not tested yet</span>}
              </span>
            </li>
            <li className="flex items-start gap-2">
              {writePermsOk ? <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-success" /> : <Circle className="mt-0.5 size-4 shrink-0 text-muted-foreground" />}
              <span className="flex flex-wrap items-center gap-2">
                Validate write permissions
                {!writePermsOk && (
                  <Button
                    size="xs"
                    variant="outline"
                    onClick={() => validatePermsMutation.mutate()}
                    loading={validatePermsMutation.isPending}
                    disabled={!connectionPassed}
                  >
                    Run now
                  </Button>
                )}
              </span>
            </li>
          </ul>
        </InlineAlert>
      )}

      <MetricStrip
        aria-label="Destination activity"
        metrics={[
          {
            label: "Connections",
            value: stats?.total_connections != null || allConnections ? formatNumber(stats?.total_connections ?? connections.length) : "—",
            hint: stats ? `${formatNumber(stats.active_connections)} active` : statsFailed ? "Stats unavailable" : undefined,
          },
          { label: "Changes applied", value: formatCompact(stats?.changes_applied), hint: statsFailed ? "Unavailable" : stats && stats.changes_applied == null ? "Not reported" : undefined },
          ...(settings ? [] : [{ label: "Write permissions", value: writePermsOk ? "Verified" : "Unverified" }]),
          { label: "Last commit", value: stats?.last_commit_at ? <RelativeTime date={stats.last_commit_at} /> : "—", hint: statsFailed ? "Unavailable" : stats && !stats.last_commit_at ? "Not reported" : undefined },
        ]}
      />

      <Section
        variant="panel"
        title="Configuration"
        actions={
          <Button variant="ghost" size="sm" asChild>
            <Link to={`/destinations/${id}/edit`}>
              <Pencil />
              Edit
            </Link>
          </Button>
        }
      >
        <KeyValue columns={3} items={settings ? settingItems(settings, connector) : isPg ? pgItems : isIceberg ? lakeItems : otherItems} />
      </Section>

      {remainingLakeItems.length > 0 && (
        <Section variant="panel" title="Additional options">
          <KeyValue columns={3} items={remainingLakeItems} />
        </Section>
      )}

      {hasSchemaMapping && (
        <Section title="Schema mapping">
          <CodeBlock title="schema_mapping" language="json" code={schemaMapping} />
        </Section>
      )}

      {(destination.connection_test_status === "failed" || destination.connection_test_status === "failure") && destination.connection_test_error && (
        <InlineAlert tone="error" title="Last connection test failed">
          <p className="break-words">{destination.connection_test_error}</p>
        </InlineAlert>
      )}

      <Section variant="panel" flush title="Connections writing here" description="Connections that write to this destination.">
        <UsedByConnections
          connections={connections}
          loading={connectionsLoading}
          error={connsFailed ? (connsQuery.error ?? true) : undefined}
          onRetry={() => connsQuery.refetch()}
          side="destination"
          self={{ name: destination.destination_name, type: connectorType }}
        />
      </Section>

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={setConfirmDelete}
        title={`Delete ${destination.destination_name}?`}
        description={
          !allConnections
            ? "Couldn't check which connections write to this destination. If any do, deleting it can stop their copying."
            : connections.length > 0
            ? `${connections.length} connection(s) write to this destination. Deleting it can stop their copying.`
            : "This removes the destination configuration. Data already written to it stays."
        }
        confirmLabel="Delete destination"
        onConfirm={async () => {
          try {
            await deleteMutation.mutateAsync();
          } catch (err) {
            notify.error("Could not delete destination", { description: formatApiDetail(err) });
            throw err;
          }
        }}
      />
    </Page>
  );
}
