/** What a rule can watch: the metrics of control-plane/app/services/alerts/measure.py. */
export const METRICS = [
  { value: "replication_lag_seconds", label: "Lag (seconds)" },
  { value: "changes_waiting", label: "Changes waiting to be written" },
  { value: "throughput_events_per_sec", label: "Changes per second" },
  { value: "minutes_since_last_commit", label: "Minutes since the last write" },
  { value: "dlq_size", label: "Changes set aside" },
  { value: "failed_first_load_tables", label: "Tables whose first load failed" },
  { value: "breaking_schema_changes", label: "Breaking schema changes to review" },
  { value: "minutes_since_worker_reported", label: "Minutes since the worker last reported" },
  { value: "tables_behind", label: "Tables whose copy is behind" },
  { value: "tables_lost_rows", label: "Tables that lost many rows" },
  { value: "tables_emptier", label: "Tables with many more empty values" },
  { value: "tables_bad_values", label: "Columns with values that seem wrong" },
  { value: "tables_broken_links", label: "Links between tables that rows break" },
];

/** Alerts raised without a rule. The same names as in control-plane/app/services/alerts/severity.py. */
const ENGINE_ALERTS: Record<string, string> = {
  buffer_unavailable: "Buffer full or not reachable",
  capture_stopped: "Copying stopped",
  connection_not_served: "Nothing copies the changes",
  sink_stuck: "Changes cannot be written to the lake",
  connect_write_failed: "Changes cannot be written to the destination",
  sink_entries_lost: "Changes were lost",
  connect_entries_lost: "Changes were lost",
  sink_dead_letter: "Changes set aside",
  sink_reload_kept: "Deleted rows may still be in the copy",
  connect_rows_kept: "Deleted rows may still be in the copy",
  connect_not_emptied: "A table was not emptied",
  sink_misfit: "Values that do not fit their column",
  sink_replay: "Changes set aside were not sent again",
  sink_guard_lost: "Loaded rows may have replaced newer changes",
  sink_storage_settings: "Storage keys are missing",
  sink_one_step: "Tables did not change in one step",
  connect_source_warning: "Notice from the source",
  transform_without_effect: "Step without effect",
  replication_slot_holds_log: "A replication slot holds back log",
  replication_slot_not_dropped: "A replication slot was not dropped",
  erased_person_returned: "Erased person returned",
  erasure_deadline_near: "Erasure deadline near",
  erasure_overdue: "Erasure overdue",
  erasure_answer_failed: "Erasure answer not delivered",
  erase_again_failed: "Erasing again failed",
  evidence_copy_failed: "Evidence hash not copied",
  personal_data_found: "Personal data found",
  personal_data_not_scanned: "Tables not checked for personal data",
  access_log_lost: "The access log has a gap",
  tool_changed: "An AI tool changed its description",
  tool_answer_orders: "Answers of an AI tool give orders to the model",
  search_document_held: "Documents wait for a person",
  file_service_fails: "The service for pictures or speech does not answer",
  search_change_waits: "A new search index is not in use",
  residency_breach: "Data goes to a region that is not allowed",
  key_outside_region: "An encryption key is in a region that is not allowed",
  transfer_assessment_due: "Transfers of personal data need an assessment",
  residency_unchecked: "Connections not checked against the region rules",
  cost_query_stopped: "Queries over a cost limit were stopped",
  cost_query_not_stopped: "A query over a cost limit was not stopped",
  cost_guard_blind: "Running queries are not watched",
  cost_import_missed: "Query history not imported",
  cost_team_budget: "Budget of a team",
  cost_team_jump: "Spending of a team jumped",
  cost_rule_budget: "Budget of a cost rule",
  cost_bill: "Cloud bill not read",
  cost_shortcuts: "Reuse or move of queries stopped",
  usage_not_counted: "Usage of this product not counted",
  usage_report_missing: "Usage report not made",
};

export const CHANNEL_LABEL: Record<string, string> = {
  slack: "Slack",
  teams: "Microsoft Teams",
  pagerduty: "PagerDuty",
  email: "Email",
  webhook: "Webhook",
};

export function metricLabel(value: unknown): string {
  return METRICS.find((m) => m.value === value)?.label ?? humanize(String(value ?? ""));
}

export const OPERATORS = [
  { value: "gt", symbol: ">", label: "> Greater than" },
  { value: "gte", symbol: ">=", label: ">= Greater or equal" },
  { value: "lt", symbol: "<", label: "< Less than" },
  { value: "lte", symbol: "<=", label: "<= Less or equal" },
  { value: "eq", symbol: "=", label: "= Equals" },
  { value: "ne", symbol: "≠", label: "≠ Not equal" },
];

export const SEVERITIES = ["info", "warning", "error", "critical"] as const;

/** "Critical" for "critical". */
export const severityLabel = (severity?: string | null): string => humanize(severity?.toLowerCase()) || "Unknown";

/** Visible keyboard focus for cards and chips that wrap a (possibly sr-only) radio or checkbox. */
export const CARD_FOCUS = "has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-ring";

export function humanize(value?: string | null): string {
  if (!value) return "";
  const s = value.replace(/_/g, " ");
  return s[0].toUpperCase() + s.slice(1);
}

export function alertTypeLabel(value?: string | null): string {
  return ENGINE_ALERTS[value ?? ""] ?? metricLabel(value);
}

/** "Replication lag (seconds) > 30 for 5 min" from a rule's condition_definition. */
export function conditionText(rule: {
  condition_definition?: Record<string, unknown> | null;
  evaluation_window_minutes?: number | null;
}): string | null {
  const c = rule.condition_definition;
  if (!c?.metric) return null;
  const held = rule.evaluation_window_minutes ? ` for ${rule.evaluation_window_minutes} min` : "";
  const operator = OPERATORS.find((o) => o.value === c.operator)?.symbol ?? "";
  return `${metricLabel(c.metric)} ${operator} ${c.value ?? ""}${held}`;
}
