import type { ColumnTag, LakeTable, Tag } from "../types";

/** One column of a table, with everything known about it. */
export interface ColumnState {
  name: string;
  /** Empty: nobody checked it. More than one while the scan has several suggestions. */
  tags: ColumnTag[];
}

export interface TableState {
  table_ref: string;
  /** Null: the table was never measured, so its columns are not all known. */
  unchecked: number | null;
  suggested: number;
  protectedColumns: number;
  columns: ColumnState[];
}

export const isProtective = (tag: Tag) => tag !== "none";

/** Joins measured columns with tags. Names are compared without case, and shown as they were tagged. */
export function columnsOf(table: LakeTable | undefined, tags: ColumnTag[]): ColumnState[] {
  const byName = new Map<string, ColumnState>();
  for (const t of tags) {
    const key = t.column_name.toLowerCase();
    const at = byName.get(key) ?? { name: t.column_name, tags: [] };
    at.tags.push(t);
    byName.set(key, at);
  }
  for (const name of table?.columns ?? []) if (!byName.has(name)) byName.set(name, { name, tags: [] });
  return [...byName.values()].sort((a, b) => a.name.localeCompare(b.name));
}

export function tablesOf(tables: LakeTable[], tags: ColumnTag[]): TableState[] {
  const tagsOf = new Map<string, ColumnTag[]>();
  for (const t of tags) tagsOf.set(t.table_ref, [...(tagsOf.get(t.table_ref) ?? []), t]);
  const known = new Map(tables.map((t) => [t.table_ref, t]));
  return [...new Set([...known.keys(), ...tagsOf.keys()])].map((ref) => {
    const table = known.get(ref);
    const columns = columnsOf(table, tagsOf.get(ref) ?? []);
    return {
      table_ref: ref,
      columns,
      unchecked: table?.columns ? columns.filter((c) => c.tags.length === 0).length : null,
      suggested: columns.filter((c) => c.tags.some((t) => !t.confirmed)).length,
      protectedColumns: columns.filter((c) => c.tags.some((t) => isProtective(t.tag))).length,
    };
  });
}
