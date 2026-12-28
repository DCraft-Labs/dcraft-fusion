/**
 * Iceberg destination config — types, defaults, builders, validators.
 *
 * Field names match the backend (transform-worker/iceberg_writer.py + control-plane
 * destination schema) 1:1. Do NOT rename without updating both sides.
 */

export type CatalogType = "glue" | "rest" | "nessie" | "polaris" | "s3tables" | "unity" | "biglake" | "sql";
export type LakeReader = "athena" | "bigquery";
export type AuthMode = "access_key" | "sts_assume" | "irsa";
export type SseType = "none" | "sse-s3" | "sse-kms" | "dsse-kms";
export type PartitionTransform =
  | "identity"
  | "year"
  | "month"
  | "day"
  | "hour"
  | "bucket"
  | "truncate";

export interface PartitionField {
  source_column: string;
  transform: PartitionTransform;
  name?: string;
  width?: number; // for bucket / truncate
}

export interface IcebergDestinationConfig {
  // Catalog
  catalog_type: CatalogType;
  catalog_name: string;
  namespace: string;
  warehouse: string;

  // Catalog-type-specific
  catalog_uri?: string;          // rest
  catalog_oauth_token?: string;  // rest
  catalog_credential?: string;   // polaris, unity: "client-id:secret" or a token
  sql_catalog_uri?: string;      // sql: address of the database, with user and password
  gcp_project_id?: string;       // biglake
  gcp_credentials_json?: string; // biglake
  rest_sigv4?: boolean;
  nessie_uri?: string;           // nessie
  nessie_ref?: string;           // nessie
  glue_region?: string;          // glue
  glue_endpoint?: string;        // glue
  glue_account_id?: string;      // glue
  glue_skip_archive?: boolean;   // glue

  // S3 / object store
  s3_endpoint?: string;
  s3_region?: string;
  s3_path_style?: boolean;
  s3_force_virtual_addressing?: boolean;
  s3_proxy_uri?: string;
  s3_connect_timeout?: number;
  s3_request_timeout?: number;
  sse_type?: SseType;
  sse_kms_key_id?: string;

  // Auth (mode a/b/c)
  auth_mode: AuthMode;
  aws_access_key_id?: string;
  aws_secret_access_key?: string;
  aws_session_token?: string;
  aws_region?: string;

  // STS assume (mode b)
  target_role_arn?: string;
  external_id?: string;
  role_session_name?: string;

  // IRSA (mode c)
  service_account_role_arn?: string;

  // Cred unification
  same_creds_for_catalog_and_s3?: boolean;
  s3_access_key_id?: string;
  s3_secret_access_key?: string;
  s3_session_token?: string;

  // Table defaults
  format_version?: 2 | 3 | null; // empty: the newest that catalog and readers allow
  readers?: LakeReader[];
  parquet_compression?: "snappy" | "zstd" | "gzip";
  object_storage_enabled?: boolean;
  partitioned_paths?: boolean;
  write_metadata_delete_after_commit?: boolean;
}

export const ICEBERG_DEFAULTS: IcebergDestinationConfig = {
  catalog_type: "nessie",
  catalog_name: "fusion_cdc",
  namespace: "fusion",
  warehouse: "",
  auth_mode: "access_key",
  aws_region: "us-east-1",
  same_creds_for_catalog_and_s3: true,
  parquet_compression: "zstd",
  object_storage_enabled: true,
  partitioned_paths: true,
  sse_type: "none",
  s3_path_style: false,
};

/** Normalize `s3a://` → `s3://` for PyIceberg. */
export function normalizeWarehouse(warehouse: string): string {
  if (!warehouse) return warehouse;
  if (warehouse.startsWith("s3a://")) return "s3://" + warehouse.slice("s3a://".length);
  return warehouse;
}

/**
 * Catalog-type-aware warehouse placeholder + help text.
 *
 * For `nessie` / `rest` catalogs the `warehouse` field is the
 * Nessie-registered warehouse NAME (e.g. `iceberg-warehouse`), NOT an S3
 * path — Nessie resolves the name to the physical S3 location via its own
 * config. For `glue` the warehouse is an S3
 * path used as the default location for new tables (accepts `s3://` or
 * `s3a://`, normalized to `s3://`).
 */
