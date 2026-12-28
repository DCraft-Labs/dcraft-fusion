import {
  type IcebergDestinationConfig,
  type CatalogType,
  type AuthMode,
  type SseType,
  hasOwnBucket,
  usesAws,
  warehouseHint,
} from "@/lib/iceberg-config";
import { ManagedCatalogFields, ReaderFields } from "@/components/iceberg/ManagedCatalogFields";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { cn } from "@/lib/utils";

interface Props {
  form: IcebergDestinationConfig;
  setForm: (f: IcebergDestinationConfig) => void;
}

const AUTH_OPTIONS: Array<[AuthMode, string, string]> = [
  ["access_key", "Access keys", "Static AWS / S3 key pair"],
  ["sts_assume", "STS assume role", "Assume a target IAM role"],
  ["irsa", "IRSA / workload identity", "Pod identity with optional cross-role assume"],
];

function SwitchRow({ id, label, hint, checked, onChange }: { id: string; label: string; hint?: string; checked: boolean; onChange: (v: boolean) => void }) {
  return (
    <div className="flex items-start justify-between gap-4">
      <div className="min-w-0">
        <Label htmlFor={id}>{label}</Label>
        {hint && <p className="mt-0.5 text-xs text-muted-foreground">{hint}</p>}
      </div>
      <Switch id={id} checked={checked} onCheckedChange={onChange} />
    </div>
  );
}

