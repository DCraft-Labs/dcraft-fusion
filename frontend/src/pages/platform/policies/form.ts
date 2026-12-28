import { TABLE_REF } from "../components/TableInput";
import { splitList } from "../labels";
import type { MaskType, Policy, PolicyInput, PolicyModule, PolicyRule, Tag } from "../types";
import { GB } from "./describe";

export const LIMITS = [
  { key: "max_bytes_per_query", bytes: true, label: "Most data one query may read (GB)" },
  { key: "max_usd_per_query", bytes: false, label: "Most one query may cost (USD)", hint: "Needs a price per TB read for the engine." },
  { key: "daily_usd_budget", bytes: false, label: "Budget per day (USD)", hint: "Needs a price per TB read for the engine." },
  { key: "monthly_usd_budget", bytes: false, label: "Budget per month (USD)", hint: "Needs a price per TB read. A new shared budget counts from the moment the rule is on." },
  { key: "require_filter_over_bytes", bytes: true, label: "Needs a filter when it reads more than (GB)", hint: "Counted for each table." },
  { key: "block_select_star_over_bytes", bytes: true, label: "No SELECT * when it reads more than (GB)", hint: "Counted for each table." },
] as const;

type LimitKey = (typeof LIMITS)[number]["key"];

export interface PolicyForm {
  module: PolicyModule;
  name: string;
  subjects: string;
  tables: string;
  tools: string;
  engines: string;
  limits: Record<LimitKey, string>;
  shared: boolean;
  repeats: string;
  repeatMinutes: string;
  blockUnsure: boolean;
  effect: NonNullable<PolicyRule["effect"]>;
  tags: Tag[];
  columns: string;
  maskType: MaskType;
  rowFilter: string;
  regions: string;
  pauseRunning: boolean;
}

const lines = (items: string[] | undefined) => (items ?? []).join("\n");

export function toForm(module: PolicyModule, policy?: Policy): PolicyForm {
  const rule = policy?.rule ?? {};
  const text = (key: LimitKey, bytes: boolean) => (rule[key] === undefined ? "" : String(bytes ? rule[key]! / GB : rule[key]));
  return {
    module,
    name: policy?.name ?? "",
    subjects: lines(policy?.scope.subjects ?? ["*"]),
    tables: lines(policy?.scope.tables ?? ["*"]),
    tools: lines(policy?.scope.tools),
    engines: lines(policy?.scope.engines),
    limits: Object.fromEntries(LIMITS.map((l) => [l.key, text(l.key, l.bytes)])) as Record<LimitKey, string>,
    shared: !!rule.budget_shared,
    repeats: rule.max_repeats?.toString() ?? "",
    repeatMinutes: rule.repeat_minutes?.toString() ?? "10",
    blockUnsure: !!rule.block_unsure,
    effect: rule.effect ?? (module === "access" ? "mask" : "deny"),
    tags: rule.tags ?? ["personal"],
    columns: lines(rule.columns),
    maskType: rule.mask_type ?? "REDACT",
    rowFilter: rule.row_filter ?? "",
    regions: lines(rule.allowed_regions),
    pauseRunning: rule.pause_running === true,
  };
}

export type FormErrors = Partial<Record<"name" | "subjects" | "tables" | "tools" | "rule" | "tags" | "rowFilter" | "regions" | "shared" | "repeats" | "repeatMinutes" | LimitKey, string>>;

const whole = (text: string, from: number, to: number) => /^\d+$/.test(text.trim()) && Number(text) >= from && Number(text) <= to;

const wrong = (text: string, ok: (item: string) => boolean) => splitList(text).filter((item) => !ok(item));

