import { useQuery } from "@tanstack/react-query";
import type { StatusKind } from "@/lib/status";
import { get } from "../api";

export type VerdictName = "same" | "differs" | "repaired" | "uncertain" | "partly" | "failed";

export interface CompareOptions {
  recent?: { time_column: string; hours: number };
  repair?: boolean;
  other?: { destination_id: string; schema: string; table: string; name: string; deleted_column: string; lag_minutes: number };
  /** Why a schedule did not load rows again although it should. */
  no_repair?: string;
}

interface Copy {
  connection_id: string;
  connection_name: string | null;
  copy_kind: string | null;
  copy_name: string | null;
  table_ref: string;
}

export interface ComparableTable extends Copy {
  source_kind: string;
  why_not: string | null;
  why_no_repair: string | null;
  read_whole: boolean;
  time_columns: string[];
}

export interface Run extends Copy {
  proof_run_id: string;
  proof_schedule_id: string | null;
  verdict: VerdictName | null;
  /** Of the job while there is no verdict. */
  status: string;
  reason: string | null;
  counts: Partial<Record<"source_rows" | "lake_rows" | "missing" | "extra" | "different" | "duplicates" | "unconfirmed" | "suppressed_rows" | "loaded_again" | "still_wrong", number>>;
  options: CompareOptions;
  started_at: string;
  finished_at: string | null;
}

export interface Skipped {
  column: string;
  reason: string;
}

export interface Result {
  source_rows: number;
  lake_rows: number;
  missing: number;
  extra: number;
  different: number;
  duplicates: number;
  unconfirmed: number;
  suppressed_rows: number;
  columns_compared: string[] | null;
  columns_skipped: Skipped[] | null;
  columns_rounded: Skipped[] | null;
  columns_different: Record<string, number> | null;
  notes: string[] | null;
  since: string | null;
  repair?: { sent: number; fixed: number; left: number; reason: string };
  beside?: Beside;
}

export interface BesideColumn {
  column: string;
  source: string;
  ours: string;
  theirs: string;
  ours_note: string;
  theirs_note: string;
  ours_different: number;
  theirs_different: number;
}

export interface Beside {
  name: string;
  kind: string;
  reason: string;
  other: Result | null;
  verdict?: { verdict: VerdictName; reason: string };
  both_right: number;
  only_ours_wrong: number;
  only_theirs_wrong: number;
  both_wrong: number;
  columns: BesideColumn[];
}

export interface RunDetail extends Run {
  result: Result | null;
}

export interface Schedule extends Copy {
  proof_schedule_id: string;
  options: CompareOptions;
  every_hours: number;
  next_at: string;
  enabled: boolean;
  last: { proof_run_id: string; verdict: VerdictName | null; reason: string | null; finished_at: string | null } | null;
}

export interface Place {
  destination_id: string;
  name: string;
  kind: string;
}

export const VERDICT: Record<VerdictName, { kind: StatusKind; label: string }> = {
  same: { kind: "healthy", label: "The same" },
  differs: { kind: "failed", label: "Different" },
  repaired: { kind: "healthy", label: "Loaded again" },
  uncertain: { kind: "lagging", label: "Not certain" },
  partly: { kind: "lagging", label: "Partly compared" },
  failed: { kind: "failed", label: "Not compared" },
};

const KEY = ["platform", "proofs"] as const;
export const PROOFS_KEY = KEY;

export const useComparable = () => useQuery({ queryKey: [...KEY, "tables"], queryFn: () => get<ComparableTable[]>("/proofs/tables") });

export const usePlaces = (wanted: boolean) =>
  useQuery({ queryKey: [...KEY, "places"], queryFn: () => get<Place[]>("/proofs/places"), enabled: wanted });

export const useRuns = () =>
  useQuery({
    queryKey: [...KEY, "runs"],
    queryFn: () => get<Run[]>("/proofs/runs", { limit: 500 }),
    refetchInterval: (q) => (q.state.data?.some((r) => !r.verdict) ? 5_000 : 60_000),
  });

export const useRun = (id: string) =>
  useQuery({
    queryKey: [...KEY, "runs", id],
    queryFn: () => get<RunDetail>(`/proofs/runs/${id}`),
    refetchInterval: (q) => (q.state.data?.verdict ? false : 5_000),
  });

export const useSchedules = () =>
  useQuery({ queryKey: [...KEY, "schedules"], queryFn: () => get<Schedule[]>("/proofs/schedules"), refetchInterval: 60_000 });
