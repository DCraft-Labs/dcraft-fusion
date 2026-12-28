import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { Issue } from "@/pages/connections/detail/PipelinePosition";
import { formatNumber } from "@/lib/utils";

export interface Reload {
  table_ref: string;
  removed: number;
  /** Empty when the old rows were removed. */
  kept_because: string;
  ended_at: string;
}

export interface CopyState {
  /** The last complete reload of each table. */
  reloads: Reload[];
  shared: { table_ref: string; with: string[] }[];
  /** The destination that must be moved to the present writer first. */
  needs_move: string | null;
}

export interface WriterState {
  needs_move: boolean;
  moved_at: string | null;
  connections: string[];
}

export function useCopyState(connectionId: string | undefined) {
  return useQuery({
    queryKey: ["connect", "copy", connectionId],
    queryFn: () => api.get<CopyState>(`/connect/connections/${connectionId}/copy`).then((r) => r.data),
    enabled: !!connectionId,
    refetchInterval: 30_000,
  });
}

export function useWriterState(destinationId: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: ["connect", "writer", destinationId],
    queryFn: () => api.get<WriterState>(`/connect/destinations/${destinationId}/writer`).then((r) => r.data),
    enabled: !!destinationId && enabled,
  });
}

const tables = (n: number) => `${formatNumber(n)} table${n === 1 ? "" : "s"}`;

/** What is wrong with the copy, for the band and the drawer of the connection page. */
export function copyIssues(copy: CopyState | undefined, open: { destination: (id: string) => void; reloads: () => void }): { first: Issue[]; last: Issue[] } {
  if (!copy) return { first: [], last: [] };
  const { needs_move, shared } = copy;
  const kept = copy.reloads.filter((r) => r.kept_because);
  return {
    first: needs_move
      ? [
          {
            id: "needs-move",
            tone: "failed",
            title: "Nothing is written to this destination",
            text: "It was set up for the older PostgreSQL writer, which does not run any more. Until the destination is moved, other connections of the same source wait too.",
            action: { label: "Open destination", onClick: () => open.destination(needs_move) },
          },
        ]
      : [],
    last: [
      ...(kept.length
        ? [
            {
              id: "rows-kept",
              tone: "lagging" as const,
              title: `${tables(kept.length)} may still hold rows that are gone at the source`,
              text: `${kept[0].table_ref}: ${kept[0].kept_because}`,
              action: { label: "Show reloads", onClick: open.reloads },
            },
          ]
        : []),
      ...(shared.length
        ? [
            {
              id: "shared",
              tone: "lagging" as const,
              title: `${tables(shared.length)} ${shared.length === 1 ? "is" : "are"} filled by another connection too`,
              text:
                shared
                  .slice(0, 5)
                  .map((s) => `${s.table_ref} (also ${s.with.join(", ")})`)
                  .join("; ") + ". Rows deleted at the source during a pause stay there, because it is not known whose rows they are.",
            },
          ]
        : []),
    ],
  };
}

// ---------------------------------------------------------------- preview of transform steps
export interface PreviewQuestion {
  connection_id?: string;
  stream_id?: string;
  source_id?: string;
  destination_id?: string;
  source_schema_name?: string;
  source_table_name?: string;
  primary_keys?: string[];
  cursor_field?: string;
  transform_steps?: Record<string, unknown>;
  selected_columns?: string[] | null;
  column_mapping?: Record<string, string>;
}

export interface PreviewColumn {
  name: string;
  type_before: string | null;
  type_after: string | null;
  change: "same" | "type" | "added" | "removed";
}

export interface PreviewRow {
  before: Record<string, unknown>;
  after: Record<string, unknown> | null;
  error: string | null;
  changed: string[];
  misfits: string[];
}

export interface PreviewAnswer {
  refused: string | null;
  keys: string[];
  columns: PreviewColumn[];
  rows: PreviewRow[];
  findings: { kind: "set_aside" | "duplicate_keys" | "keys_changed" | "misfits" | "child_table"; count: number; rows: number[]; text: string }[];
  counts: { read: number; stored: number; set_aside: number; changed: number };
  complete: boolean;
}

export const askPreview = (question: PreviewQuestion, limit: number) =>
  api.post<PreviewAnswer>("/connect/preview", { ...question, limit }, { timeout: 90_000 }).then((r) => r.data);

