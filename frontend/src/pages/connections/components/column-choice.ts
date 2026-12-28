import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { ColumnMeta } from "./transform-steps";

/** Which columns of a table are copied, and under which names. */
export interface ColumnChoice {
  /** Names at the source. Null: every column, also ones added later. */
  columns: string[] | null;
  /** Name at the source to name at the destination. */
  renames: Record<string, string>;
}

export const ALL_COLUMNS: ColumnChoice = { columns: null, renames: {} };

export const isCopied = (choice: ColumnChoice, column: string) => choice.columns === null || choice.columns.includes(column);

const nameOf = (choice: ColumnChoice, column: string) => choice.renames[column]?.trim() || column;

/** The columns that arrive, under the names that transform steps have to use. */
export const arriving = (columns: ColumnMeta[], choice: ColumnChoice = ALL_COLUMNS): ColumnMeta[] =>
  columns.filter((c) => isCopied(choice, c.column_name)).map((c) => ({ ...c, column_name: nameOf(choice, c.column_name) }));

/** What the server is told. Nothing for a table that copies everything and always did. */
export const choicePayload = (choice: ColumnChoice | undefined) =>
  choice && {
    selected_columns: choice.columns,
    column_mapping: Object.fromEntries(
      Object.entries(choice.renames).filter(([from, to]) => to.trim() && to.trim() !== from && isCopied(choice, from)),
    ),
  };

export const choiceKey = (choice: ColumnChoice | undefined) => JSON.stringify(choicePayload(choice ?? ALL_COLUMNS));

export interface ChoiceRule {
  possible: boolean;
  reason: string;
}

/** Whether columns can be left out between a source and a destination, and if not, why. */
export function useChoiceRule(sourceId?: string, destinationId?: string) {
  return useQuery({
    queryKey: ["capture", "columns", "possible", sourceId, destinationId],
    queryFn: () =>
      api
        .get<ChoiceRule>("/capture/columns/possible", { params: { source_id: sourceId, destination_id: destinationId } })
        .then((r) => r.data),
    enabled: !!sourceId && !!destinationId,
  }).data;
}

export interface SavedChoice extends ColumnChoice {
  stream_id: string;
  emptied: string[];
  never_applied: boolean;
}

export function useSavedChoices(connectionId?: string) {
  return useQuery({
    queryKey: ["capture", "columns", connectionId],
    queryFn: () => api.get<SavedChoice[]>(`/capture/connections/${connectionId}/columns`).then((r) => r.data),
    enabled: !!connectionId,
  });
}