export function warehouseHint(catalogType: CatalogType): { placeholder: string; help: string } {
  switch (catalogType) {
    case "nessie":
    case "rest":
      return {
        placeholder: "iceberg-warehouse",
        help:
          "Nessie-registered warehouse name (e.g. `iceberg-warehouse`), not an S3 path — Nessie resolves it to the physical S3 location.",
      };
    case "polaris":
      return { placeholder: "lake", help: "Name of the catalog in Polaris." };
    case "unity":
      return { placeholder: "main", help: "Name of the catalog in Unity Catalog. It hands out the storage keys itself." };
    case "s3tables":
      return { placeholder: "arn:aws:s3tables:us-east-1:123456789012:bucket/lake", help: "ARN of the table bucket." };
    case "biglake":
      return { placeholder: "gs://lake", help: "gs://<bucket>, or bl://projects/<project>/catalogs/<catalog>." };
    case "glue":
      return {
        placeholder: "s3://iceberg-warehouse/fusion-cdc/",
        help: "S3 warehouse path (accepts s3:// or s3a://, normalized to s3://).",
      };
    default:
      return {
        placeholder: "s3://iceberg-warehouse/fusion-cdc/",
        help: "Accepts s3:// or s3a:// (normalized to s3://).",
      };
  }
}

/** Catalogs whose files lie in a bucket of the customer's own, so that we choose how they are encrypted. */
export const hasOwnBucket = (catalogType: CatalogType) => usesAws(catalogType) && catalogType !== "s3tables";

/** Unity Catalog and BigLake give access to storage themselves; no AWS keys are needed. */
export const usesAws = (catalogType: CatalogType) => catalogType !== "unity" && catalogType !== "biglake";

export function buildConnectionConfig(form: IcebergDestinationConfig): IcebergDestinationConfig {
  // A leftover Nessie branch would make the server take any REST catalog for a Nessie one.
  const nessie = form.catalog_type === "nessie" ? {} : { nessie_uri: "", nessie_ref: "" };
  return {
    ...form,
    ...nessie,
    ...(hasOwnBucket(form.catalog_type) ? {} : { sse_type: "none" as const, sse_kms_key_id: "" }),
    format_version: form.format_version ?? null,
    warehouse: normalizeWarehouse(form.warehouse),
  };
}

export function validateIcebergForm(
  form: IcebergDestinationConfig,
  // On edit the server never returns the secret; leaving it blank keeps the stored one.
  { secretStored = false, sqlStored = false }: { secretStored?: boolean; sqlStored?: boolean } = {},
): string[] {
  const errors: string[] = [];
  if (!form.catalog_name) errors.push("Catalog name is required");
  if (!form.namespace) errors.push("Namespace is required");
  if (!form.warehouse) errors.push("Warehouse is required");

  switch (form.catalog_type) {
    case "rest":
      if (!form.catalog_uri) errors.push("REST catalog URI is required");
      break;
    case "nessie":
      if (!form.nessie_uri) errors.push("Nessie URI is required");
      break;
    case "glue":
      if (!form.glue_region) errors.push("Glue region is required");
      break;
    case "polaris":
      if (!form.catalog_uri) errors.push("Polaris address is required");
      break;
    case "unity":
      if (!form.catalog_uri?.startsWith("https://")) errors.push("The workspace address must start with https://");
      if (form.format_version === 2 || form.readers?.includes("athena")) errors.push("Unity Catalog takes changed rows only in format v3, which Athena cannot read");
      break;
    case "s3tables":
      if (!/^arn:aws[a-z-]*:s3tables:[a-z0-9-]+:\d{12}:bucket\/[a-z0-9.-]+$/.test(form.warehouse)) errors.push("The warehouse must be the ARN of a table bucket");
      break;
    case "sql":
      if (form.sql_catalog_uri ? !/^(postgres(ql)?|mysql|mariadb)(\+[a-z0-9]+)?:\/\/\S+$/.test(form.sql_catalog_uri) : !sqlStored)
        errors.push("The database address must look like postgresql://user:password@host:5432/database");
      if (!/^s3a?:\/\//.test(form.warehouse)) errors.push("The warehouse must be the place of the tables: s3://bucket/folder");
      break;
    case "biglake":
      if (!form.gcp_project_id) errors.push("Google Cloud project is required");
      if (!/^(gs|bl):\/\//.test(form.warehouse)) errors.push("The warehouse must start with gs:// or bl://");
      break;
    default:
      errors.push(`The ${form.catalog_type} catalog cannot receive live changes. Choose another one`);
  }

  if (!usesAws(form.catalog_type)) return errors;

  if (form.auth_mode === "access_key") {
    if (!form.aws_access_key_id) errors.push("AWS access key id is required");
    if (!form.aws_secret_access_key && !secretStored) errors.push("AWS secret access key is required");
  } else if (form.auth_mode === "sts_assume") {
    if (!form.target_role_arn) errors.push("Target role ARN is required");
  }
  // irsa needs no ARN: the engine uses the pod's own identity when it is blank, and only
  // assumes a role when one is given.

  if (form.sse_type === "sse-kms" || form.sse_type === "dsse-kms") {
    if (!form.sse_kms_key_id) errors.push("KMS key id is required for SSE-KMS");
  }
  return errors;
}
