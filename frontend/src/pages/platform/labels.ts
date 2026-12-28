import type { StatusKind } from "@/lib/status";
import type { MaskType, Mode, ModuleName, PolicyModule, Tag } from "./types";

export const MODULE_LABEL: Record<ModuleName, string> = {
  upkeep: "Upkeep",
  privacy: "Privacy",
  cost: "Cost",
  access: "AI access",
  residency: "Residency",
};

export const POLICY_MODULES: PolicyModule[] = ["cost", "access", "residency"];

export const MODE_LABEL: Record<Mode, string> = {
  off: "Off",
  watch: "Watching only",
  enforce: "Enforced",
};

export const TAGS: Tag[] = ["personal", "sensitive", "financial", "none"];

export const TAG_LABEL: Record<Tag, string> = {
  personal: "Personal",
  sensitive: "Sensitive",
  financial: "Financial",
  none: "Nothing to protect",
};

export const MASK_LABEL: Record<MaskType, string> = {
  NULL: "Empty value",
  REDACT: "Replaced with a fixed text",
  SHOW_LAST_4: "Last 4 characters only",
  SHOW_FIRST_4: "First 4 characters only",
  DATE_SHOW_YEAR: "Year only",
  HASH: "Hash",
};

const JOB_LABEL: Record<string, string> = {
  measure: "Measure",
  compact: "Merge small files",
  expire: "Remove old snapshots",
  remove_orphans: "Remove unused files",
  upgrade_v3: "Upgrade to Iceberg v3",
  waste: "Count files",
  history: "Add versions to the history",
  cold: "Move old files to cheaper storage",
  cold_preview: "Count old files",
  retention: "Delete old rows",
  retention_preview: "Count old rows",
  scan_personal: "Scan for personal data",
  cost_import: "Import query history",
  proof: "Compare with the source",
  erase: "Erase",
  verify_erase: "Check the erasure",
  erase_copy: "Erase from a copy",
  verify_copy: "Check the erasure in a copy",
  place_check: "Try the login of another system",
  place_look: "Look for a person in another system",
  place_erase: "Erase from another system",
  report: "Daily report",
};

export const jobLabel = (kind: string) => JOB_LABEL[kind] ?? sentence(kind);

export const JOB_STATUS: Record<string, { kind: StatusKind; label: string }> = {
  queued: { kind: "neutral", label: "Waiting" },
  running: { kind: "initial", label: "Running" },
  succeeded: { kind: "healthy", label: "Done" },
  failed: { kind: "failed", label: "Failed" },
  cancelled: { kind: "paused", label: "Cancelled" },
};

/** "module_change" -> "Module change" */
export function sentence(raw: string): string {
  const text = raw.replace(/[._]/g, " ").trim();
  return text.charAt(0).toUpperCase() + text.slice(1);
}

/** 'the source "shop"' -> 'Source "shop"'. The name itself stays as it is. */
export function placeName(label: string): string {
  const text = label.replace(/^the /, "");
  return text.charAt(0).toUpperCase() + text.slice(1);
}

export function formatUsd(v: number | null | undefined, fallback = "—"): string {
  if (v === null || v === undefined) return fallback;
  if (v > 0 && v < 0.01) return "< $0.01";
  return v.toLocaleString("en-US", { style: "currency", currency: "USD", maximumFractionDigits: v >= 1000 ? 0 : 2 });
}

export const count = (n: number, one: string, many = `${one}s`) => `${n.toLocaleString("en-US")} ${n === 1 ? one : many}`;

/** One entry per line or comma, without blanks and repeats. */
export const splitList = (text: string) => [...new Set(text.split(/[\n,]/).map((s) => s.trim()).filter(Boolean))];
