import { useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Plug, Radar } from "lucide-react";
import { useWhenChanged } from "@/hooks/use-when-changed";
import { api, fetchList } from "@/lib/api";
import { notify } from "@/lib/toast";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { InlineAlert } from "@/components/ui/inline-alert";
import { EmptyState } from "@/components/ui/empty-state";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { ConnectorIcon } from "@/components/ui/connector-icon";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { statusKind } from "@/lib/status";
import { FieldGrid, FormField, HostPortGrid } from "@/pages/connectors/components/FormField";
import { SshTunnelFields, SslFields, type SslMode } from "@/pages/connectors/components/SecurityFields";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { connectionsForSource, isMysqlType, isPostgresType, type ConnectionRow } from "@/pages/connectors/components/connector-meta";
import { nullBlanks } from "@/pages/connections/components/drafts";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import { EditSystem } from "@/pages/connect/EditSystem";
import { settingsOf } from "@/pages/connect/api";
import { EngineOptions } from "./components/EngineOptions";
import { mongoConfig, mongoValues, NO_MONGO } from "./components/mongo-values";
import { signIn } from "./components/sign-in";
import { SchemaBrowser } from "./components/SchemaBrowser";
import { tablesFromCache } from "./components/schema-tables";
import { DetailLoadError } from "@/components/ui/error-state";

interface StreamRow {
  stream_id: string;
  stream_name: string;
  source_schema_name?: string;
  destination_schema_name?: string;
  primary_keys?: string | string[];
  is_enabled?: boolean;
}

const streamColumns: DataTableColumn<StreamRow>[] = [
  { id: "table", header: "Table", cell: (s) => s.stream_name, mono: true, mobile: "primary" },
  { id: "src", header: "Source schema", cell: (s) => s.source_schema_name ?? "—", mono: true, mobile: "secondary", mobileLabel: "Source" },
  {
    id: "pk",
    header: "Primary keys",
    cell: (s) => (Array.isArray(s.primary_keys) ? s.primary_keys.join(", ") : (s.primary_keys ?? "—")),
    mono: true,
    hideBelow: "lg",
    mobile: "secondary",
    mobileLabel: "PK",
  },
  { id: "dst", header: "Destination schema", cell: (s) => s.destination_schema_name ?? "—", mono: true, hideBelow: "lg", mobile: "hidden" },
  {
    id: "state",
    header: "State",
    cell: (s) => <StatusBadge kind={s.is_enabled !== false ? "healthy" : "paused"} label={s.is_enabled !== false ? "Enabled" : "Disabled"} variant="dot" size="sm" />,
    mobile: "status",
    width: "110px",
  },
];