export default function IcebergDestinationForm({ form, setForm }: Props) {
  const set = (patch: Partial<IcebergDestinationConfig>) => setForm({ ...form, ...patch });
  const wh = warehouseHint(form.catalog_type);
  const ownBucket = hasOwnBucket(form.catalog_type);

  return (
    <div className="space-y-6">
      <Section title="Catalog">
        <div className="space-y-4">
          <FieldGrid cols={3}>
            <FormField label="Catalog type" required>
              {/* Radix reports an empty value while a stored one is filled in; it must not wipe it. */}
              {({ id }) => (
                <Select value={form.catalog_type} onValueChange={(v) => v && set({ catalog_type: v as CatalogType })}>
                  <SelectTrigger id={id}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="nessie">Nessie</SelectItem>
                    <SelectItem value="rest">REST</SelectItem>
                    <SelectItem value="glue">AWS Glue</SelectItem>
                    <SelectItem value="s3tables">Amazon S3 Tables</SelectItem>
                    <SelectItem value="polaris">Apache Polaris</SelectItem>
                    <SelectItem value="unity">Databricks Unity Catalog</SelectItem>
                    <SelectItem value="biglake">Google BigLake</SelectItem>
                    <SelectItem value="sql">SQL database (PostgreSQL, MySQL)</SelectItem>
                  </SelectContent>
                </Select>
              )}
            </FormField>
            <FormField label="Catalog name" required>
              {({ id }) => <Input id={id} className="font-mono" value={form.catalog_name} onChange={(e) => set({ catalog_name: e.target.value })} />}
            </FormField>
            <FormField label="Namespace" required hint="Iceberg namespace or Glue database">
              {({ id, ...a11y }) => <Input id={id} {...a11y} className="font-mono" value={form.namespace} onChange={(e) => set({ namespace: e.target.value })} />}
            </FormField>
          </FieldGrid>

          {form.catalog_type === "rest" && (
            <div className="space-y-4">
              <FieldGrid>
                <FormField label="REST URI" required>
                  {({ id }) => <Input id={id} className="font-mono" value={form.catalog_uri ?? ""} onChange={(e) => set({ catalog_uri: e.target.value })} placeholder="https://catalog.example.com/api" />}
                </FormField>
                <FormField label="OAuth token" optional>
                  {({ id }) => <Input id={id} type="password" value={form.catalog_oauth_token ?? ""} onChange={(e) => set({ catalog_oauth_token: e.target.value })} />}
                </FormField>
              </FieldGrid>
              <SwitchRow id="iceberg-sigv4" label="Use SigV4 signing" checked={Boolean(form.rest_sigv4)} onChange={(v) => set({ rest_sigv4: v })} />
            </div>
          )}

          {form.catalog_type === "nessie" && (
            <FieldGrid>
              <FormField label="Nessie URI" required>
                {({ id }) => <Input id={id} className="font-mono" value={form.nessie_uri ?? ""} onChange={(e) => set({ nessie_uri: e.target.value })} placeholder="http://nessie:19120/api/v2" />}
              </FormField>
              <FormField label="Nessie ref (branch)">
                {({ id }) => <Input id={id} className="font-mono" value={form.nessie_ref ?? ""} onChange={(e) => set({ nessie_ref: e.target.value })} placeholder="main" />}
              </FormField>
            </FieldGrid>
          )}

          {form.catalog_type === "glue" && (
            <div className="space-y-4">
              <FieldGrid cols={3}>
                <FormField label="Glue region" required>
                  {({ id }) => <Input id={id} className="font-mono" value={form.glue_region ?? ""} onChange={(e) => set({ glue_region: e.target.value })} placeholder="us-east-1" />}
                </FormField>
                <FormField label="Glue endpoint" optional>
                  {({ id }) => <Input id={id} className="font-mono" value={form.glue_endpoint ?? ""} onChange={(e) => set({ glue_endpoint: e.target.value })} />}
                </FormField>
                <FormField label="Glue account ID" optional>
                  {({ id }) => <Input id={id} className="font-mono" value={form.glue_account_id ?? ""} onChange={(e) => set({ glue_account_id: e.target.value })} />}
                </FormField>
              </FieldGrid>
              <SwitchRow id="iceberg-glue-skip" label="Skip archive" checked={Boolean(form.glue_skip_archive)} onChange={(v) => set({ glue_skip_archive: v })} />
            </div>
          )}

          {form.catalog_type === "sql" && (
            <FormField label="Database address" required hint="With user and password: postgresql://user:password@host:5432/database. It is not shown again; leave it empty to keep the saved one. The catalog name above must be the one the tables were made with.">
              {({ id, ...a11y }) => <Input id={id} {...a11y} type="password" autoComplete="off" className="font-mono" value={form.sql_catalog_uri ?? ""} onChange={(e) => set({ sql_catalog_uri: e.target.value })} />}
            </FormField>
          )}

          <ManagedCatalogFields form={form} set={set} />
        </div>
      </Section>

      <Section title={ownBucket ? "Storage (S3 / MinIO)" : "Storage"}>
        <div className="space-y-4">
          <FormField label="Warehouse" required hint={wh.help}>
            {({ id, ...a11y }) => <Input id={id} {...a11y} className="font-mono" value={form.warehouse} onChange={(e) => set({ warehouse: e.target.value })} placeholder={wh.placeholder} />}
          </FormField>
          {ownBucket && (<>
          <FieldGrid>
            <FormField label="S3 region">
              {({ id }) => <Input id={id} className="font-mono" value={form.s3_region ?? ""} onChange={(e) => set({ s3_region: e.target.value })} placeholder="us-east-1" />}
            </FormField>
            <FormField label="S3 endpoint" optional hint="For MinIO, OCI or a VPC endpoint">
              {({ id, ...a11y }) => <Input id={id} {...a11y} className="font-mono" value={form.s3_endpoint ?? ""} onChange={(e) => set({ s3_endpoint: e.target.value })} placeholder="http://minio:9000" />}
            </FormField>
          </FieldGrid>
          <div className="space-y-3 pt-1">
            <SwitchRow id="iceberg-path-style" label="Path-style access" hint="Required for MinIO and most S3-compatible stores." checked={Boolean(form.s3_path_style)} onChange={(v) => set({ s3_path_style: v })} />
            <SwitchRow id="iceberg-virtual" label="Force virtual addressing" hint="AWS-hosted buckets only." checked={Boolean(form.s3_force_virtual_addressing)} onChange={(v) => set({ s3_force_virtual_addressing: v })} />
          </div>
          <FieldGrid>
            <FormField label="Server-side encryption" hint={form.sse_type && form.sse_type !== "none" ? "Writing stops when the storage does not confirm it. Set the bucket's default encryption too: some catalog servers write the tables' metadata themselves." : undefined}>
              {({ id, ...a11y }) => (
                <Select value={form.sse_type ?? "none"} onValueChange={(v) => v && set({ sse_type: v as SseType })}>
                  <SelectTrigger id={id} {...a11y}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="none">None</SelectItem>
                    <SelectItem value="sse-s3">SSE-S3</SelectItem>
                    <SelectItem value="sse-kms">SSE-KMS</SelectItem>
                    <SelectItem value="dsse-kms">DSSE-KMS</SelectItem>
                  </SelectContent>
                </Select>
              )}
            </FormField>
            <FormField label="Proxy URI" optional>
              {({ id }) => <Input id={id} className="font-mono" value={form.s3_proxy_uri ?? ""} onChange={(e) => set({ s3_proxy_uri: e.target.value })} />}
            </FormField>
          </FieldGrid>
          {(form.sse_type === "sse-kms" || form.sse_type === "dsse-kms") && (
            <FormField label="KMS key ID" required>
              {({ id }) => <Input id={id} className="font-mono" value={form.sse_kms_key_id ?? ""} onChange={(e) => set({ sse_kms_key_id: e.target.value })} />}
            </FormField>
          )}
          </>)}
        </div>
      </Section>

      {usesAws(form.catalog_type) && (
      <Section title="Authentication">
        <div className="space-y-4">
          <div role="radiogroup" aria-label="Authentication mode" className="grid grid-cols-1 gap-2 sm:grid-cols-3">
            {AUTH_OPTIONS.map(([mode, label, desc]) => {
              const active = form.auth_mode === mode;
              return (
                <button
                  key={mode}
                  type="button"
                  role="radio"
                  aria-checked={active}
                  onClick={() => set({ auth_mode: mode })}
                  className={cn(
                    "min-w-0 rounded-lg border px-3 py-2.5 text-left outline-none transition-[border-color,background-color] duration-150",
                    "hover:bg-surface-2 focus-visible:ring-3 focus-visible:ring-ring/30",
                    active ? "border-primary bg-surface-2 ring-1 ring-primary" : "border-border bg-card",
                  )}
                >
                  <span className="block text-ui font-medium text-foreground">{label}</span>
                  <span className="mt-0.5 block text-xs text-muted-foreground">{desc}</span>
                </button>
              );
            })}
          </div>

          {form.auth_mode === "access_key" && (
            <div className="space-y-4">
              <FieldGrid>
                <FormField label="AWS access key ID" required>
                  {({ id }) => <Input id={id} className="font-mono" value={form.aws_access_key_id ?? ""} onChange={(e) => set({ aws_access_key_id: e.target.value })} />}
                </FormField>
                <FormField label="AWS secret access key" required>
                  {({ id }) => <Input id={id} type="password" value={form.aws_secret_access_key ?? ""} onChange={(e) => set({ aws_secret_access_key: e.target.value })} />}
                </FormField>
              </FieldGrid>
              <FieldGrid>
                <FormField label="Session token" optional>
                  {({ id }) => <Input id={id} type="password" value={form.aws_session_token ?? ""} onChange={(e) => set({ aws_session_token: e.target.value })} />}
                </FormField>
                <FormField label="AWS region">
                  {({ id }) => <Input id={id} className="font-mono" value={form.aws_region ?? ""} onChange={(e) => set({ aws_region: e.target.value })} />}
                </FormField>
              </FieldGrid>
            </div>
          )}

          {form.auth_mode === "sts_assume" && (
            <div className="space-y-4">
              <FieldGrid>
                <FormField label="Target role ARN" required hint="Role with access to the bucket and catalog">
                  {({ id, ...a11y }) => <Input id={id} {...a11y} className="font-mono" value={form.target_role_arn ?? ""} onChange={(e) => set({ target_role_arn: e.target.value })} />}
                </FormField>
                <FormField label="External ID" optional>
                  {({ id }) => <Input id={id} className="font-mono" value={form.external_id ?? ""} onChange={(e) => set({ external_id: e.target.value })} />}
                </FormField>
              </FieldGrid>
              <FormField label="Role session name" className="sm:max-w-xs">
                  {({ id }) => <Input id={id} className="font-mono" value={form.role_session_name ?? ""} onChange={(e) => set({ role_session_name: e.target.value })} placeholder="fusion-cdc" />}
                </FormField>
            </div>
          )}

          {form.auth_mode === "irsa" && (
            <FieldGrid>
              <FormField
                label="Target role ARN"
                hint="Role the worker pod's fixed IRSA identity will assume via STS. Must trust the platform's base role."
              >
                {({ id, ...a11y }) => <Input id={id} {...a11y} className="font-mono" value={form.service_account_role_arn ?? ""} onChange={(e) => set({ service_account_role_arn: e.target.value })} />}
              </FormField>
              <FormField label="AWS region">
                {({ id }) => <Input id={id} className="font-mono" value={form.aws_region ?? ""} onChange={(e) => set({ aws_region: e.target.value })} />}
              </FormField>
            </FieldGrid>
          )}

          <SwitchRow
            id="iceberg-same-creds"
            label="Use the same credentials for catalog and S3"
            hint="Turn off to supply a separate S3 key pair."
            checked={Boolean(form.same_creds_for_catalog_and_s3)}
            onChange={(v) => set({ same_creds_for_catalog_and_s3: v })}
          />
          {!form.same_creds_for_catalog_and_s3 && (
            <FieldGrid cols={3}>
              <FormField label="S3 access key ID">
                {({ id }) => <Input id={id} className="font-mono" value={form.s3_access_key_id ?? ""} onChange={(e) => set({ s3_access_key_id: e.target.value })} />}
              </FormField>
              <FormField label="S3 secret access key">
                {({ id }) => <Input id={id} type="password" value={form.s3_secret_access_key ?? ""} onChange={(e) => set({ s3_secret_access_key: e.target.value })} />}
              </FormField>
              <FormField label="S3 session token" optional>
                {({ id }) => <Input id={id} type="password" value={form.s3_session_token ?? ""} onChange={(e) => set({ s3_session_token: e.target.value })} />}
              </FormField>
            </FieldGrid>
          )}
        </div>
      </Section>
      )}

      <Section title="Table defaults">
        <div className="space-y-4">
          <FieldGrid>
            <FormField label="Format version" hint="For new tables. Existing ones change only when you upgrade them.">
              {({ id, ...a11y }) => (
                <Select value={String(form.format_version ?? "auto")} onValueChange={(v) => v && set({ format_version: v === "auto" ? null : (Number(v) as 2 | 3) })}>
                  <SelectTrigger id={id} {...a11y}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="auto">Automatic</SelectItem>
                    <SelectItem value="2">v2</SelectItem>
                    <SelectItem value="3">v3</SelectItem>
                  </SelectContent>
                </Select>
              )}
            </FormField>
            <FormField label="Parquet compression">
              {({ id }) => (
                <Select value={form.parquet_compression ?? "zstd"} onValueChange={(v) => v && set({ parquet_compression: v as "snappy" | "zstd" | "gzip" })}>
                  <SelectTrigger id={id}>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="zstd">zstd</SelectItem>
                    <SelectItem value="snappy">snappy</SelectItem>
                    <SelectItem value="gzip">gzip</SelectItem>
                  </SelectContent>
                </Select>
              )}
            </FormField>
          </FieldGrid>

          <div className="space-y-3 pt-1">
            <ReaderFields form={form} set={set} />
            <SwitchRow id="iceberg-obj-layout" label="Object-storage layout" hint="Hash prefixes reduce S3 request throttling." checked={Boolean(form.object_storage_enabled)} onChange={(v) => set({ object_storage_enabled: v })} />
            <SwitchRow id="iceberg-part-paths" label="Partitioned paths" checked={Boolean(form.partitioned_paths)} onChange={(v) => set({ partitioned_paths: v })} />
            <SwitchRow id="iceberg-del-meta" label="Delete metadata after commit" checked={Boolean(form.write_metadata_delete_after_commit)} onChange={(v) => set({ write_metadata_delete_after_commit: v })} />
          </div>
        </div>
      </Section>

    </div>
  );
}
