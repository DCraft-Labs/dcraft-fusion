/** Shapes of the shared platform routes (control-plane/app/schemas/platform.py). */

export type ModuleName = "upkeep" | "privacy" | "cost" | "access" | "residency";
export type PolicyModule = "cost" | "access" | "residency";
export type Mode = "off" | "watch" | "enforce";
export type Tag = "personal" | "sensitive" | "financial" | "none";
export type MaskType = "NULL" | "REDACT" | "SHOW_LAST_4" | "SHOW_FIRST_4" | "DATE_SHOW_YEAR" | "HASH";

export interface ModuleSetting {
  module: ModuleName;
  enabled: boolean;
  options: Record<string, unknown>;
}

export interface PolicyScope {
  subjects: string[];
  tables: string[];
  tools: string[];
  engines: string[];
}

export interface PolicyRule {
  max_bytes_per_query?: number;
  max_usd_per_query?: number;
  daily_usd_budget?: number;
  require_filter_over_bytes?: number;
  block_select_star_over_bytes?: number;
  monthly_usd_budget?: number;
  budget_shared?: boolean;
  max_repeats?: number;
  repeat_minutes?: number;
  block_unsure?: boolean;
  effect?: "allow" | "mask" | "filter" | "deny";
  tags?: Tag[];
  columns?: string[];
  mask_type?: MaskType;
  row_filter?: string;
  allowed_regions?: string[];
  pause_running?: boolean;
}

export interface PolicyInput {
  module: PolicyModule;
  name: string;
  scope: PolicyScope;
  rule: PolicyRule;
  mode: Mode;
}

export interface Policy extends PolicyInput {
  policy_id: string;
  version: number;
  updated_at: string;
}

export interface ColumnTag {
  column_tag_id: string;
  table_ref: string;
  column_name: string;
  tag: Tag;
  kind: string | null;
  set_by: string;
  confidence: number | null;
  confirmed: boolean;
}

export interface UpkeepSettings {
  enabled: boolean;
  target_file_mb: number;
  keep_snapshots: number;
  keep_days: number;
  interval_minutes: number;
  max_snapshots?: number;
  sort_by?: string[];
}

export interface TableRule {
  table_rule_id: string;
  table_ref: string;
  connection_id: string | null;
  destination_id: string | null;
  person_key: string | null;
  region: string | null;
  retention_days: number | null;
  upkeep: UpkeepSettings;
}

export interface Agent {
  agent_id: string;
  name: string;
  external_subject: string;
  owner_user_id: string;
  purpose: string | null;
  status: "active" | "disabled";
}

export interface Job {
  job_id: string;
  module: ModuleName;
  kind: string;
  table_ref: string | null;
  destination_id: string | null;
  status: string;
  attempts: number;
  max_attempts: number;
  created_at: string;
  finished_at: string | null;
  result: Record<string, unknown>;
  error: string | null;
}

export interface LakeTable {
  table_ref: string;
  connection_id: string | null;
  destination_id: string | null;
  region: string | null;
  /** Lower case. Null while the table was never measured. */
  columns: string[] | null;
  measured_at: string | null;
}

export interface Finding {
  finding_id: string;
  kind: string;
  severity: "low" | "medium" | "high";
  subject: string;
  title: string;
  detail: Record<string, unknown>;
  status: "open" | "resolved";
  created_at: string;
}

export interface Decision {
  minute: string;
  policy_id: string | null;
  policy_name: string | null;
  subject: string;
  decision: "allow" | "mask" | "filter" | "deny";
  mode: Mode;
  count: number;
  estimated_usd: number;
  /** AI access only, and only for what was blocked. */
  target?: string | null;
}