export function check(f: PolicyForm): FormErrors {
  const e: FormErrors = {};
  if (!f.name.trim()) e.name = "Give the rule a name";
  const subjects = splitList(f.subjects);
  if (subjects.length === 0) e.subjects = "Say whom it covers, or * for everyone";
  else if (wrong(f.subjects, (s) => s === "*" || /^(user|role|agent):.+/.test(s)).length)
    e.subjects = "Start each line with user:, role: or agent:, or use *";
  const tools = f.module === "cost" ? [] : splitList(f.tools);
  if (wrong(f.tables, (t) => t === "*" || TABLE_REF.test(t)).length) e.tables = "Write schema.table, schema.* or *";
  else if (splitList(f.tables).length === 0 && tools.length === 0) e.tables = f.module === "cost" ? "Name at least one table, or * for all" : "Name at least one table or tool";
  if (f.module !== "cost" && wrong(f.tools, (t) => t === "*" || /^[^/\s]+\/\S+$/.test(t)).length) e.tools = "Write server/tool, server/* or *";

  if (f.module === "cost") {
    for (const { key, bytes } of LIMITS) {
      const text = f.limits[key].trim();
      if (text && !(Number(text) * (bytes ? GB : 1) >= (bytes ? 1 : Number.MIN_VALUE) && Number.isFinite(Number(text)))) e[key] = "Enter a number above 0";
    }
    if (f.repeats.trim()) {
      if (!whole(f.repeats, 1, 100_000)) e.repeats = "Enter a whole number, 1 or more";
      if (!whole(f.repeatMinutes, 1, 60)) e.repeatMinutes = "Enter 1 to 60 minutes";
    }
    if (f.shared && !f.limits.daily_usd_budget.trim() && !f.limits.monthly_usd_budget.trim()) e.shared = "Set a budget per day or month to share";
    if (!f.repeats.trim() && LIMITS.every(({ key }) => !f.limits[key].trim())) e.rule = "Set at least one limit";
  } else if (f.module === "access") {
    if (f.effect === "mask" && f.tags.length === 0 && splitList(f.columns).length === 0) e.tags = "Choose a tag or name a column to mask";
    if (f.effect === "filter" && !f.rowFilter.trim()) e.rowFilter = "Say which rows may be seen";
  } else {
    if (f.tags.length === 0) e.tags = "Choose at least one tag";
    const unread = wrong(f.regions, (r) => /^(not:)?(country:[a-z]{2}|area:(eu|eea|adequate)|(?!not:|country:|area:)\S+)$/i.test(r));
    if (splitList(f.regions).length === 0) e.regions = "Name at least one region";
    else if (unread.length) e.regions = `Cannot be read: ${unread.join(", ")}. Write country: with two letters, or area: with eu, eea or adequate`;
  }
  return e;
}

function toRule(f: PolicyForm): PolicyRule {
  if (f.module === "cost")
    return {
      ...Object.fromEntries(
        LIMITS.filter((l) => f.limits[l.key].trim()).map((l) => {
          const n = Number(f.limits[l.key]);
          return [l.key, l.bytes ? Math.round(n * GB) : n];
        }),
      ),
      ...(f.shared ? { budget_shared: true } : {}),
      ...(f.repeats.trim() ? { max_repeats: Number(f.repeats), repeat_minutes: Number(f.repeatMinutes) } : {}),
      ...(f.blockUnsure ? { block_unsure: true } : {}),
    };
  if (f.module === "residency")
    return { tags: f.tags, allowed_regions: splitList(f.regions), effect: f.effect === "mask" ? "mask" : "deny", pause_running: f.pauseRunning };
  return {
    effect: f.effect,
    tags: f.tags,
    columns: splitList(f.columns),
    ...(f.effect === "mask" ? { mask_type: f.maskType } : {}),
    ...(f.effect === "filter" ? { row_filter: f.rowFilter.trim() } : {}),
  };
}

export function toInput(f: PolicyForm, mode: Policy["mode"]): PolicyInput {
  return {
    module: f.module,
    name: f.name.trim(),
    scope: {
      subjects: splitList(f.subjects),
      tables: splitList(f.tables),
      tools: f.module === "cost" ? [] : splitList(f.tools),
      engines: splitList(f.engines),
    },
    rule: toRule(f),
    mode,
  };
}
