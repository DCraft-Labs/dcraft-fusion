import { MASK_LABEL, TAG_LABEL, formatUsd } from "../labels";
import type { Policy, PolicyRule, PolicyScope, Tag } from "../types";

/** The policy service counts 1 GB as 1000³ bytes. */
export const GB = 1_000_000_000;

export function formatGb(bytes: number): string {
  if (bytes >= 1000 * GB) return `${+(bytes / GB / 1000).toFixed(2)} TB`;
  if (bytes < GB / 100) return `${+(bytes / 1_000_000).toFixed(2)} MB`;
  return `${+(bytes / GB).toFixed(2)} GB`;
}

const list = (items: string[], join = "and") =>
  items.length < 2 ? (items[0] ?? "") : `${items.slice(0, -1).join(", ")} ${join} ${items[items.length - 1]}`;

const tagNames = (tags: Tag[] = []) => tags.map((t) => TAG_LABEL[t].toLowerCase());

/** A column nobody checked is limited like a tagged one, but never granted like one. */
function columnsOf(rule: PolicyRule): string {
  const unchecked = rule.effect === "allow" ? "" : " or not checked yet";
  const parts = [
    rule.tags?.length && `columns tagged ${list(tagNames(rule.tags), "or")}${unchecked}`,
    rule.columns?.length && `the columns ${list(rule.columns)}`,
  ].filter(Boolean) as string[];
  return parts.join(", and ");
}

const budget = (r: PolicyRule, usd: number, period: string) =>
  r.budget_shared
    ? `Blocks everyone it covers once they have used ${formatUsd(usd)} together in ${period}.`
    : `Blocks a person's or agent's queries once they have used ${formatUsd(usd)} in ${period}. An agent also uses up the budget of its owner.`;

const AREAS: Record<string, string> = {
  eu: "the European Union",
  eea: "the European Economic Area",
  adequate: "countries with an EU adequacy decision",
};

export function regionText(region: string): string {
  if (region.startsWith("area:")) return AREAS[region.slice(5)] ?? region;
  if (region.startsWith("country:")) return countryName(region.slice(8));
  return region;
}

function countryName(code: string): string {
  try {
    return new Intl.DisplayNames("en", { type: "region" }).of(code.toUpperCase()) ?? code;
  } catch {
    return code;
  }
}

/** What the rule does, one sentence each. */
export function ruleSentences({ module, rule }: Pick<Policy, "module" | "rule">): string[] {
  if (module === "cost") {
    const r = rule;
    // Counting repeats needs no size.
    const bySize = r.max_bytes_per_query || r.max_usd_per_query || r.daily_usd_budget || r.monthly_usd_budget || r.require_filter_over_bytes || r.block_select_star_over_bytes;
    return [
      r.max_bytes_per_query && `Blocks a query that reads more than ${formatGb(r.max_bytes_per_query)}.`,
      r.max_usd_per_query && `Blocks a query that costs more than ${formatUsd(r.max_usd_per_query)}.`,
      r.daily_usd_budget && budget(r, r.daily_usd_budget, "a day"),
      r.monthly_usd_budget && budget(r, r.monthly_usd_budget, "a month"),
      r.max_repeats && r.repeat_minutes && `Blocks a query that one caller has run ${r.max_repeats} times within ${r.repeat_minutes} minutes, even with other values.`,
      r.require_filter_over_bytes && `Blocks reading more than ${formatGb(r.require_filter_over_bytes)} of a table without a filter.`,
      r.block_select_star_over_bytes && `Blocks SELECT * that reads more than ${formatGb(r.block_select_star_over_bytes)} of a table.`,
      bySize && (r.block_unsure ? "A query whose size is not sure is judged by the most it could read." : "These limits let a query through when its size is not sure."),
    ].filter(Boolean) as string[];
  }
  if (module === "residency") {
    const regions = rule.allowed_regions ?? [];
    const out = regions.filter((r) => r.startsWith("not:")).map((r) => regionText(r.slice(4)));
    const inside = regions.filter((r) => !r.startsWith("not:")).map(regionText);
    const places = `${list(inside, "or") || "the allowed places"}`;
    const what = `columns tagged ${list(tagNames(rule.tags?.length ? rule.tags : ["personal"]), "or")} or not checked yet`;
    return [
      rule.effect === "mask"
        ? `Masks ${what} for readers outside ${places}, and blocks engines that run outside it.`
        : inside.length === 0
          ? `Blocks queries and copies that send ${what} to ${list(out, "or")}.`
          : `Blocks queries and copies that send ${what} outside ${places}.`,
      inside.length > 0 && out.length > 0 && `Never allowed: ${list(out)}.`,
      rule.pause_running && "While it is enforced, running connections that break it are paused.",
      "A place whose region is not known counts as outside.",
    ].filter(Boolean) as string[];
  }
  const columns = columnsOf(rule);
  switch (rule.effect) {
    case "allow":
      return [
        `Agents it names may use ${columns ? `only ${columns} of what it covers` : "only what it covers"}, together with their other allow rules. Everything else is blocked for them.`,
        "For people it changes nothing.",
      ];
    case "mask":
      return [`Masks ${columns}. Shown instead: ${MASK_LABEL[rule.mask_type ?? "REDACT"].toLowerCase()}.`];
    case "filter":
      return [`Shows only rows where ${rule.row_filter}${columns ? `, for queries that use ${columns}` : ""}.`];
    default:
      return [columns ? `Blocks queries that use ${columns}.` : "Blocks everything it covers."];
  }
}

const all = (items: string[] | undefined) => !!items?.includes("*");

export function tablesText(scope: PolicyScope): string {
  if (all(scope.tables)) return "Every table";
  return scope.tables.length ? list(scope.tables) : "No table";
}
export const toolsText = (scope: PolicyScope) => (all(scope.tools) ? "Every tool" : scope.tools.length ? list(scope.tools) : "No tool");
export const enginesText = (scope: PolicyScope) => (scope.engines.length === 0 || all(scope.engines) ? "Every engine" : list(scope.engines));

/** What starts to happen for real, for the question before it does. */
export function enforceEffect(policy: Pick<Policy, "module" | "rule">): string[] {
  const out = ruleSentences(policy);
  if (policy.module !== "cost")
    out.push("A person or agent that is not known here is blocked at the gateways as soon as any AI access or residency rule is enforced.");
  return out;
}
