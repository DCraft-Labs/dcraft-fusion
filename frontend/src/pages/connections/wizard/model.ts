import type { Connector } from "@/pages/connect/api";
import { formatDuration } from "@/lib/utils";
import type { ConnectionPayload } from "../components/drafts";
import { arriving, choicePayload, type ColumnChoice } from "../components/column-choice";
import { buildTransformSpec, type ColumnMeta } from "../components/transform-steps";
import type { ColumnRecord, DestinationRecord, SourceRecord, TableRecord } from "@/lib/records";

export interface StreamConfig {
  name: string;
  schema_name?: string;
  primary_keys: string[];
  selected: boolean;
  dest_table_name?: string;
  /** Only asked for destinations of the connect service. The server uses "public" when it is empty. */
  dest_schema?: string;
  cursor_field?: string;
  columns: ColumnMeta[];
  /** Not set: every column is copied. */
  choice?: ColumnChoice;
  expanded: boolean;
}

export interface AdmissionMode {
  mode: "aggressive" | "normal" | "saver";
  fits: boolean;
  eta_seconds: number | null;
  cpu_millis: number;
  memory_mi: number;
  reason?: string | null;
}

export function formatCpuMillis(millis: number): string {
  return `${(millis / 1000).toFixed(millis % 1000 === 0 ? 0 : 2)} CPU`;
}

export function formatMemoryMi(mi: number): string {
  return mi >= 1024 ? `${(mi / 1024).toFixed(1)} GiB` : `${mi} MiB`;
}

export function formatEta(seconds: number | null | undefined): string {
  // 0 is what the server sends when it does not know how many rows there are.
  if (!seconds) return "Not known";
  return formatDuration(seconds);
}

export function getSourceType(s: Partial<SourceRecord> | null | undefined): string | undefined {
  return s?.connector_type ?? s?.connector_definition_type ?? s?.connector_definition?.connector_type;
}

export function getDestType(d: Partial<DestinationRecord> | null | undefined): string | undefined {
  return d?.connector_type ?? d?.connector_definition_type ?? d?.connector_definition?.connector_type;
}

export const INITIAL_CONFIG = {
  name: "",
  parallelism: "4",
  bulk_mode: "auto",
  committer_mode: "staged",
  drain_batch: "",
  cdc_batch_mode: "per_event",
  cdc_batch_max_events: "",
  cdc_batch_max_wait_minutes: "",
};

export type WizardConfig = typeof INITIAL_CONFIG;

/** Columns as the schema routes return them. */
export function toColumns(columns: ColumnRecord[] | undefined): ColumnMeta[] {
  return (columns ?? []).map((c) => ({
    column_name: c.column_name,
    data_type: c.data_type ?? "unknown",
    is_primary_key: c.is_primary_key ?? false,
    is_nullable: c.is_nullable ?? true,
    is_json_candidate: c.is_json_candidate ?? false,
    transforms: [],
  }));
}

/** A table as `/sources/{id}/schemas` returns it. The keys come joined with commas, so the columns are asked first. */
export function toStream(t: TableRecord, source?: Connector): StreamConfig {
  const columns = toColumns(t.columns);
  const flagged = columns.filter((c) => c.is_primary_key).map((c) => c.column_name);
  const joined = String(t.primary_key ?? "").split(",").filter(Boolean);
  const name = t.table_name ?? t.name ?? "";
  return {
    name,
    schema_name: t.schema_name ?? "",
    primary_keys: flagged.length ? flagged : joined,
    selected: false,
    dest_table_name: source && !t.schema_name ? tableNameFor(name) : name,
    cursor_field: t.cursor_field || undefined,
    columns,
    expanded: false,
  };
}

/** A table name for a topic, file or folder, whose own name may hold dots, slashes and spaces. */
export const tableNameFor = (name: string) => name.replace(/[^\p{L}\p{N}_]+/gu, "_").replace(/^_+|_+$/g, "") || "data";

/** Why the chosen tables cannot be used yet, or null. */
export function streamProblem(selected: StreamConfig[], source?: Connector): string | null {
  if (selected.length === 0) return "Select at least one table to continue.";
  const open = source?.cursor === "required" ? selected.find((s) => !s.cursor_field) : undefined;
  if (open) return `Choose a cursor column for ${open.name} to continue.`;
  const seen = new Set<string>();
  for (const s of selected) {
    const target = [s.dest_schema?.trim(), s.dest_table_name || s.name].filter(Boolean).join(".").toLowerCase();
    if (seen.has(target)) return `Two selected tables would be written to ${target}. Give one of them another destination table.`;
    seen.add(target);
  }
  return null;
}

/** The connection is always created as a draft; admission and activation follow. */
export function buildConnectionPayload(
  config: WizardConfig,
  sourceId: string,
  destinationId: string,
  streams: StreamConfig[],
  withCursor: boolean,
): ConnectionPayload {
  return {
    connection_name: config.name,
    source_id: sourceId,
    destination_id: destinationId,
    streams: streams.map((s) => {
      const transform_steps = buildTransformSpec(arriving(s.columns, s.choice));
      return {
        stream_name: s.name,
        stream_namespace: s.schema_name || null,
        source_table_name: s.name,
        source_schema_name: s.schema_name || null,
        destination_table_name: s.dest_table_name || s.name,
        destination_schema_name: s.dest_schema?.trim() || undefined,
        primary_keys: s.primary_keys,
        ...(withCursor && { cursor_field: s.cursor_field || null }),
        is_enabled: true,
        ...choicePayload(s.choice),
        transform_steps: transform_steps ?? null,
      };
    }),
    resource_limits: {
      parallelism: config.parallelism ? Number(config.parallelism) : undefined,
      bulk_mode: config.bulk_mode || undefined,
      committer_mode: config.committer_mode || undefined,
      drain_batch: config.drain_batch ? Number(config.drain_batch) : undefined,
      cdc_batch_mode: config.cdc_batch_mode || undefined,
      cdc_batch_max_events: config.cdc_batch_max_events ? Number(config.cdc_batch_max_events) : undefined,
      cdc_batch_max_wait_minutes: config.cdc_batch_max_wait_minutes
        ? Number(config.cdc_batch_max_wait_minutes)
        : undefined,
    },
    status: "draft",
  };
}
