import type { SchemaRecord } from "@/lib/records";

export interface SchemaColumn {
  column_name?: string;
  data_type?: string;
  is_nullable?: boolean;
  is_primary_key?: boolean;
}

export interface SchemaTable {
  table_name?: string;
  name?: string;
  schema_name?: string;
  columns?: SchemaColumn[];
}

/** Flatten a source's discovery_cache ({ schemas: [{ schema_name, tables }] }) into a table list. */
export function tablesFromCache(cache: { schemas?: SchemaRecord[] } | null | undefined): SchemaTable[] {
  const schemas = cache?.schemas;
  if (!Array.isArray(schemas)) return [];
  return schemas.flatMap((s) => (s.tables ?? []).map((t) => ({ ...t, schema_name: t.schema_name ?? s.schema_name })));
}
