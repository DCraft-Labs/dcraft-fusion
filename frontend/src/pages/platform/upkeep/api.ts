import { useQuery } from "@tanstack/react-query";
import type { StatusKind } from "@/lib/status";
import { get } from "../api";
import type { UpkeepSettings } from "../types";

/** What the module's screens say about it. */
export const UPKEEP_TEXT = {
  module: "upkeep" as const,
  question: "Is my lake healthy?",
  whenOn: "Measures lake tables, merges small files and removes old versions. A table without automatic upkeep is only measured, and loses its oldest versions when it has more than 10,000 of them (you can change this limit).",
  whenOff: "Automatic upkeep stops for every table. Small files and old snapshots build up again, which makes queries slower and storage larger.",
};

export type Health = "good" | "needs_work" | "bad";
export type RunKind = "measure" | "compact" | "expire" | "remove_orphans" | "upgrade_v3" | "waste";

export const DEFAULT_GUARD = 10_000;

/** The module's options. */
export interface UpkeepOptions {
  price_per_gb_month?: number | null;
  currency?: string;
  guard_snapshots?: number;
  classes?: Record<string, ClassPrices>;
}

/** Of one storage class: per GB and month, per GB read, per 1,000 files moved into it. */
export interface ClassPrices {
  store?: number;
  read?: number;
  move?: number;
}

/** Null: a price is missing. */
export interface ColdEstimate {
  saves_month: number | null;
  move_cost: number | null;
  read_all_cost: number | null;
  /** Share of the files read in a month above which the cheaper class costs more. */
  worth_below: number | null;
}

export interface ColdPreview extends ColdEstimate {
  files: number;
  bytes: number;
  small_files: number;
  other_class_files: number;
  by_column?: string;
  old_versions: boolean;
  keeps_copies: boolean | null;
}

export interface TableStorage {
  refused: string | null;
  provider: "s3" | "gcs" | "azure" | null;
  measured_at: string | null;
  currency: string;
  price_per_gb_month: number | null;
  classes: { name: string; cold: boolean; offline: boolean; files: number; bytes: number; current_bytes: number; cost_month: number | null; read_all_cost: number | null }[];
  choices: { name: string; min_days: number; prices: ClassPrices }[];
  proposal: ({ days: number; storage_class: string; files: number; bytes: number; by_column: string | null } & ColdEstimate) | null;
  days: number | null;
  storage_class: string | null;
  state: "off" | "needs_preview" | "previewing" | "ready" | "on";
  preview: ColdPreview | null;
  preview_at: string | null;
  preview_error: string | null;
  approved_at: string | null;
  last_run: { status: string; finished_at: string | null; result: Record<string, unknown>; error: string | null } | null;
}

/** Null: not known, or no price is set. */
export interface WastePart {
  bytes: number | null;
  files: number | null;
  cost_month: number | null;
}

export interface Retention {
  days: number | null;
  time_column: string | null;
  /** Those that hold a date or a time. */
  columns: string[];
  state: "off" | "no_column" | "needs_preview" | "previewing" | "ready" | "on" | "held";
  holds: number;
  preview: { rows: number; before: string; days: number; time_column: string; rows_without_date: number } | null;
  preview_at: string | null;
  preview_error: string | null;
  approved_at: string | null;
  last_run: { status: string; finished_at: string | null; result: Record<string, unknown>; error: string | null } | null;
}

export type HistoryMode = "off" | "beside" | "instead";

export interface TableHistory {
  mode: HistoryMode;
  history_table: string;
  /** Modes that are not possible for this table, with the reason. */
  refused: Partial<Record<HistoryMode, string>>;
  since: string | null;
  /** The lake writer works with the present choice. */
  taken: boolean;
  /** The history does not hold every present row yet. */
  begins: boolean;
  reload_due: boolean;
  last_run: { status: string; finished_at: string | null; result: Record<string, unknown>; error: string | null } | null;
}

export interface OneStep {
  connection_id: string;
  connection_name: string;
  catalog: string | null;
  on: boolean;
  /** "server": only the server knows, and the lake writer asks it. */
  possible: "yes" | "server" | "no";
  note: string | null;
}

export interface UpkeepTable {
  table_ref: string;
  destination_id: string | null;
  format_version: number | null;
  row_count: number | null;
  total_bytes: number | null;
  data_files: number | null;
  small_files: number | null;
  delete_files: number | null;
  snapshots: number | null;
  /** Null until the first measurement. */
  health: Health | null;
  reasons: string[];
  measured_at: string | null;
  last_job: { kind: string; status: string; finished_at: string | null } | null;
}

export interface UpkeepTableDetail extends UpkeepTable {
  /** Null: the table has no rule. Then only the number of its versions is limited, to guard_snapshots. */
  settings: UpkeepSettings | null;
  history: { job_id: string; kind: string; status: string; finished_at: string | null; result: Record<string, unknown>; error: string | null }[];
  guard_snapshots: number;
  catalog: string | null;
  /** Jobs that cannot run on this table, with the reason. */
  refused: Partial<Record<RunKind, string>>;
  /** By which files can be sorted. */
  columns: string[];
  sort_proposal: { columns: string[]; reason: string } | null;
  waste: {
    measured_at: string;
    currency: string;
    price_per_gb_month: number | null;
    current: WastePart;
    old_versions: WastePart;
    unused: WastePart;
    small_files: WastePart;
    waiting_bytes: number;
    other_bytes: number;
  } | null;
}

export interface UpkeepSummary {
  tables: number;
  good: number;
  needs_work: number;
  bad: number;
  bytes_total: number;
  files_removed_30d: number;
  bytes_freed_30d: number;
}

export const money = (amount: number, currency: string, digits = 2) =>
  new Intl.NumberFormat(undefined, { style: "currency", currency, minimumFractionDigits: 2, maximumFractionDigits: digits }).format(amount);
export const cost = (amount: number, currency: string) => (amount > 0 && amount < 0.01 ? `under ${money(0.01, currency)}` : money(amount, currency));

export const HEALTH: Record<Health, { kind: StatusKind; label: string }> = {
  good: { kind: "healthy", label: "Good" },
  needs_work: { kind: "lagging", label: "Needs work" },
  bad: { kind: "failed", label: "Bad" },
};
export const NOT_MEASURED = { kind: "neutral" as StatusKind, label: "Not measured" };

export const useUpkeepSummary = () =>
  useQuery({ queryKey: ["platform", "upkeep", "summary"], queryFn: () => get<UpkeepSummary>("/upkeep/summary"), refetchInterval: 30_000 });

export const useUpkeepTables = () =>
  useQuery({ queryKey: ["platform", "upkeep", "tables"], queryFn: () => get<UpkeepTable[]>("/upkeep/tables"), refetchInterval: 30_000 });

export const useUpkeepTable = (tableRef: string) =>
  useQuery({
    queryKey: ["platform", "upkeep", "tables", tableRef],
    queryFn: () => get<UpkeepTableDetail>(`/upkeep/tables/${encodeURIComponent(tableRef)}`),
    refetchInterval: (q) => (q.state.data?.history.some((h) => ["queued", "running"].includes(h.status)) ? 5_000 : 30_000),
  });
