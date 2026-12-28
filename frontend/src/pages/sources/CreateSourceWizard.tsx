import { useState } from "react";
import { useNavigate } from "react-router-dom";
import { useMutation, useQuery } from "@tanstack/react-query";
import { Plug, Radar } from "lucide-react";
import { api, fetchAll } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { formatNumber } from "@/lib/utils";
import { discardRecord, nullBlanks } from "@/pages/connections/components/drafts";
import { useUnsavedGuard } from "@/pages/connections/components/unsaved-guard";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Stepper, type StepperStep } from "@/components/ui/stepper";
import { WizardFooter } from "@/components/ui/wizard-footer";
import { InlineAlert } from "@/components/ui/inline-alert";
import { ConnectorIcon } from "@/components/ui/connector-icon";
import { builtIn } from "@/pages/connect/api";
import { TypePicker } from "@/pages/connect/TypePicker";
import { PrepareSource } from "./components/PrepareSource";
import { FieldGrid, FormField, HostPortGrid } from "@/pages/connectors/components/FormField";
import { SshTunnelFields, SslFields, type SslMode } from "@/pages/connectors/components/SecurityFields";
import { TestOutcome } from "@/pages/connectors/components/TestOutcome";
import { EngineOptions } from "./components/EngineOptions";
import { mongoConfig } from "./components/mongo-values";
import { DB_DEFAULT_PORT, isMysqlType, isPostgresType } from "@/pages/connectors/components/connector-meta";
import type { ConnectorDefinition, SchemaRecord, TableRecord, TestAnswer } from "@/lib/records";

const STEPS: StepperStep[] = [
  { id: "connector", label: "Connector" },
  { id: "configure", label: "Configure" },
  { id: "test", label: "Test connection" },
  { id: "discover", label: "Discover tables" },
];

type FieldErrors = Partial<Record<"name" | "host" | "port" | "database" | "username" | "password", string>>;

