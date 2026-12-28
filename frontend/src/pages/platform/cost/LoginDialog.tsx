import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api, fetchList } from "@/lib/api";
import type { ConnectorDefinition } from "@/lib/records";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { ENGINE_LABEL, type HistoryEngine } from "./api";

interface Field {
  key: string;
  label: string;
  hint?: string;
  placeholder?: string;
  optional?: boolean;
  secret?: "line" | "text";
}

const FIELDS: Record<HistoryEngine, Field[]> = {
  snowflake: [
    { key: "account", label: "Account", placeholder: "myorg-myaccount" },
    { key: "warehouse", label: "Warehouse", hint: "Runs the query that reads the history." },
    { key: "username", label: "User name" },
    { key: "role", label: "Role", optional: true, hint: "Must be allowed to read SNOWFLAKE.ACCOUNT_USAGE, and warehouse use for idle time." },
    { key: "password", label: "Access token or private key", secret: "text", hint: "A programmatic access token, or a PEM private key without a passphrase." },
  ],
  databricks: [
    { key: "host", label: "Workspace host", placeholder: "adb-123.azuredatabricks.net" },
    { key: "warehouse_id", label: "SQL warehouse ID", hint: "Runs the query that reads the history." },
    { key: "password", label: "Access token", secret: "line", hint: "Must be allowed to read system.query and system.billing, and system.compute for idle time." },
  ],
  bigquery: [
    { key: "project", label: "Project ID", optional: true, hint: "Empty: the project of the key." },
    { key: "location", label: "Location", placeholder: "US", optional: true, hint: "One region or multi-region, such as EU. Add one login for each. Empty: US." },
    { key: "password", label: "Service account key", secret: "text", hint: "The whole JSON file. It needs BigQuery Job User and BigQuery Resource Viewer." },
  ],
  redshift: [
    { key: "host", label: "Host", placeholder: "name.abc.eu-west-1.redshift.amazonaws.com" },
    { key: "port", label: "Port", placeholder: "5439", optional: true },
    { key: "database", label: "Database", placeholder: "dev" },
    { key: "username", label: "User name", hint: "Needs SYSLOG ACCESS UNRESTRICTED to see the queries of others." },
    { key: "password", label: "Password", secret: "line", hint: "Sent only over an encrypted connection whose certificate is checked." },
  ],
  redshift_serverless: [
    { key: "host", label: "Host", placeholder: "name.123456789012.eu-west-1.redshift-serverless.amazonaws.com" },
    { key: "port", label: "Port", placeholder: "5439", optional: true },
    { key: "database", label: "Database", placeholder: "dev" },
    { key: "username", label: "User name", hint: "Must be a superuser: only they may read the RPU seconds charged." },
    { key: "password", label: "Password", secret: "line", hint: "Sent only over an encrypted connection whose certificate is checked." },
  ],
  trino: [
    { key: "host", label: "Host" },
    { key: "port", label: "Port", placeholder: "8080", optional: true },
    { key: "username", label: "User name" },
    { key: "password", label: "Password", secret: "line", optional: true, hint: "Accepted only over HTTPS." },
  ],
};

/** The server keeps these as columns of the login; everything else goes into its config. */
const STANDARD = ["host", "username", "password"];

/** Stores a login used to read query history and to watch running queries. Mount it only while it is open. */
export function LoginDialog({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const [engine, setEngine] = useState<HistoryEngine>("snowflake");
  const [name, setName] = useState("");
  const [values, setValues] = useState<Record<string, string>>({});
  const [https, setHttps] = useState(true);
  const fields = FIELDS[engine];
  const value = (key: string) => (values[key] ?? "").trim();
  const portOk = !value("port") || (/^\d+$/.test(value("port")) && Number(value("port")) >= 1 && Number(value("port")) <= 65535);
  const complete = name.trim() && fields.every((f) => f.optional || value(f.key)) && portOk;

  const save = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      const [connector] = await fetchList<ConnectorDefinition>("/connector-definitions", "connectors", { connector_type: engine });
      if (!connector) throw new Error(`This installation has no ${ENGINE_LABEL[engine]} connector. Your administrator must add it first.`);
      const filled = fields.filter((f) => value(f.key) && f.key !== "port");
      await api.post("/destinations", {
        destination_name: name.trim(),
        connector_definition_id: connector.connector_id,
        connector_version: connector.latest_version,
        status: "active",
        ...Object.fromEntries(filled.filter((f) => STANDARD.includes(f.key)).map((f) => [f.key, value(f.key)])),
        ...(engine === "trino" ? { ssl_enabled: https } : {}),
        ...(fields.some((f) => f.key === "port") ? { port: value("port") ? Number(value("port")) : null } : {}),
        config: Object.fromEntries(filled.filter((f) => !STANDARD.includes(f.key)).map((f) => [f.key, value(f.key)])),
      });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["destinations"] });
      queryClient.invalidateQueries({ queryKey: ["platform", "cost", "logins"] });
      notify.success("Login saved", { description: "Import some history to see whether it works." });
      onClose();
    },
  });

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Add a warehouse login</DialogTitle>
          <DialogDescription>Reads the history of past queries. It needs more rights only if it is also to stop running queries; those are shown there.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          autoComplete="off"
          onSubmit={(e) => {
            e.preventDefault();
            if (complete) save.mutate();
          }}
        >
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't save the login">{formatApiDetail(save.error)}</InlineAlert>}
            <FieldGrid>
              <FormField label="Warehouse type">
                {(control) => (
                  <Select value={engine} onValueChange={(v) => { setEngine(v as HistoryEngine); setValues({}); save.reset(); }}>
                    <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                    <SelectContent>{Object.keys(FIELDS).map((e) => <SelectItem key={e} value={e}>{ENGINE_LABEL[e]}</SelectItem>)}</SelectContent>
                  </Select>
                )}
              </FormField>
              <FormField label="Name" required>
                {(control) => <Input {...control} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />}
              </FormField>
              {fields.map((f) => (
                <FormField
                  key={f.key}
                  label={f.label}
                  hint={f.hint}
                  optional={f.optional}
                  required={!f.optional}
                  error={f.key === "port" && !portOk ? "Enter a port from 1 to 65535" : undefined}
                  className={f.secret ? "sm:col-span-2" : undefined}
                >
                  {(control) => {
                    const shared = {
                      ...control,
                      value: values[f.key] ?? "",
                      placeholder: f.placeholder,
                      spellCheck: false,
                      onChange: (e: { target: { value: string } }) => setValues({ ...values, [f.key]: e.target.value }),
                    };
                    return f.secret === "text" ? (
                      <Textarea {...shared} rows={4} autoComplete="off" className="font-mono text-xs" />
                    ) : (
                      <Input {...shared} type={f.secret ? "password" : "text"} autoComplete={f.secret ? "new-password" : "off"} />
                    );
                  }}
                </FormField>
              ))}
            </FieldGrid>
            {engine === "trino" && (
              <>
                <div className="flex items-center gap-3">
                  <Switch id="login-https" checked={https} onCheckedChange={setHttps} />
                  <Label htmlFor="login-https">Use HTTPS</Label>
                </div>
                <InlineAlert tone="info">
                  Trino keeps only its latest queries, by default 100 for 15 minutes. Raise query.max-history and query.min-expire-age on its coordinator, or most of the history is missing.
                </InlineAlert>
              </>
            )}
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!complete}>Save login</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
