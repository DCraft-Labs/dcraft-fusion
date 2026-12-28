/** Records of the API that several screens show. Fields are as in control-plane/app/schemas; optional where a list leaves them out. */

export interface ConnectorDefinition {
  connector_id: string;
  connector_name?: string;
  connector_type?: string;
  /** Older servers. */
  type?: string;
  category?: string;
  latest_version?: string;
}

export interface SourceRecord {
  source_id: string;
  source_name: string;
  status?: string;
  host?: string;
  port?: number | null;
  database_name?: string;
  connector_type?: string;
  connector_definition_id?: string;
  connector_definition_name?: string | null;
  connector_definition_type?: string | null;
  connector_definition?: { connector_type?: string } | null;
  connection_test_status?: string | null;
}

export interface DestinationRecord {
  destination_id: string;
  destination_name: string;
  status?: string;
  host?: string | null;
  port?: number | null;
  database_name?: string | null;
  schema_name?: string | null;
  bucket_name?: string | null;
  connector_type?: string;
  connector_definition_id?: string;
  connector_definition_type?: string | null;
  connector_definition?: { connector_type?: string; connector_name?: string } | null;
  connection_config?: Record<string, unknown> | null;
  config?: Record<string, unknown> | null;
  connection_test_status?: string | null;
}

export interface StreamRecord {
  stream_id: string;
  connection_id?: string;
  stream_name?: string | null;
  source_table_name?: string | null;
  source_schema_name?: string | null;
  destination_table_name?: string | null;
  destination_schema_name?: string | null;
  primary_keys?: string[] | null;
  cursor_field?: string | null;
  transform_overrides?: Record<string, unknown> | null;
  is_enabled?: boolean;
}

/** The name of its source table. */
export const tableOf = (s: StreamRecord): string => s.source_table_name ?? s.stream_name ?? "table";

export interface ConnectionRecord {
  connection_id: string;
  connection_name: string;
  status: string;
  source_id: string;
  destination_id: string;
  sync_mode?: string | null;
  sync_type?: string | null;
  resource_limits?: Record<string, unknown> | null;
  created_at?: string;
  updated_at?: string;
  source?: Partial<SourceRecord> | null;
  destination?: Partial<DestinationRecord> | null;
  streams?: StreamRecord[] | null;
}

export interface LoadPartition {
  chunk_seq: number;
  status: string;
  progress_pct?: number | null;
  rows_written?: number | null;
  rows_estimated?: number | null;
}

/** `/connections/{id}/initial-load/progress` */
export interface LoadProgress {
  phase?: string;
  progress_pct?: number | null;
  rows_written?: number | null;
  rows_estimated?: number | null;
  eta_seconds?: number | null;
  duration_seconds?: number | null;
  throughput_rows_per_sec?: number | null;
  partitions?: LoadPartition[] | null;
  partitions_total?: number | null;
  error_message?: string | null;
  error?: string | null;
}

export interface ColumnRecord {
  column_name: string;
  data_type?: string;
  is_primary_key?: boolean;
  is_nullable?: boolean;
  is_json_candidate?: boolean;
}

/** A table of `/sources/{id}/schemas` or of a discovery. */
export interface TableRecord {
  table_name?: string;
  name?: string;
  schema_name?: string | null;
  /** Joined with commas. */
  primary_key?: string | null;
  cursor_field?: string | null;
  estimated_rows?: number | null;
  row_count?: number | null;
  /** The database's own estimate, not a count. */
  row_count_estimated?: boolean;
  columns?: ColumnRecord[];
}

export interface SchemaRecord {
  schema_name: string;
  tables?: TableRecord[];
}

export interface TestCheckAnswer {
  label: string;
  ok: boolean;
  message?: string;
}

/** The answer of a connection test or a tunnel test. */
export interface TestAnswer {
  status?: string;
  ok?: boolean;
  message?: string | null;
  error?: string | null;
  error_details?: string | null;
  checks?: TestCheckAnswer[] | null;
  /** The test passed, and something should still be done. `warning_sql` is what to run at the source. */
  warning?: string | null;
  warning_sql?: string | null;
}
