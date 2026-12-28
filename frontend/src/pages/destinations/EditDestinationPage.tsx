import { useState } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Plug } from "lucide-react";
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
import { ConnectorIcon } from "@/components/ui/connector-icon";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { Label } from "@/components/ui/label";
import { FieldGrid, FormField, HostPortGrid } from "@/pages/connectors/components/FormField";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { UsedByConnections } from "@/pages/connectors/components/UsedByConnections";
import { connectionsForDestination, isPostgresType, type ConnectionRow } from "@/pages/connectors/components/connector-meta";
import IcebergDestinationForm from "@/components/iceberg/IcebergDestinationForm";
import { EditSystem } from "@/pages/connect/EditSystem";
import { settingsOf } from "@/pages/connect/api";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import {
  ICEBERG_DEFAULTS,
  buildConnectionConfig,
  validateIcebergForm,
  type IcebergDestinationConfig,
} from "@/lib/iceberg-config";
import { DetailLoadError } from "@/components/ui/error-state";

export function EditDestinationPage() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const [pgForm, setPgForm] = useState({
    name: "",
    host: "",
    port: "5432",
    database: "",
    schema_name: "public",
    username: "",
    password: "",
    ssl_enabled: false,
  });

  const [icebergForm, setIcebergForm] = useState<IcebergDestinationConfig & { name: string }>({
    name: "",
    ...ICEBERG_DEFAULTS,
  });

  /** The forms as loaded from the server, to tell whether there are unsaved edits. */
  const [baseline, setBaseline] = useState<string | null>(null);
  const dirty = baseline !== null && JSON.stringify([pgForm, icebergForm]) !== baseline;
  const { bypass, dialog: leaveDialog } = useUnsavedGuard(dirty);

  const { data: dest, isLoading, error: loadError, refetch } = useQuery({
    queryKey: ["destinations", id],
    queryFn: () => api.get(`/destinations/${id}`).then((r) => r.data),
  });

  const { data: connections = [], isLoading: connectionsLoading } = useQuery<ConnectionRow[]>({
    queryKey: ["connections"],
    queryFn: () => fetchList("/connections", "connections"),
  });

  const destType: string = dest?.connector_definition?.connector_type ?? dest?.connector_type ?? dest?.type ?? "";
  const isPg = isPostgresType(destType);

  useWhenChanged([dest, isPg], () => {
    // Testing the connection refetches the destination; that must not overwrite what was typed.
    if (!dest || dirty) return;
    const cfg = dest.connection_config ?? dest.config ?? {};
    let nextPg = pgForm;
    let nextIceberg = icebergForm;
    if (isPg) {
      nextPg = {
        name: dest.destination_name ?? dest.name ?? "",
        host: dest.host ?? cfg.host ?? "",
        port: String(dest.port ?? cfg.port ?? "5432"),
        database: dest.database_name ?? cfg.database_name ?? "",
        schema_name: cfg.schema_name ?? cfg.default_schema ?? "public",
        username: dest.username ?? cfg.username ?? "",
        password: "",
        ssl_enabled: dest.ssl_enabled ?? false,
      };
    } else {
      nextIceberg = {
        ...ICEBERG_DEFAULTS,
        ...cfg,
        name: dest.destination_name ?? dest.name ?? "",
        warehouse: cfg.warehouse ?? cfg.storage ?? "",
        aws_secret_access_key: "",
      };
    }
    setPgForm(nextPg);
    setIcebergForm(nextIceberg);
    setBaseline(JSON.stringify([nextPg, nextIceberg]));
  });

  // Settings for a tunnel from before. No writer uses one, so a save takes them away.
  const oldTunnel = dest?.ssh_config?.tunnel_host ? { ssh_config: {} } : {};
  // The stored password is only sent to the server it was entered for.
  const moved =
    isPg &&
    !!dest &&
    !pgForm.password &&
    (pgForm.host !== (dest.host ?? "") || pgForm.port !== String(dest.port ?? "5432") || pgForm.username !== (dest.username ?? "") || pgForm.ssl_enabled !== (dest.ssl_enabled ?? false));

  const storedConfig = dest?.connection_config ?? dest?.config ?? {};
  const icebergErrors = isPg
    ? []
    : validateIcebergForm(icebergForm, { secretStored: !!storedConfig.aws_access_key_id, sqlStored: storedConfig.catalog_type === "sql" });

  const updateMutation = useMutation({
    mutationFn: () => {
      if (isPg) {
        return api.patch(`/destinations/${id}`, {
          destination_name: pgForm.name,
          host: pgForm.host,
          port: parseInt(pgForm.port) || undefined,
          database_name: pgForm.database,
          username: pgForm.username,
          password: pgForm.password || undefined,
          ssl_enabled: pgForm.ssl_enabled,
          ...oldTunnel,
          config: { schema_name: pgForm.schema_name },
        });
      }
      const { name, ...settings } = icebergForm;
      return api.patch(`/destinations/${id}`, {
        destination_name: name,
        ...oldTunnel,
        config: buildConnectionConfig(settings),
      });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["destinations", id] });
      notify.success("Destination updated");
      bypass(() => navigate(`/destinations/${id}`));
    },
  });

  const testMutation = useMutation({
    mutationFn: () => api.post(`/destinations/${id}/test-connection`).then((r) => r.data),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["destinations", id] }),
  });

  if (isLoading) {
    return (
      <Page width="medium">
        <Skeleton className="h-4 w-28" />
        <Skeleton className="h-7 w-64" />
        <Skeleton className="h-72 w-full" />
      </Page>
    );
  }
  if (!dest) {
    return (
      <Page width="medium">
        <DetailLoadError error={loadError} what="Destination" backTo="/destinations" backLabel="Back to destinations" onRetry={() => refetch()} />
      </Page>
    );
  }
  if (settingsOf(dest)) {
    return <EditSystem category="destination" id={dest.destination_id} name={dest.destination_name} row={dest} />;
  }

  const name = dest.destination_name ?? dest.name ?? "Destination";
  const relatedConnections = connectionsForDestination(connections, id);

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: `/destinations/${id}`, label: name }}
        icon={<ConnectorIcon type={destType} framed size={20} />}
        title={`Edit ${name}`}
        secondaryActions={[{ label: "Test connection", icon: <Plug />, onSelect: () => testMutation.mutate(), loading: testMutation.isPending }]}
      />

      {(testMutation.isSuccess || testMutation.isError) && (
        <TestOutcome subject="Destination" data={testMutation.data} error={testMutation.error} onDismiss={() => testMutation.reset()} />
      )}

      <Tabs defaultValue="config">
        <TabsList>
          <TabsTrigger value="config">Configuration</TabsTrigger>
          <TabsTrigger value="connections">Connections ({relatedConnections.length})</TabsTrigger>
        </TabsList>

        <TabsContent value="config" className="pt-2">
          <form
            onSubmit={(e) => {
              e.preventDefault();
              updateMutation.mutate();
            }}
            className="space-y-6"
          >
            {isPg ? (
              <>
                <Section variant="panel" title="Connection">
                  <div className="space-y-4">
                    <FormField label="Destination name" required>
                      {({ id: fid }) => <Input id={fid} value={pgForm.name} onChange={(e) => setPgForm({ ...pgForm, name: e.target.value })} required />}
                    </FormField>
                    <HostPortGrid>
                      <FormField label="Host" required>
                        {({ id: fid }) => <Input id={fid} className="font-mono" value={pgForm.host} onChange={(e) => setPgForm({ ...pgForm, host: e.target.value })} required />}
                      </FormField>
                      <FormField label="Port">
                        {({ id: fid }) => <Input id={fid} type="number" value={pgForm.port} onChange={(e) => setPgForm({ ...pgForm, port: e.target.value })} />}
                      </FormField>
                    </HostPortGrid>
                    <FieldGrid>
                      <FormField label="Database">
                        {({ id: fid }) => <Input id={fid} className="font-mono" value={pgForm.database} onChange={(e) => setPgForm({ ...pgForm, database: e.target.value })} />}
                      </FormField>
                      <FormField label="Schema">
                        {({ id: fid }) => <Input id={fid} className="font-mono" value={pgForm.schema_name} onChange={(e) => setPgForm({ ...pgForm, schema_name: e.target.value })} placeholder="public" />}
                      </FormField>
                    </FieldGrid>
                  </div>
                </Section>

                <Section variant="panel" title="Authentication">
                  <FieldGrid>
                    <FormField label="Username">
                      {({ id: fid }) => <Input id={fid} className="font-mono" value={pgForm.username} onChange={(e) => setPgForm({ ...pgForm, username: e.target.value })} />}
                    </FormField>
                    <FormField label="Password" hint="Leave blank to keep the current password.">
                      {({ id: fid, ...a11y }) => (
                        <Input id={fid} {...a11y} type="password" autoComplete="new-password" value={pgForm.password} onChange={(e) => setPgForm({ ...pgForm, password: e.target.value })} />
                      )}
                    </FormField>
                  </FieldGrid>
                </Section>

                <Section variant="panel" title="Security">
                  <div className="space-y-2">
                    <div className="flex items-center justify-between gap-4 pb-2">
                      <Label htmlFor="edit-dst-ssl">Encrypt the connection with TLS</Label>
                      <Switch id="edit-dst-ssl" checked={pgForm.ssl_enabled} onCheckedChange={(v) => setPgForm({ ...pgForm, ssl_enabled: v })} />
                    </div>
                  </div>
                </Section>
              </>
            ) : (
              <>
                <Section variant="panel" title="Name">
                  <FormField label="Destination name" required>
                    {({ id: fid }) => <Input id={fid} value={icebergForm.name} onChange={(e) => setIcebergForm({ ...icebergForm, name: e.target.value })} required />}
                  </FormField>
                </Section>
                <p className="text-xs text-muted-foreground">
                  The secret access key is never shown. Leave it blank to keep the stored one. If you change an address, enter the keys again.
                </p>
                <IcebergDestinationForm
                  form={icebergForm}
                  setForm={(next) => setIcebergForm({ ...next, name: icebergForm.name })}
                />
                {icebergErrors.length > 0 && (
                  <ul role="alert" className="text-xs text-[var(--status-failed)]">
                    {icebergErrors.map((e) => (
                      <li key={e}>{e}</li>
                    ))}
                  </ul>
                )}

              </>
            )}

            {moved && (
              <InlineAlert tone="warning" title="Enter the password again">
                The server, user or TLS setting is different, so the stored password is not used for it.
              </InlineAlert>
            )}
            {oldTunnel.ssh_config && (
              <InlineAlert tone="warning" title="SSH tunnel settings are stored but not used">
                No writer connects through a tunnel. Saving removes these settings.
              </InlineAlert>
            )}

            {updateMutation.isError && (
              <InlineAlert tone="error" title="Could not save destination">
                {formatApiDetail(updateMutation.error)}
              </InlineAlert>
            )}

            <WizardFooter
              start={
                <Button type="button" variant="outline" onClick={() => navigate(`/destinations/${id}`)}>
                  Cancel
                </Button>
              }
            >
              <Button type="submit" loading={updateMutation.isPending} disabled={icebergErrors.length > 0}>
                Save changes
              </Button>
            </WizardFooter>
          </form>
        </TabsContent>

        <TabsContent value="connections" className="pt-2">
          <Section variant="panel" flush title="Connections writing here">
            <UsedByConnections connections={relatedConnections} loading={connectionsLoading} side="destination" self={{ name, type: destType }} />
          </Section>
        </TabsContent>
      </Tabs>
      {leaveDialog}
    </Page>
  );
}
