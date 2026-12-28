import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { get } from "../api";

export interface ShortcutQuery {
  fingerprint: string;
  sql_shape: string;
  runs: number;
  could_move: number;
  moved: number;
  fell_back: number;
  same: number;
  different: number;
  unclear: number;
  reused: number;
  saved_usd: number;
  could_save_usd: number;
  /** Why it stays on Trino. */
  reason: string;
  difference: string;
  trino_ms: number | null;
  duckdb_ms: number | null;
  /** Days since both engines first gave the same result, at most watch_days. */
  days: number;
  last_seen_at: string;
  /** Watched long enough, always with the same result. */
  ready: boolean;
}

export interface Shortcuts {
  /** Null: the service in front of Trino was never heard of. */
  seen_at: string | null;
  /** It reported in the last five minutes. */
  running: boolean;
  problem: string;
  runs: number;
  reused: number;
  moved: number;
  saved_usd: number;
  watch_days: number;
  compare: number;
  queries: ShortcutQuery[];
}

/** Part of the options of the cost module. policyd reads them. */
export interface ShortcutOptions {
  reuse?: { on?: boolean; minutes?: number; shared?: boolean };
  move?: { mode?: "off" | "watch" | "on"; max_bytes?: number };
}

const KEY = ["platform", "cost", "shortcuts"];
export const useShortcuts = (days: number) =>
  useQuery({ queryKey: [...KEY, days], queryFn: () => get<Shortcuts>("/cost/shortcuts", { days }), refetchInterval: 30_000 });

export function useWatchAgain() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: (fingerprint: string) => api.post(`/cost/shortcuts/${fingerprint}/watch-again`),
    onSuccess: () => { notify.success("The query is watched from the start"); return client.invalidateQueries({ queryKey: KEY }); },
    onError: (e) => notify.error("Couldn't reset the query", { description: formatApiDetail(e) }),
  });
}
