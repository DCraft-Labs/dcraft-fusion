import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";

export interface DlqOverview {
  total: number;
  connections: { connection_id: string; connection_name: string; changes: number; loads: number }[];
}

export interface ChangeGroup {
  table_ref: string | null;
  reason: string;
  count: number;
  /** Messages whose rows may have changed again since. */
  needs_force: number;
  /** Messages that cannot be sent again: the table has to be loaded again. */
  not_usable: number;
  first_at: string;
  last_at: string;
}

export interface OneChange {
  id: string;
  table_ref: string | null;
  reason: string;
  at: string;
  rows: number;
  needs_force: boolean;
  usable: boolean;
}

export interface FailedLoad {
  task_id: string;
  table: string | null;
  reason: string;
  at: string | null;
  can_retry: boolean;
}

export interface DlqDetail {
  connection_id: string;
  connection_name: string;
  /** Who set the changes aside, such as "lake writer". */
  writer: string;
  /** The messages can be listed and sent again one by one. */
  can_list: boolean;
  changes_total: number;
  changes_complete: boolean;
  changes: ChangeGroup[];
  loads: FailedLoad[];
}

export function useDlqOverview() {
  return useQuery({
    queryKey: ["dlq"],
    queryFn: () => api.get<DlqOverview>("/dlq").then((r) => r.data),
    refetchInterval: 15_000,
  });
}

export function useDlqDetail(connectionId: string | undefined) {
  return useQuery({
    queryKey: ["dlq", connectionId],
    queryFn: () => api.get<DlqDetail>(`/dlq/${connectionId}`).then((r) => r.data),
    enabled: !!connectionId,
    refetchInterval: 15_000,
  });
}

export const CHANGES_PAGE = 100;

export function useSingleChanges(connectionId: string, reason: string | null, after?: string) {
  return useQuery({
    queryKey: ["dlq", connectionId, "changes", reason, after],
    queryFn: () =>
      api.get<OneChange[]>(`/dlq/${connectionId}/changes`, { params: { reason, after, limit: CHANGES_PAGE } }).then((r) => r.data),
    enabled: reason !== null,
    refetchInterval: 15_000,
  });
}
