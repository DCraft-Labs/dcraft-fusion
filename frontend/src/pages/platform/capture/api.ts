import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { get } from "../api";

export type CopyWay = "follow" | "once" | "changes";

/** How a connection copies, as it is saved. */
export interface CopySettings {
  copy_mode: CopyWay;
  repeat_minutes: number | null;
  next_copy_at: string | null;
  on_breaking_change: "continue" | "hold";
}

export interface CopyState extends CopySettings {
  last_copy_at: string | null;
  /** Way of copying to why this connection cannot do it. */
  not_possible: Partial<Record<CopyWay, string>>;
  warning: string;
  message: string;
}

export interface Hold {
  hold_id: string;
  stream_id: string;
  table: string;
  changes: { kind: string; text: string }[];
  opened_at: string;
  time_left: string;
}

export interface Reading {
  page_pause_ms: number;
  slow_page_ms: number | null;
  slot_limit_bytes: number | null;
  spill_alert_bytes: number | null;
  can_warn_of_spill: boolean;
  /** Why there cannot be a limit; empty when there can. */
  no_slot_limit: string;
  log: string;
  kept_seconds: number | null;
  left_seconds: number | null;
  read_until: string | null;
  held_bytes: number | null;
  given_up_at: string | null;
}

export interface TableChecks {
  problems: { table: string; problem: string }[];
  text: string;
  sql: string;
  not_checked: string;
}

export const DEFAULT_COPY: CopySettings = { copy_mode: "follow", repeat_minutes: null, next_copy_at: null, on_breaking_change: "continue" };

const failed = (title: string) => (err: unknown) => notify.error(title, { description: formatApiDetail(err) });

export const saveCopySettings = (connectionId: string, settings: CopySettings) =>
  api.put<CopyState>(`/capture/connections/${connectionId}/mode`, settings).then((r) => r.data);

export const useCopySettings = (connectionId?: string) =>
  useQuery({
    queryKey: ["capture", "mode", connectionId],
    queryFn: () => get<CopyState>(`/capture/connections/${connectionId}/mode`),
    enabled: !!connectionId,
  });

export const useNotPossible = (sourceId?: string, destinationId?: string) =>
  useQuery({
    queryKey: ["capture", "modes", sourceId, destinationId],
    queryFn: () => get<Pick<CopyState, "not_possible">>("/capture/modes/possible", { source_id: sourceId, destination_id: destinationId }),
    enabled: !!sourceId && !!destinationId,
  }).data?.not_possible;

/** Everything a changed way of copying can change on the page of a connection. */
function useRefresh(connectionId: string) {
  const queryClient = useQueryClient();
  return () => {
    void queryClient.invalidateQueries({ queryKey: ["capture"] });
    void queryClient.invalidateQueries({ queryKey: ["connections", connectionId] });
    void queryClient.invalidateQueries({ queryKey: ["alerts"] });
  };
}

export function useSaveCopySettings(connectionId: string) {
  const refresh = useRefresh(connectionId);
  return useMutation({
    mutationFn: (settings: CopySettings) => saveCopySettings(connectionId, settings),
    onSuccess: (saved) => {
      refresh();
      notify.success(saved.message || "Saved.");
    },
  });
}

export function useCopyAgain(connectionId: string) {
  const refresh = useRefresh(connectionId);
  return useMutation({
    mutationFn: () => api.post<CopyState>(`/capture/connections/${connectionId}/copy-again`).then((r) => r.data),
    onSuccess: (done) => {
      refresh();
      notify.success("The next copy starts", { description: done.message });
    },
    onError: failed("The copy was not started"),
  });
}

export const useHolds = (connectionId?: string) =>
  useQuery({
    queryKey: ["capture", "holds", connectionId],
    queryFn: () => get<Hold[]>(`/capture/connections/${connectionId}/holds`),
    enabled: !!connectionId,
    refetchInterval: 30_000,
  });

export function useDecide(connectionId: string) {
  const refresh = useRefresh(connectionId);
  return useMutation({
    mutationFn: ({ hold, decision }: { hold: Hold; decision: "continue" | "reload" }) =>
      api.post<{ message: string }>(`/capture/connections/${connectionId}/holds/${hold.hold_id}`, { decision }).then((r) => r.data),
    onSuccess: (done) => notify.success("Decided", { description: done.message }),
    onError: failed("The decision was not saved"),
    onSettled: refresh,
  });
}

export interface ReloadQuestion {
  stream_ids: string[];
  key_from?: string | number;
  key_to?: string | number;
}

export function useReloadTables(connectionId: string) {
  const refresh = useRefresh(connectionId);
  return useMutation({
    mutationFn: (question: ReloadQuestion) =>
      api.post<{ message: string; tables: number }>(`/capture/connections/${connectionId}/reload`, question).then((r) => r.data),
    onSuccess: refresh,
  });
}

export const useReading = (sourceId: string) =>
  useQuery({ queryKey: ["capture", "reading", sourceId], queryFn: () => get<Reading>(`/capture/sources/${sourceId}/reading`) });

export function useSaveReading(sourceId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (settings: Pick<Reading, "page_pause_ms" | "slow_page_ms" | "slot_limit_bytes" | "spill_alert_bytes">) =>
      api.put<Reading>(`/capture/sources/${sourceId}/reading`, settings).then((r) => r.data),
    onSuccess: (saved) => {
      queryClient.setQueryData(["capture", "reading", sourceId], saved);
      notify.success("Saved", { description: "The capture worker uses it within a minute." });
    },
  });
}

/** Which of these tables would stop the whole source, asked at the source itself. */
export const useTableChecks = (sourceId: string | undefined, tables: { schema_name: string; table_name: string }[]) =>
  useQuery({
    queryKey: ["capture", "table-checks", sourceId, tables],
    queryFn: () => api.post<TableChecks>(`/capture/sources/${sourceId}/table-checks`, { tables }).then((r) => r.data),
    enabled: !!sourceId && tables.length > 0,
    placeholderData: (before) => before,
  });

export interface LeftOut {
  connection_id: string;
  connection_name: string;
  columns: string[];
  emptied: string[];
}

export const useLeftOut = (tableRef: string) =>
  useQuery({
    queryKey: ["capture", "left-out", tableRef],
    queryFn: () => get<LeftOut[]>("/capture/columns/left-out", { table_ref: tableRef }),
    enabled: !!tableRef,
  });