export function EditSourcePage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const [form, setForm] = useState({
    name: "",
    host: "",
    port: "",
    database: "",
    username: "",
    password: "",
    ssl_enabled: false,
    publication: "",
    server_id: "",
    ...NO_MONGO,
    ssh_enabled: false,
    tunnel_host: "",
    tunnel_port: "22",
    tunnel_username: "",
    tunnel_auth_method: "key",
    tunnel_private_key: "",
    tunnel_password: "",
    tunnel_passphrase: "",
    tunnel_host_key: "",
    ssl_mode: "require",
    ssl_ca_cert: "",
    ssl_client_cert: "",
    ssl_client_key: "",
  });

  /** The form as loaded from the server, to tell whether there are unsaved edits. */
  const [baseline, setBaseline] = useState<string | null>(null);
  const dirty = baseline !== null && JSON.stringify(form) !== baseline;
  const { bypass, dialog: leaveDialog } = useUnsavedGuard(dirty);

  const { data: source, isLoading, error: loadError, refetch } = useQuery({
    queryKey: ["sources", id],
    queryFn: () => api.get(`/sources/${id}`).then((r) => r.data),
  });

  const { data: connections = [] } = useQuery<ConnectionRow[]>({
    queryKey: ["connections"],
    queryFn: () => fetchList("/connections", "connections"),
  });

  const connectorType: string = source?.connector_definition_type ?? "";
  const isPg = isPostgresType(connectorType);
  const isMysql = isMysqlType(connectorType);
  const isMongo = connectorType === "mongodb";

  useWhenChanged([source], () => {
    // Testing or discovering refetches the source; that must not overwrite what was typed.
    if (!source || dirty) return;
    const cfg = source.config ?? {};
    const ssh = source.ssh_config ?? {};
    const ssl = source.ssl_config ?? {};
    const next = {
      name: source.source_name ?? "",
      host: source.host ?? "",
      port: String(source.port ?? ""),
      database: source.database_name ?? "",
      username: source.username ?? "",
      password: "",
      ssl_enabled: source.ssl_enabled ?? false,
      publication: cfg.publication ?? "",
      server_id: String(cfg.server_id ?? ""),
      ...mongoValues(cfg),
      ssh_enabled: !!ssh.tunnel_host,
      tunnel_host: ssh.tunnel_host ?? "",
      tunnel_port: String(ssh.tunnel_port ?? "22"),
      tunnel_username: ssh.tunnel_username ?? "",
      tunnel_auth_method: ssh.tunnel_auth_method ?? "key",
      tunnel_private_key: ssh.tunnel_private_key ?? "",
      tunnel_password: "",
      tunnel_passphrase: "",
      tunnel_host_key: ssh.tunnel_host_key ?? "",
      ssl_mode: ssl.ssl_mode ?? "require",
      ssl_ca_cert: ssl.ssl_ca ?? ssl.ca_cert ?? "",
      ssl_client_cert: ssl.ssl_cert ?? ssl.client_cert ?? "",
      ssl_client_key: "", // never returned by the server; blank keeps the stored key
    };
    setForm(next);
    setBaseline(JSON.stringify(next));
  });

  const updateMutation = useMutation({
    mutationFn: () =>
      api.patch(`/sources/${id}`, {
        source_name: form.name,
        host: form.host,
        port: parseInt(form.port) || undefined,
        database_name: form.database,
        username: form.username,
        password: form.password || undefined,
        ssl_enabled: form.ssl_enabled,
        // The server merges these: a key left out is kept, null removes it.
        ssl_config: form.ssl_enabled
          ? {
              ssl_mode: form.ssl_mode,
              ssl_ca: form.ssl_ca_cert || null,
              ssl_cert: form.ssl_client_cert || null,
              ssl_key: form.ssl_client_key || undefined,
            }
          : {},
        ssh_config: form.ssh_enabled
          ? {
              tunnel_host: form.tunnel_host,
              tunnel_port: parseInt(form.tunnel_port) || 22,
              tunnel_username: form.tunnel_username,
              tunnel_auth_method: form.tunnel_auth_method,
              tunnel_private_key: form.tunnel_auth_method === "key" ? form.tunnel_private_key || undefined : undefined,
              tunnel_password: form.tunnel_auth_method === "password" ? form.tunnel_password || undefined : undefined,
              tunnel_passphrase: form.tunnel_auth_method === "key" ? form.tunnel_passphrase || undefined : undefined,
              tunnel_host_key: form.tunnel_host_key || null,
            }
          : {},
        config: {
          ...(isPg
            ? {
                publication: form.publication || null,
              }
            : {}),
          ...(isMysql ? { server_id: form.server_id ? parseInt(form.server_id) : null } : {}),
          // Older sources can have the spelling of the driver.
          ...(isMongo ? { ...nullBlanks(mongoConfig(form)), authSource: null, replicaSet: null, readPreference: null } : {}),
        },
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["sources", id] });
      notify.success("Source updated");
      bypass(() => navigate(`/sources/${id}`));
    },
  });

  const moved = baseline !== null && !form.password && signIn(form) !== signIn(JSON.parse(baseline));
  const saveNotes = (
    <>
      {moved && (
        <InlineAlert tone="warning" title="Enter the password again">
          The server, user or way to connect is different, so the stored password is not used for it.
        </InlineAlert>
      )}
      {updateMutation.isError && (
        <InlineAlert tone="error" title="Could not save source">
          {formatApiDetail(updateMutation.error)}
        </InlineAlert>
      )}
    </>
  );

  const testMutation = useMutation({
    mutationFn: () => api.post(`/sources/${id}/test-connection`).then((r) => r.data),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["sources", id] }),
  });

  const discoverMutation = useMutation({
    mutationFn: () => api.post(`/sources/${id}/discover-schemas`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["sources", id] });
      notify.success("Tables discovered");
    },
    onError: (err) => notify.error("Discovery failed", { description: formatApiDetail(err) }),
  });

  if (isLoading) {
    return (
      <Page width="medium">
        <Skeleton className="h-4 w-24" />
        <Skeleton className="h-7 w-64" />
        <Skeleton className="h-72 w-full" />
      </Page>
    );
  }
  if (!source) {
    return (
      <Page width="medium">
        <DetailLoadError error={loadError} what="Source" backTo="/sources" backLabel="Back to sources" onRetry={() => refetch()} />
      </Page>
    );
  }

  if (settingsOf(source)) return <EditSystem category="source" id={source.source_id} name={source.source_name} row={source} />;

  const relatedConnections = connectionsForSource(connections, id);
  const discoveredTables = tablesFromCache(source.discovery_cache);

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: `/sources/${id}`, label: source.source_name }}
        icon={<ConnectorIcon type={connectorType} framed size={20} />}
        title={`Edit ${source.source_name}`}
        secondaryActions={[
          { label: "Test connection", icon: <Plug />, onSelect: () => testMutation.mutate(), loading: testMutation.isPending },
          { label: "Discover tables", icon: <Radar />, onSelect: () => discoverMutation.mutate(), loading: discoverMutation.isPending },
        ]}
      />

      {(testMutation.isSuccess || testMutation.isError) && (
        <TestOutcome subject="Source" data={testMutation.data} error={testMutation.error} onDismiss={() => testMutation.reset()} />
      )}

      <Tabs defaultValue="connection">
        <TabsList>
          <TabsTrigger value="connection">Connection</TabsTrigger>
          <TabsTrigger value="cdc">Capture</TabsTrigger>
          <TabsTrigger value="streams">Connections ({relatedConnections.length})</TabsTrigger>
        </TabsList>

        <TabsContent value="connection" className="pt-2">
          <form
            onSubmit={(e) => {
              e.preventDefault();
              updateMutation.mutate();
            }}
            className="space-y-6"
          >
            <Section variant="panel" title="Connection">
              <div className="space-y-4">
                <FormField label="Source name" required>
                  {({ id: fid }) => <Input id={fid} value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} required />}
                </FormField>
                <HostPortGrid>
                  <FormField label="Host" required>
                    {({ id: fid }) => <Input id={fid} className="font-mono" value={form.host} onChange={(e) => setForm({ ...form, host: e.target.value })} required />}
                  </FormField>
                  <FormField label="Port" required>
                    {({ id: fid }) => <Input id={fid} type="number" value={form.port} onChange={(e) => setForm({ ...form, port: e.target.value })} required />}
                  </FormField>
                </HostPortGrid>
                <FormField label={isMongo ? "Database / auth DB" : "Database"} required={!isMongo}>
                  {({ id: fid }) => <Input id={fid} className="font-mono" value={form.database} onChange={(e) => setForm({ ...form, database: e.target.value })} />}
                </FormField>
              </div>
            </Section>

            <Section variant="panel" title="Authentication">
              <FieldGrid>
                <FormField label="Username">
                  {({ id: fid }) => <Input id={fid} className="font-mono" value={form.username} onChange={(e) => setForm({ ...form, username: e.target.value })} />}
                </FormField>
                <FormField label="Password" hint="Leave blank to keep the current password.">
                  {({ id: fid, ...a11y }) => (
                    <Input id={fid} {...a11y} type="password" autoComplete="new-password" value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} />
                  )}
                </FormField>
              </FieldGrid>
            </Section>

            <Section variant="panel" title="Security and pool">
              <SslFields
                value={{
                  ssl_enabled: form.ssl_enabled,
                  ssl_mode: form.ssl_mode as SslMode,
                  ssl_ca: form.ssl_ca_cert,
                  ssl_cert: form.ssl_client_cert,
                  ssl_key: form.ssl_client_key,
                }}
                onChange={(p) =>
                  setForm((f) => ({
                    ...f,
                    ...(p.ssl_enabled !== undefined ? { ssl_enabled: p.ssl_enabled } : {}),
                    ...(p.ssl_mode !== undefined ? { ssl_mode: p.ssl_mode } : {}),
                    ...(p.ssl_ca !== undefined ? { ssl_ca_cert: p.ssl_ca } : {}),
                    ...(p.ssl_cert !== undefined ? { ssl_client_cert: p.ssl_cert } : {}),
                    ...(p.ssl_key !== undefined ? { ssl_client_key: p.ssl_key } : {}),
                  }))
                }
                idPrefix="edit-src"
                
              />
              <SshTunnelFields
                value={form}
                onChange={(p) => setForm((f) => ({ ...f, ...p }))}
                idPrefix="edit-src"
                keepSecretsHint
                sourceType={connectorType}
              />
            </Section>

            {saveNotes}

            <WizardFooter
              start={
                <Button type="button" variant="outline" onClick={() => navigate(`/sources/${id}`)}>
                  Cancel
                </Button>
              }
            >
              <Button type="submit" loading={updateMutation.isPending}>
                Save changes
              </Button>
            </WizardFooter>
          </form>
        </TabsContent>

        <TabsContent value="cdc" className="pt-2">
          <form
            onSubmit={(e) => {
              e.preventDefault();
              updateMutation.mutate();
            }}
            className="space-y-6"
          >
            {isMongo ? (
              <>
                <InlineAlert tone="info">Capture needs MongoDB 4.0 or newer, as a replica set or a sharded cluster.</InlineAlert>
                <EngineOptions
                  type="mongodb"
                  value={form}
                  onChange={(p) => setForm((f) => ({ ...f, ...p }))}
                  members={form.members}
                  onMembers={(members) => setForm((f) => ({ ...f, members }))}
                />
              </>
            ) : (
              <Section variant="panel" title="Capture settings">
                <div className="space-y-4">
                  {isPg && (
                    <FormField
                      label="Publication"
                      optional
                      hint="Only the tables of this publication are listed when the source is searched. Capture makes its own publication and replication slot."
                    >
                      {({ id: fid }) => <Input id={fid} className="font-mono" value={form.publication} onChange={(e) => setForm({ ...form, publication: e.target.value })} />}
                    </FormField>
                  )}
  
                  {isMysql && (
                    <>
                      <InlineAlert tone="info">
                        MySQL CDC reads the binary log. Make sure <code>binlog_format=ROW</code> and <code>binlog_row_image=FULL</code> are enabled.
                      </InlineAlert>
                      <FormField label="Server ID" hint="Unique replica ID across all connectors reading this MySQL server." className="sm:max-w-xs">
                        {({ id: fid, ...a11y }) => (
                          <Input id={fid} {...a11y} type="number" value={form.server_id} onChange={(e) => setForm({ ...form, server_id: e.target.value })} placeholder="1234" />
                        )}
                      </FormField>
                    </>
                  )}
  
                  {!isPg && !isMysql && (
                    <p className="text-ui text-muted-foreground">No CDC-specific settings for this connector type.</p>
                  )}
                </div>
              </Section>
            )}

            {saveNotes}

            <WizardFooter
              start={
                <Button type="button" variant="outline" onClick={() => navigate(`/sources/${id}`)}>
                  Cancel
                </Button>
              }
            >
              <Button type="submit" loading={updateMutation.isPending}>
                Save capture settings
              </Button>
            </WizardFooter>
          </form>
        </TabsContent>

        <TabsContent value="streams" className="space-y-6 pt-2">
          {relatedConnections.length === 0 ? (
            <EmptyState
              title="No connections use this source"
              description="Create a connection to choose tables and start copying."
              size="sm"
              action={
                <Button size="sm" asChild>
                  <Link to="/connections/new">New connection</Link>
                </Button>
              }
            />
          ) : (
            relatedConnections.map((conn) => <ConnectionStreams key={conn.connection_id} conn={conn} />)
          )}

          {discoveredTables.length > 0 && (
            <Section title="Discovered tables">
              <SchemaBrowser tables={discoveredTables} />
            </Section>
          )}
        </TabsContent>
      </Tabs>
      {leaveDialog}
    </Page>
  );
}

function ConnectionStreams({ conn }: { conn: ConnectionRow }) {
  const { data: streams = [], isLoading } = useQuery<StreamRow[]>({
    queryKey: ["streams", conn.connection_id],
    queryFn: () => fetchList(`/streams/connections/${conn.connection_id}/streams`, "streams"),
  });

  return (
    <Section
      variant="panel"
      flush
      title={
        <Link to={`/connections/${conn.connection_id}`} className="hover:text-accent-text hover:underline">
          {conn.connection_name}
        </Link>
      }
      actions={<StatusBadge kind={statusKind(conn.status)} label={conn.status ? conn.status.charAt(0).toUpperCase() + conn.status.slice(1) : undefined} size="sm" />}
    >
      <DataTable
        variant="bare"
        density="compact"
        caption={`Tables of ${conn.connection_name}`}
        data={streams}
        columns={streamColumns}
        rowKey={(s) => s.stream_id}
        loading={isLoading}
        skeletonRows={2}
        empty={<p className="px-4 py-6 text-ui text-muted-foreground">No streams configured for this connection.</p>}
      />
    </Section>
  );
}
