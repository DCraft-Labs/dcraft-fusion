/** Response of control-plane/app/api/table_checks.py, and the form for the limits. */

export interface Limits {
  is_watched: boolean | null;
  time_column: string | null;
  behind_minutes: number | null;
  drop_percent: number | null;
  empty_points: number | null;
  check_values: boolean | null;
  check_links: boolean | null;
}

export interface Link {
  table_link_id: string;
  child_columns: string[];
  parent_table: string;
  parent_columns: string[];
  origin: "source" | "name" | "person";
  state: "proposed" | "checked" | "refused";
  wait_minutes: number;
  orphan_rows: number | null;
  on_the_way: number;
  examples: string[];
  problem: string | null;
  checked_at: string | null;
}

export interface Finding {
  column: string;
  kind: "sentinel" | "placeholder_date" | "number_text" | "empty_text" | "spellings";
  rows: number;
  of: number;
  examples: (string | number | string[])[];
  hidden: boolean;
  rule: Record<string, string[]> | null;
  normal: boolean;
}

export interface TableCheck {
  source_table: string;
  copy_table: string | null;
  is_watched: boolean;
  set: Limits;
  behind_minutes: number;
  drop_percent: number;
  empty_points: number;
  time_column: string | null;
  source_newest: string | null;
  copy_newest: string | null;
  behind_since: string | null;
  is_behind: boolean;
  fresh_problem: string | null;
  row_count: number | null;
  rows_before: number | null;
  lost_rows: boolean;
  emptier: { column: string; before: number; now: number }[];
  content_problem: string | null;
  check_values: boolean;
  findings: Finding[];
  values_at: string | null;
  values_problem: string | null;
  check_links: boolean;
  links: Link[];
  checked_at: string | null;
}

export interface TableChecks {
  state: "on" | "off" | "paused" | "loading";
  all_tables: Limits;
  usual: Pick<Record<keyof Limits, number>, "behind_minutes" | "drop_percent" | "empty_points">;
  tables: TableCheck[];
}

export interface LimitsForm {
  is_watched: "" | "yes" | "no";
  check_values: "" | "yes" | "no";
  check_links: "" | "yes" | "no";
  time_column: string;
  behind_minutes: string;
  drop_percent: string;
  empty_points: string;
}

export const NUMBERS = [
  { key: "behind_minutes", max: 10080, label: "Copy may be behind for (minutes)" },
  { key: "drop_percent", max: 100, label: "Rows may drop within a day by (%)" },
  { key: "empty_points", max: 100, label: "Empty values may rise by (percentage points)" },
] as const;

const choiceOf = (set: boolean | null | undefined) => (set === null || set === undefined ? "" : set ? "yes" : "no");

export function formOf(set: Limits): LimitsForm {
  const text = (n: number | null) => (n === null ? "" : String(n));
  return {
    is_watched: set.is_watched === null ? "" : set.is_watched ? "yes" : "no",
    check_values: choiceOf(set.check_values),
    check_links: choiceOf(set.check_links),
    time_column: set.time_column ?? "",
    behind_minutes: text(set.behind_minutes),
    drop_percent: text(set.drop_percent),
    empty_points: text(set.empty_points),
  };
}

export function problemsOf(form: LimitsForm): Partial<Record<keyof LimitsForm, string>> {
  const out: Partial<Record<keyof LimitsForm, string>> = {};
  for (const { key, max } of NUMBERS) {
    const n = Number(form[key]);
    if (form[key].trim() && !(Number.isInteger(n) && n >= 1 && n <= max)) out[key] = `Enter a whole number from 1 to ${max}, or leave it empty.`;
  }
  return out;
}

export function bodyOf(form: LimitsForm, table: string) {
  const number = (text: string) => (text.trim() ? Number(text) : null);
  return {
    source_table: table,
    is_watched: form.is_watched === "" ? null : form.is_watched === "yes",
    check_values: form.check_values === "" ? null : form.check_values === "yes",
    check_links: form.check_links === "" ? null : form.check_links === "yes",
    time_column: table ? form.time_column.trim() || null : null,
    behind_minutes: number(form.behind_minutes),
    drop_percent: number(form.drop_percent),
    empty_points: number(form.empty_points),
  };
}
