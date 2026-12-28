import { choiceKey, type ChoiceRule, type ColumnChoice, type SavedChoice } from "../components/column-choice";
import type { ColumnMeta, StepsRunBy, TransformStep } from "../components/transform-steps";

export interface EditStreamState {
  stream_id: string;
  stream_name: string;
  source_schema_name: string;
  destination_table_name: string;
  destination_schema_name: string;
  primary_keys: string[];
  cursor_field: string;
  is_enabled: boolean;
  columns: ColumnMeta[];
  choice?: ColumnChoice;
  saved_choice?: SavedChoice;
  expanded: boolean;
  /** Saved steps with no matching column; written back unchanged. */
  orphan_steps?: TransformStep[];
  /** Spec as loaded, to tell whether the user changed any transform. */
  saved_spec?: string;
  /** Editable fields as last loaded or saved, to tell whether there are unsaved edits. */
  saved_snapshot?: string;
}

export function streamSnapshot(s: EditStreamState): string {
  return JSON.stringify([
    s.is_enabled,
    s.destination_table_name,
    s.destination_schema_name,
    s.primary_keys,
    s.cursor_field,
    s.columns.map((c) => c.transforms),
    choiceKey(s.choice),
  ]);
}

/** A table of the source that can be added. */
export interface SourceTable {
  key: string;
  schema: string;
  table: string;
  columns: ColumnMeta[];
}

/** What the user set for a table before adding it. */
export interface NewTable {
  dest_table: string;
  dest_schema: string;
  primary_keys: string[];
  cursor_field?: string;
  columns: ColumnMeta[];
  choice?: ColumnChoice;
  expanded: boolean;
}

/** What the types of the source and destination allow for a table. */
export interface TableRules {
  /** Null when the source follows changes by itself. */
  cursor: "optional" | "required" | null;
  /** Whether columns can be left out or renamed; not set while it is asked. */
  columns?: ChoiceRule;
  runBy: StepsRunBy;
  /** For the preview of transforms. */
  connectionId: string;
}

export const keyColumns = (columns: ColumnMeta[]) => columns.filter((c) => c.is_primary_key).map((c) => c.column_name);
