import { useState } from "react";
import { useNavigate } from "react-router-dom";
import { useMutation, useQuery } from "@tanstack/react-query";
import { Plug } from "lucide-react";
import { api, fetchAll } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import {
  ICEBERG_DEFAULTS,
  type IcebergDestinationConfig,
  buildConnectionConfig,
  validateIcebergForm,
} from "@/lib/iceberg-config";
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
import IcebergDestinationForm from "@/components/iceberg/IcebergDestinationForm";
import { builtIn } from "@/pages/connect/api";
import { TypePicker } from "@/pages/connect/TypePicker";
import { FieldGrid, FormField, HostPortGrid } from "@/pages/connectors/components/FormField";
import { SslFields, type SslMode } from "@/pages/connectors/components/SecurityFields";
import { isPostgresType } from "@/pages/connectors/components/connector-meta";
import { TestChecks, type TestCheck } from "./components/TestChecks";
import type { ConnectorDefinition, TestCheckAnswer } from "@/lib/records";

const STEPS: StepperStep[] = [
  { id: "type", label: "Connector" },
  { id: "configure", label: "Configure" },
  { id: "test", label: "Test & verify" },
];

export function CreateDestinationWizard() {
  const navigate = useNavigate();
  const [step, setStep] = useState(0);
  const [destType, setDestType] = useState("");
  const [pgForm, setPgForm] = useState({
    name: "",
    host: "localhost",
    port: "5432",
    database: "",
    schema: "public",
    username: "",
    password: "",
    ssl_enabled: false,
    ssl_mode: "require" as SslMode,
    ssl_ca: "",
    ssl_cert: "",
    ssl_key: "",
  });
  const [icebergForm, setIcebergForm] = useState<IcebergDestinationConfig>({
    ...ICEBERG_DEFAULTS,
    catalog_type: "nessie",
    catalog_name: "fusion_cdc",
    namespace: "fusion",
    nessie_uri: "",
    nessie_ref: "main",
    warehouse: "",
    s3_endpoint: "",
    s3_region: "us-east-1",
    auth_mode: "access_key",
  });
  const [icebergDestName, setIcebergDestName] = useState("");
  /** The destination saved on the server, once "Create & test" has run. */
  const [created, setCreated] = useState<{ id: string; name: string; destType: string } | null>(null);
  const destId = created?.id ?? null;
  const [testChecks, setTestChecks] = useState<TestCheck[]>([]);
  const [validateWriteStatus, setValidateWriteStatus] = useState<"idle" | "running" | "success" | "error">("idle");
  const [validateWriteError, setValidateWriteError] = useState<string | null>(null);

  const { data: connectors = [] } = useQuery({
    queryKey: ["connector-definitions", "all"],
    queryFn: () => fetchAll<ConnectorDefinition>("/connector-definitions", "connectors"),
  });

  const selectedConnector = connectors.find((c) => c.category === "destination" && (c.connector_type ?? c.type) === destType);
  const isPg = isPostgresType(destType);

  const buildPayload = () => {
      if (isPg) {
        return {
          destination_name: pgForm.name,
          connector_definition_id: selectedConnector?.connector_id,
          connector_version: selectedConnector?.latest_version ?? "1.0.0",
          host: pgForm.host,
          port: parseInt(pgForm.port),
          database_name: pgForm.database,
          schema_name: pgForm.schema,
          username: pgForm.username,
          password: pgForm.password,
          ssl_enabled: pgForm.ssl_enabled,
          ssl_config: pgForm.ssl_enabled
            ? {
                ssl_mode: pgForm.ssl_mode,
                ssl_ca: pgForm.ssl_ca || undefined,
                ssl_cert: pgForm.ssl_cert || undefined,
                ssl_key: pgForm.ssl_key || undefined,
              }
            : {},
        };
      }
      return {
        destination_name: icebergDestName,
        connector_definition_id: selectedConnector?.connector_id,
        connector_version: "1.0.0",
        config: buildConnectionConfig(icebergForm),
      };
  };

  /** Creates the destination; after that, saving again updates the same record. */
  const saveMutation = useMutation({
    mutationFn: async () => {
      const payload = buildPayload();
      const name = payload.destination_name;
      if (created && created.destType === destType) {
        const { ssl_config, ...rest } = payload;
        await api.patch(`/destinations/${created.id}`, {
          ...rest,
          connector_definition_id: undefined, // fixed once created
          ...(ssl_config && { ssl_config: nullBlanks(ssl_config) }),
        });
        return { ...created, name };
      }
      if (created) {
        // A destination cannot change connector, so the old one is replaced.
        await discardRecord("destinations", created.id, created.name);
        setCreated(null);
      }
      const { data } = await api.post("/destinations", payload);
      return { id: data.destination_id ?? data.id, name, destType };
    },
    onSuccess: (saved) => {
      setCreated(saved);
      setTestChecks([]);
      setValidateWriteStatus("idle");
      setValidateWriteError(null);
      testMutation.reset();
      validateWriteMutation.reset();
      setStep(2);
    },
  });

  const [untouched] = useState(() => JSON.stringify([pgForm, icebergForm, icebergDestName]));
  const dirty = !!destId || JSON.stringify([pgForm, icebergForm, icebergDestName]) !== untouched;
  const { bypass, dialog: leaveDialog } = useUnsavedGuard(
    dirty,
    created
      ? {
          title: "Leave setup?",
          description: `"${created.name}" has already been saved. Keep it in Destinations, or delete it. Changes made since it was saved are lost.`,
          leaveLabel: "Keep destination",
          discard: { label: "Delete destination", run: () => discardRecord("destinations", created.id, created.name) },
        }
      : { title: "Discard this destination?", description: "Nothing has been saved yet." },
  );

  const validateWriteMutation = useMutation({
    mutationFn: () => api.post(`/destinations/${destId}/validate-write-permissions`),
    onMutate: () => {
      setValidateWriteStatus("running");
      setValidateWriteError(null);
      setTestChecks((prev) =>
        prev.map((c) => (c.label === "Write permission" ? { ...c, status: "running", message: "Validating write permissions..." } : c)),
      );
    },
    onSuccess: (res) => {
      const d = res.data ?? {};
      const ok = d.ok === true || d.has_write_permissions === true;
      const msg = d.message ?? d.error ?? undefined;
      setValidateWriteStatus(ok ? "success" : "error");
      if (!ok) setValidateWriteError(msg ?? "Write permission check failed");
      setTestChecks((prev) =>
        prev.map((c) => (c.label === "Write permission" ? { ...c, status: ok ? "success" : "error", message: ok ? undefined : msg } : c)),
      );
    },
    onError: (err) => {
      const detail = formatApiDetail(err);
      setValidateWriteStatus("error");
      setValidateWriteError(detail);
      setTestChecks((prev) => prev.map((c) => (c.label === "Write permission" ? { ...c, status: "error", message: detail } : c)));
    },
  });

  const testMutation = useMutation({
    mutationFn: () => api.post(`/destinations/${destId}/test-connection`),
    onMutate: () => {
      setValidateWriteStatus("idle");
      setValidateWriteError(null);
      if (destType === "iceberg") {
        setTestChecks([
          { label: "Resolve Iceberg catalog", status: "running" },
          { label: "List namespace", status: "pending" },
          { label: "S3 HeadBucket / warehouse prefix", status: "pending" },
          { label: "Write permission", status: "pending" },
        ]);
      } else {
        setTestChecks([
          { label: "Connect and sign in", status: "running" },
          { label: "Write permission", status: "pending" },
        ]);
      }
    },
    onSuccess: (res) => {
      const d = res.data ?? {};
      const isSuccess = d.status === "success";
      const checks = d.checks ?? [];
      if (destType === "iceberg" && checks.length) {
        setTestChecks([
          ...checks.map((c: TestCheckAnswer): TestCheck => ({ label: c.label, status: c.ok ? "success" : "error", message: c.message })),
          { label: "Write permission", status: "pending" },
        ]);
        if (isSuccess) validateWriteMutation.mutate();
        else {
          setValidateWriteStatus("error");
          setValidateWriteError(d.message ?? d.error_details ?? "Connection test failed");
        }
        return;
      }
      const msg = d.message ?? d.error_details ?? undefined;
      setTestChecks([
        { label: "Connect and sign in", status: isSuccess ? "success" : "error", message: isSuccess ? undefined : msg },
        { label: "Write permission", status: isSuccess ? "running" : "pending", message: isSuccess ? "Validating write permissions..." : undefined },
      ]);
      if (isSuccess) validateWriteMutation.mutate();
      else {
        setValidateWriteStatus("error");
        setValidateWriteError(msg ?? "Connection test failed");
      }
    },
    onError: (err) => {
      setValidateWriteStatus("error");
      setValidateWriteError(formatApiDetail(err));
      setTestChecks([
        { label: "Connect and sign in", status: "error", message: formatApiDetail(err) },
        { label: "Write permission", status: "pending" },
      ]);
    },
  });

  const icebergErrors = destType === "iceberg" ? validateIcebergForm(icebergForm) : [];
  const blockedReason = (() => {
    if (step === 0) return destType ? null : "Select a connector to continue.";
    if (step === 2) return validateWriteStatus === "success" ? null : "Run the test to enable Finish setup.";
    const required: [string, string][] = isPg
      ? [
          ["destination name", pgForm.name],
          ["host", pgForm.host],
          ["database", pgForm.database],
          ["username", pgForm.username],
          ["password", pgForm.password],
        ]
      : [["destination name", icebergDestName]];
    const missing = required.filter(([, value]) => !value.trim()).map(([label]) => label);
    if (missing.length) return `Enter the ${missing.join(", ")} to continue.`;
    return icebergErrors.length ? `${icebergErrors.join(". ")}.` : null;
  })();

  return (
    <Page width="medium">
      <PageHeader
        back={{ to: "/destinations", label: "Destinations" }}
        icon={destType ? <ConnectorIcon type={destType} framed size={20} /> : undefined}
        title="New destination"
      />

      <Stepper steps={STEPS} current={step} onStepClick={(i) => i < step && setStep(i)} />

      {step === 0 && (
        <Section title="Choose a destination connector" description="Select where the copy is written.">
          <TypePicker category="destination" value={destType} onChange={setDestType} />
        </Section>
      )}

      {step === 1 && isPg && (
        <div className="space-y-6">
          <Section variant="panel" title="Connection">
            <div className="space-y-4">
              <FormField label="Destination name" required>
                {({ id }) => (
                  <Input id={id} value={pgForm.name} onChange={(e) => setPgForm({ ...pgForm, name: e.target.value })} placeholder="Production analytics DB" />
                )}
              </FormField>
              <HostPortGrid>
                <FormField label="Host" required>
                  {({ id }) => <Input id={id} className="font-mono" value={pgForm.host} onChange={(e) => setPgForm({ ...pgForm, host: e.target.value })} placeholder="localhost" />}
                </FormField>
                <FormField label="Port" required>
                  {({ id }) => <Input id={id} inputMode="numeric" value={pgForm.port} onChange={(e) => setPgForm({ ...pgForm, port: e.target.value })} placeholder="5432" />}
                </FormField>
              </HostPortGrid>
              <FieldGrid>
                <FormField label="Database" required>
                  {({ id }) => <Input id={id} className="font-mono" value={pgForm.database} onChange={(e) => setPgForm({ ...pgForm, database: e.target.value })} placeholder="fusion_dw" />}
                </FormField>
                <FormField label="Schema">
                  {({ id }) => <Input id={id} className="font-mono" value={pgForm.schema} onChange={(e) => setPgForm({ ...pgForm, schema: e.target.value })} placeholder="public" />}
                </FormField>
              </FieldGrid>
            </div>
          </Section>

          <Section variant="panel" title="Authentication">
            <FieldGrid>
              <FormField label="Username" required>
                {({ id }) => <Input id={id} className="font-mono" value={pgForm.username} onChange={(e) => setPgForm({ ...pgForm, username: e.target.value })} placeholder="dw_user" />}
              </FormField>
              <FormField label="Password" required>
                {({ id }) => <Input id={id} type="password" autoComplete="new-password" value={pgForm.password} onChange={(e) => setPgForm({ ...pgForm, password: e.target.value })} />}
              </FormField>
            </FieldGrid>
          </Section>

          <Section variant="panel" title="Security">
            <SslFields value={pgForm} onChange={(p) => setPgForm((f) => ({ ...f, ...p }))} idPrefix="new-dst" />
          </Section>
        </div>
      )}

      {step === 1 && !isPg && (
        <div className="space-y-6">
          <Section variant="panel" title="General">
            <FormField label="Destination name" required>
              {({ id }) => (
                <Input id={id} value={icebergDestName} onChange={(e) => setIcebergDestName(e.target.value)} placeholder="Lake — Iceberg" />
              )}
            </FormField>
          </Section>

          <Section variant="panel">
            <IcebergDestinationForm form={icebergForm} setForm={setIcebergForm} />
          </Section>
        </div>
      )}

      {step === 1 && saveMutation.isError && (
        <InlineAlert tone="error" title={destId ? "Could not update destination" : "Could not create destination"}>
          {formatApiDetail(saveMutation.error)}
        </InlineAlert>
      )}

      {step === 2 && (
        <Section variant="panel" title="Test connection and write permissions" description="Both checks must pass before finishing setup.">
          <div className="space-y-4">
            {testChecks.length > 0 ? (
              <TestChecks checks={testChecks} />
            ) : (
              <p className="text-ui text-muted-foreground">Run the test to verify connectivity and write access.</p>
            )}

            {validateWriteStatus === "error" && validateWriteError && (
              <InlineAlert tone="error" title="Write permission validation failed">
                <p className="whitespace-pre-wrap break-words">{validateWriteError}</p>
                <p className="mt-1.5 text-xs text-muted-foreground">Update the destination permissions, then run the test again.</p>
              </InlineAlert>
            )}

            {validateWriteStatus === "success" && (
              <InlineAlert tone="success" title="Write permissions verified">
                The destination can create tables, insert and update rows. You can finish setup.
              </InlineAlert>
            )}

            <div className="flex flex-wrap gap-2">
              <Button onClick={() => testMutation.mutate()} loading={testMutation.isPending} disabled={validateWriteMutation.isPending}>
                <Plug />
                {testChecks.length > 0 ? "Run test again" : "Run test"}
              </Button>
            </div>
          </div>
        </Section>
      )}

      {blockedReason && (
        <p id="wizard-blocked" className="text-ui text-muted-foreground" aria-live="polite">
          {blockedReason}
        </p>
      )}

      <WizardFooter
        start={
          <Button variant="outline" onClick={() => (step > 0 ? setStep(step - 1) : navigate("/destinations"))}>
            {step === 0 ? "Cancel" : "Back"}
          </Button>
        }
      >
        {step < 2 ? (
          <Button
            onClick={() => {
              if (step === 0) {
                if (builtIn("destination", destType)) setStep(1);
                else navigate(`/destinations/new/${destType}`);
              } else if (step === 1) saveMutation.mutate();
            }}
            loading={saveMutation.isPending}
            disabled={!!blockedReason}
            aria-describedby={blockedReason ? "wizard-blocked" : undefined}
          >
            {step === 1 ? (created?.destType === destType ? "Save & test" : "Create & test") : "Next"}
          </Button>
        ) : (
          <Button
            onClick={() => bypass(() => navigate(`/destinations/${destId}`))}
            loading={validateWriteMutation.isPending}
            disabled={!!blockedReason}
            aria-describedby={blockedReason ? "wizard-blocked" : undefined}
          >
            Finish setup
          </Button>
        )}
      </WizardFooter>
      {leaveDialog}
    </Page>
  );
}