export function CreateSourceWizard() {
  const navigate = useNavigate();
  const [step, setStep] = useState(0);
  const [connectorType, setConnectorType] = useState("");
  const [errors, setErrors] = useState<FieldErrors>({});
  const [form, setForm] = useState({
    name: "",
    host: "",
    port: "3306",
    database: "",
    username: "",
    password: "",
    ssl_enabled: false,
    ssl_mode: "require" as SslMode,
    ssl_ca: "",
    ssl_cert: "",
    ssl_key: "",
    ssh_enabled: false,
    tunnel_host: "",
    tunnel_port: "22",
    tunnel_username: "",
    tunnel_auth_method: "password" as string,
    tunnel_password: "",
    tunnel_private_key: "",
    tunnel_passphrase: "",
    tunnel_host_key: "",
    auth_source: "admin",
    replica_set: "",
    read_preference: "",
    extra_uri_params: "",
    sample_size: "500",
    publication: "",
    server_id: "",
  });

  const chooseType = (type: string) => {
    setConnectorType(type);
    setForm((f) => ({
      ...f,
      // A port that was typed stays; the usual port of another type does not.
      port: !f.port || Object.values(DB_DEFAULT_PORT).includes(f.port) ? (DB_DEFAULT_PORT[type] ?? "3306") : f.port,
      server_id: isMysqlType(type) && !f.server_id ? String(Math.floor(Math.random() * 4294967295) + 1) : f.server_id,
    }));
  };

  const [mongoExtraHosts, setMongoExtraHosts] = useState<Array<{ host: string; port: string }>>([]);
  /** The source saved on the server, once "Create & test" has run. */
  const [created, setCreated] = useState<{ id: string; name: string; connectorType: string } | null>(null);
  const sourceId = created?.id ?? null;
  const [testResult, setTestResult] = useState<TestAnswer | null>(null);
  const [tunnelTestResult, setTunnelTestResult] = useState<TestAnswer | null>(null);
  const [tables, setTables] = useState<TableRecord[]>([]);

  const { data: connectors = [] } = useQuery({
    queryKey: ["connector-definitions", "all"],
    queryFn: () => fetchAll<ConnectorDefinition>("/connector-definitions", "connectors"),
  });

  const selectedConnector = connectors.find((c) => c.category === "source" && (c.connector_type ?? c.type) === connectorType);
  const isPg = isPostgresType(connectorType);
  const isMongo = connectorType === "mongodb";
  const isMysql = isMysqlType(connectorType);

  const buildPayload = () => ({
        source_name: form.name,
        connector_definition_id: selectedConnector?.connector_id,
        connector_version: selectedConnector?.latest_version ?? "1.0.0",
        host: form.host,
        port: parseInt(form.port),
        database_name: form.database,
        username: form.username,
        password: form.password,
        ssl_enabled: form.ssl_enabled,
        ssl_config: form.ssl_enabled
          ? {
              ssl_mode: form.ssl_mode,
              ssl_ca: form.ssl_ca || undefined,
              ssl_cert: form.ssl_cert || undefined,
              ssl_key: form.ssl_key || undefined,
            }
          : {},
        ssh_config: form.ssh_enabled
          ? {
              tunnel_host: form.tunnel_host || undefined,
              tunnel_port: form.tunnel_port ? parseInt(form.tunnel_port) : 22,
              tunnel_username: form.tunnel_username || undefined,
              tunnel_auth_method: form.tunnel_auth_method,
              tunnel_password: form.tunnel_auth_method === "password" ? form.tunnel_password || undefined : undefined,
              tunnel_private_key: form.tunnel_auth_method === "key" ? form.tunnel_private_key || undefined : undefined,
              tunnel_passphrase: form.tunnel_auth_method === "key" ? form.tunnel_passphrase || undefined : undefined,
              tunnel_host_key: form.tunnel_host_key || undefined,
            }
          : {},
        config: {
          ...(isPg && form.publication.trim() ? { publication: form.publication.trim() } : {}),
          ...(isMysql ? { server_id: form.server_id ? parseInt(form.server_id) : undefined } : {}),
          ...(isMongo ? mongoConfig({ ...form, members: mongoExtraHosts }) : {}),
        },
  });

  /** Creates the source; after that, saving again updates the same record. */
  const saveMutation = useMutation({
    mutationFn: async () => {
      const payload = buildPayload();
      if (created && created.connectorType === connectorType) {
        const { password, ssl_config, ssh_config, config, ...rest } = payload;
        await api.patch(`/sources/${created.id}`, {
          ...rest,
          connector_definition_id: undefined, // fixed once created
          password: password || undefined,
          ssl_config: nullBlanks(ssl_config),
          ssh_config: nullBlanks(ssh_config),
          config: nullBlanks(config),
        });
        return { ...created, name: form.name };
      }
      if (created) {
        // A source cannot change engine, so the old one is replaced.
        await discardRecord("sources", created.id, created.name);
        setCreated(null);
      }
      const { data } = await api.post("/sources", payload);
      return { id: data.source_id ?? data.id, name: form.name, connectorType };
    },
    onSuccess: (saved) => {
      setCreated(saved);
      setTestResult(null);
      testMutation.reset();
      setTables([]);
      discoverMutation.reset();
      setStep(2);
    },
  });

  const dirty = !!sourceId || !!(form.name || form.host || form.database || form.username || form.password);
  const { bypass, dialog: leaveDialog } = useUnsavedGuard(
    dirty,
    created
      ? {
          title: "Leave setup?",
          description: `"${created.name}" has already been saved. Keep it in Sources, or delete it. Changes made since it was saved are lost.`,
          leaveLabel: "Keep source",
          discard: { label: "Delete source", run: () => discardRecord("sources", created.id, created.name) },
        }
      : { title: "Discard this source?", description: "Nothing has been saved yet." },
  );

  const testMutation = useMutation({
    mutationFn: () => api.post(`/sources/${sourceId}/test-connection`),
    onSuccess: (res) => setTestResult(res.data),
  });

  const tunnelTestMutation = useMutation({
    // Always tests what is in the form, which may be newer than the saved source.
    mutationFn: () =>
      api.post("/sources/test-tunnel", {
        ssh_config: {
          tunnel_host: form.tunnel_host,
          tunnel_port: form.tunnel_port ? parseInt(form.tunnel_port) : 22,
          tunnel_username: form.tunnel_username,
          tunnel_auth_method: form.tunnel_auth_method,
          tunnel_password: form.tunnel_auth_method === "password" ? form.tunnel_password : undefined,
          tunnel_private_key: form.tunnel_auth_method === "key" ? form.tunnel_private_key : undefined,
          tunnel_passphrase: form.tunnel_auth_method === "key" ? form.tunnel_passphrase : undefined,
          tunnel_host_key: form.tunnel_host_key || undefined,
        },
      }),
    onSuccess: (res) => setTunnelTestResult(res.data),
    onError: (err) => setTunnelTestResult({ status: "failure", message: formatApiDetail(err) }),
  });

  const discoverMutation = useMutation({
    mutationFn: () => api.post(`/sources/${sourceId}/discover-schemas`),
    onSuccess: (res) => {
      const data = res.data;
      if (Array.isArray(data?.tables)) setTables(data.tables);
      else if (Array.isArray(data?.schemas)) {
        const flat = data.schemas.flatMap((s: SchemaRecord) => (s.tables ?? []).map((t) => ({ ...t, schema_name: s.schema_name, name: t.table_name ?? t.name })));
        setTables(flat);
      } else if (Array.isArray(data)) setTables(data);
      else setTables([]);
    },
  });

  const setField = <K extends keyof typeof form>(key: K, value: (typeof form)[K]) => {
    setForm((f) => ({ ...f, [key]: value }));
    if (key in errors) setErrors((e) => ({ ...e, [key]: undefined }));
  };

  const validateConfigure = () => {
    const next: FieldErrors = {};
    if (!form.name.trim()) next.name = "Enter a name for this source.";
    if (!form.host.trim()) next.host = "Enter a host name or IP address.";
    if (!form.port.trim()) next.port = "Enter a port number.";
    if (!form.database.trim()) next.database = "Enter a database name.";
    if (!form.username.trim()) next.username = "Enter a username.";
    setErrors(next);
    return Object.keys(next).length === 0;
  };

  const handleNext = () => {
    if (step === 0 && connectorType) {
      if (builtIn("source", connectorType)) setStep(1);
      else navigate(`/sources/new/${connectorType}`);
    }
    else if (step === 1) {
      if (validateConfigure()) saveMutation.mutate();
    } else if (step === 2) setStep(3);
    else if (step === 3) bypass(() => navigate(`/sources/${sourceId}`));
  };

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: "/sources", label: "Sources" }}
        icon={connectorType ? <ConnectorIcon type={connectorType} framed size={20} /> : undefined}
        title="New source"
      />

      <Stepper steps={STEPS} current={step} onStepClick={(i) => i < step && setStep(i)} />

      {step === 0 && (
        <Section title="Choose a source connector" description="Select the system to capture changes from.">
          <TypePicker category="source" value={connectorType} onChange={chooseType} />
        </Section>
      )}

      {step === 1 && (
        <div className="space-y-6">
          <PrepareSource type={connectorType} />
          <Section variant="panel" title="Connection">
            <div className="space-y-4">
              <FormField label="Source name" required error={errors.name}>
                {({ id, ...a11y }) => (
                  <Input id={id} {...a11y} value={form.name} onChange={(e) => setField("name", e.target.value)} placeholder="Orders production DB" />
                )}
              </FormField>
              <HostPortGrid>
                <FormField label="Host" required error={errors.host}>
                  {({ id, ...a11y }) => (
                    <Input id={id} {...a11y} className="font-mono" value={form.host} onChange={(e) => setField("host", e.target.value)} placeholder="db.internal.example.com" />
                  )}
                </FormField>
                <FormField label="Port" required error={errors.port}>
                  {({ id, ...a11y }) => (
                    <Input id={id} {...a11y} inputMode="numeric" value={form.port} onChange={(e) => setField("port", e.target.value)} />
                  )}
                </FormField>
              </HostPortGrid>
              <FormField label="Database" required error={errors.database}>
                {({ id, ...a11y }) => (
                  <Input id={id} {...a11y} className="font-mono" value={form.database} onChange={(e) => setField("database", e.target.value)} />
                )}
              </FormField>
            </div>
          </Section>

          <Section variant="panel" title="Authentication">
            <FieldGrid>
              <FormField label="Username" required error={errors.username}>
                {({ id, ...a11y }) => (
                  <Input id={id} {...a11y} className="font-mono" value={form.username} onChange={(e) => setField("username", e.target.value)} />
                )}
              </FormField>
              <FormField label="Password" required>
                {({ id }) => (
                  <Input id={id} type="password" autoComplete="new-password" value={form.password} onChange={(e) => setField("password", e.target.value)} />
                )}
              </FormField>
            </FieldGrid>
          </Section>

          <EngineOptions
            type={connectorType}
            value={form}
            onChange={(patch) => setForm((f) => ({ ...f, ...patch }))}
            members={mongoExtraHosts}
            onMembers={setMongoExtraHosts}
          />

          <Section variant="panel" title="Security and advanced">
            <SslFields value={form} onChange={(p) => setForm((f) => ({ ...f, ...p }))} idPrefix="new-src" />
            <SshTunnelFields
              value={form}
              onChange={(p) => setForm((f) => ({ ...f, ...p }))}
              idPrefix="new-src"
              sourceType={connectorType}
              tunnelTest={{
                onTest: () => {
                  setTunnelTestResult(null);
                  tunnelTestMutation.mutate();
                },
                pending: tunnelTestMutation.isPending,
                result: tunnelTestResult,
              }}
            />
          </Section>

          {saveMutation.isError && (
            <InlineAlert tone="error" title={sourceId ? "Could not update source" : "Could not create source"}>
              {formatApiDetail(saveMutation.error)}
            </InlineAlert>
          )}
        </div>
      )}

      {step === 2 && (
        <Section variant="panel" title="Test connectivity" description="Verify that the control plane can reach the database with these credentials.">
          <div className="space-y-4">
            {(testResult || testMutation.isError) && (
              <TestOutcome subject="Source" data={testResult} error={testMutation.error} />
            )}
            <Button onClick={() => testMutation.mutate()} loading={testMutation.isPending}>
              <Plug />
              {testResult ? "Run test again" : "Run test"}
            </Button>
          </div>
        </Section>
      )}

      {step === 3 && (
        <Section variant="panel" title="Discover tables" description="Read available tables so connections can choose tables from this source.">
          {tables.length === 0 ? (
            <div className="space-y-3">
              {discoverMutation.isError && (
                <InlineAlert tone="error" title="Discovery failed">
                  {formatApiDetail(discoverMutation.error)}
                </InlineAlert>
              )}
              <Button onClick={() => discoverMutation.mutate()} loading={discoverMutation.isPending}>
                <Radar />
                Discover tables
              </Button>
            </div>
          ) : (
            <div className="space-y-3">
              <p className="num text-ui text-muted-foreground">
                {tables.length} {tables.length === 1 ? "table" : "tables"} found. You choose which to sync when you create a connection.
              </p>
              <ul className="max-h-72 divide-y divide-border-subtle overflow-y-auto rounded-lg border border-border">
                {tables.map((t) => {
                  const name = t.name ?? t.table_name ?? "";
                  return (
                    <li key={`${t.schema_name ?? ""}.${name}`} className="flex min-h-10 items-center gap-3 px-3.5 py-2">
                      <span className="min-w-0 truncate font-mono text-xs text-foreground">{name}</span>
                      {t.row_count != null && <span className="num ml-auto shrink-0 text-xs text-muted-foreground">{t.row_count_estimated ? "about " : ""}{formatNumber(t.row_count)} rows</span>}
                    </li>
                  );
                })}
              </ul>
            </div>
          )}
        </Section>
      )}

      {step === 0 && !connectorType && (
        <p id="wizard-blocked" className="text-ui text-muted-foreground">
          Select a connector to continue.
        </p>
      )}

      <WizardFooter
        start={
          <Button variant="outline" onClick={() => (step > 0 ? setStep(step - 1) : navigate("/sources"))}>
            {step === 0 ? "Cancel" : "Back"}
          </Button>
        }
      >
        <Button
          onClick={handleNext}
          loading={step === 1 && saveMutation.isPending}
          disabled={step === 0 && !connectorType}
          aria-describedby={step === 0 && !connectorType ? "wizard-blocked" : undefined}
        >
          {step === 3 ? "Finish" : step === 1 ? (created?.connectorType === connectorType ? "Save & test" : "Create & test") : "Next"}
        </Button>
      </WizardFooter>
      {leaveDialog}
    </Page>
  );
}
