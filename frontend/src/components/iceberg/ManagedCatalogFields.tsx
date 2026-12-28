import type { IcebergDestinationConfig, LakeReader } from "@/lib/iceberg-config";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { Switch } from "@/components/ui/switch";
import { Label } from "@/components/ui/label";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";

interface Props {
  form: IcebergDestinationConfig;
  set: (patch: Partial<IcebergDestinationConfig>) => void;
}

/** Address and sign-in of Polaris, Unity Catalog and BigLake. S3 Tables needs only its warehouse. */
export function ManagedCatalogFields({ form, set }: Props) {
  if (form.catalog_type === "polaris" || form.catalog_type === "unity") {
    const unity = form.catalog_type === "unity";
    return (
      <FieldGrid>
        <FormField label={unity ? "Databricks workspace" : "Polaris address"} required>
          {({ id }) => <Input id={id} className="font-mono" value={form.catalog_uri ?? ""} onChange={(e) => set({ catalog_uri: e.target.value })} placeholder={unity ? "https://dbc-example.cloud.databricks.com" : "https://polaris.example.com/api/catalog"} />}
        </FormField>
        <FormField label="Client ID and secret" required hint={unity ? "client-id:secret of a service principal, or an access token" : "client-id:secret, or a token"}>
          {({ id, ...a11y }) => <Input id={id} {...a11y} type="password" autoComplete="off" value={form.catalog_credential ?? ""} onChange={(e) => set({ catalog_credential: e.target.value })} />}
        </FormField>
      </FieldGrid>
    );
  }
  if (form.catalog_type === "biglake") {
    return (
      <div className="space-y-4">
        <FormField label="Google Cloud project" required>
          {({ id }) => <Input id={id} className="font-mono" value={form.gcp_project_id ?? ""} onChange={(e) => set({ gcp_project_id: e.target.value })} />}
        </FormField>
        <FormField label="Service account key (JSON)" optional hint="Leave blank to use the identity of the pod.">
          {({ id, ...a11y }) => <Textarea id={id} {...a11y} className="font-mono" rows={4} value={form.gcp_credentials_json ?? ""} onChange={(e) => set({ gcp_credentials_json: e.target.value })} />}
        </FormField>
      </div>
    );
  }
  return null;
}

const READERS: Array<[LakeReader, string, string]> = [
  ["athena", "Amazon Athena reads these tables", "It cannot read format v3, so tables stay in v2."],
  ["bigquery", "BigQuery reads these tables", "Its support for v3 is a preview, so v2 is used unless you choose v3."],
];

/** Who reads the tables decides which format is safe. */
export function ReaderFields({ form, set }: Props) {
  const chosen = form.readers ?? [];
  return (
    <>
      {READERS.map(([key, label, hint]) => (
        <div key={key} className="flex items-start justify-between gap-4">
          <div className="min-w-0">
            <Label htmlFor={`iceberg-reader-${key}`}>{label}</Label>
            <p className="mt-0.5 text-xs text-muted-foreground">{hint}</p>
          </div>
          <Switch id={`iceberg-reader-${key}`} checked={chosen.includes(key)} onCheckedChange={(on) => set({ readers: on ? [...chosen, key] : chosen.filter((r) => r !== key) })} />
        </div>
      ))}
    </>
  );
}
