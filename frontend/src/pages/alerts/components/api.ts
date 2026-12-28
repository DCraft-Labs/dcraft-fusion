/** Response shapes (control-plane/app/schemas/alerting.py) and shared queries for the alert pages. */
import { useQuery } from "@tanstack/react-query";
import { api, extractList } from "@/lib/api";

export interface Alert {
  alert_id: string;
  alert_type: string;
  severity: string;
  title: string;
  message: string;
  connection_id: string | null;
  alert_context: Record<string, unknown> | null;
  status: "active" | "acknowledged" | "resolved";
  triggered_at: string;
  acknowledged_at: string | null;
  resolved_at: string | null;
  resolution_notes: string | null;
  /** The alert that explains this one. It is not sent by itself. */
  cause_alert_id: string | null;
  /** How many open alerts this one explains. */
  explains: number;
}

export interface RelatedAlert {
  alert_id: string;
  title: string;
  severity: string;
  status: Alert["status"];
  connection_id: string | null;
  triggered_at: string;
}

export interface TimelineEntry {
  at: string;
  kind: "raised" | "joined" | "sent" | "not_sent" | "escalated" | "confirmed" | "resolved" | "note";
  text: string;
  detail: string | null;
  alert_id: string | null;
}

export interface Incident {
  cause: RelatedAlert | null;
  effects: RelatedAlert[];
  timeline: TimelineEntry[];
}

export interface Escalation {
  escalation_id: string;
  escalation_name: string;
  min_severity: string;
  after_minutes: number;
  repeat_minutes: number | null;
  channel_ids: string[];
  is_active: boolean;
}

export interface SeverityRule {
  levels: { level: string; meaning: string }[];
  kinds: { alert_type: string; label: string; level: string | null; why: string }[];
}

export interface Channel {
  channel_id: string;
  channel_name: string;
  channel_type: string;
  description: string | null;
  /** Where messages go, without the secret part of a webhook address. */
  config: { recipients?: string[]; host?: string | null; method?: string; region?: string };
  is_active: boolean;
  rate_limit_per_hour: number | null;
  rate_limit_per_day: number | null;
  last_test_at: string | null;
  last_test_status: string | null;
  last_test_error: string | null;
  created_at: string;
}

export interface Rule {
  rule_id: string;
  rule_name: string;
  description: string | null;
  alert_type: string;
  severity: string;
  scope_type: string;
  connection_id: string | null;
  source_id: string | null;
  destination_id: string | null;
  condition_type: string;
  condition_definition: Record<string, unknown>;
  evaluation_window_minutes: number;
  /** Why the server cannot check this rule, for example a measurement that no longer exists. */
  condition_problem: string | null;
  cooldown_minutes: number;
  last_evaluated_at: string | null;
  auto_resolve: boolean;
  auto_resolve_after_minutes: number | null;
  is_active: boolean;
  notification_channel_ids: string[];
  all_channels: boolean;
  /** Set for a rule that came with the product. */
  default_key: string | null;
}

export interface Evaluation {
  evaluation_id: string;
  evaluated_at: string;
  triggered: boolean;
  condition_met: boolean;
  evaluated_value: number | null;
  threshold_value: number | null;
  evaluation_error: string | null;
}

export interface Delivery {
  log_id: string;
  alert_id: string;
  alert_title: string | null;
  channel_id: string | null;
  channel_name: string | null;
  channel_type: string;
  status: "waiting" | "sent" | "failed" | "skipped";
  purpose: "raised" | "escalated" | "confirmed" | "resolved";
  retry_count: number;
  last_attempt_at: string | null;
  next_attempt_at: string | null;
  error_message: string | null;
}

export interface RuleTest {
  condition_met: boolean;
  connections: { connection_id: string; connection_name: string; value: number | null; condition_met: boolean | null }[];
}

export interface Suppression {
  suppression_id: string;
  suppression_name: string;
  description: string | null;
  scope_type: string;
  rule_ids: string[] | null;
  connection_ids: string[] | null;
  start_time: string;
  end_time: string;
  is_recurring: boolean;
  recurrence_pattern: { days?: string[]; start_time?: string; end_time?: string } | null;
  is_active: boolean;
}

const PAGE_SIZE = 100;
const MAX_PAGES = 20;

/** Every row of a paginated list endpoint (capped at 2,000). Errors are thrown, never swallowed. */
export async function fetchAllPages<T>(url: string, key: string, params: Record<string, unknown> = {}): Promise<T[]> {
  const rows: T[] = [];
  for (let page = 1; page <= MAX_PAGES; page++) {
    const { data } = await api.get(url, { params: { ...params, page, page_size: PAGE_SIZE } });
    const batch = extractList<T>(data, key);
    rows.push(...batch);
    if (batch.length < PAGE_SIZE || rows.length >= (data?.total ?? 0)) break;
  }
  return rows;
}

export function useRules() {
  return useQuery({ queryKey: ["alerts", "rules"], queryFn: () => fetchAllPages<Rule>("/alerts/rules", "rules") });
}

export function useChannels() {
  return useQuery({ queryKey: ["alerts", "channels"], queryFn: () => fetchAllPages<Channel>("/alerts/channels", "channels") });
}

export function useEscalations() {
  return useQuery({
    queryKey: ["alerts", "escalations"],
    queryFn: () => api.get<{ escalations: Escalation[] }>("/alerts/escalations").then((r) => r.data.escalations),
  });
}

export function useSeverityRule() {
  return useQuery({
    queryKey: ["alerts", "severities"],
    queryFn: () => api.get<SeverityRule>("/alerts/severities").then((r) => r.data),
    staleTime: Infinity,
  });
}

/** False when this server has no mail server, so an email channel could not send anything. */
export function useEmailReady() {
  return useQuery({
    queryKey: ["alerts", "email-ready"],
    queryFn: () =>
      api.get<{ email_ready: boolean }>("/alerts/channels", { params: { page_size: 1 } }).then((r) => r.data.email_ready),
  }).data;
}

/** The latest messages of an alert or a channel. */
export function useDeliveries(of: "channels" | "alert", id: string | undefined) {
  const path = of === "alert" ? `/alerts/${id}/deliveries` : `/alerts/channels/${id}/deliveries`;
  return useQuery({
    queryKey: ["alerts", "deliveries", of, id],
    queryFn: () => api.get<{ deliveries: Delivery[] }>(path).then((r) => r.data.deliveries),
    enabled: !!id,
    refetchInterval: (query) => (query.state.data ? 15_000 : false),
  });
}

const LOOKUPS = {
  connection: { url: "/connections", key: "connections", id: "connection_id", name: "connection_name" },
  source: { url: "/sources", key: "sources", id: "source_id", name: "source_name" },
  destination: { url: "/destinations", key: "destinations", id: "destination_id", name: "destination_name" },
} as const;

export type LookupKind = keyof typeof LOOKUPS;

/** id/name pairs for scope pickers and for showing names instead of ids. */
export function useLookup(kind: LookupKind, enabled = true) {
  const cfg = LOOKUPS[kind];
  const query = useQuery({
    queryKey: ["alert-lookup", cfg.key],
    queryFn: async () => {
      const rows = await fetchAllPages<Record<string, string>>(cfg.url, cfg.key);
      return rows.map((r) => ({ id: r[cfg.id], name: r[cfg.name] ?? r[cfg.id] }));
    },
    enabled,
  });
  const nameOf = (id: string) => query.data?.find((o) => o.id === id)?.name ?? id;
  return { ...query, options: query.data ?? [], nameOf };
}

/** 404 (or 422 for a malformed id) means the record is missing; anything else is a failed request. */
export function isNotFound(error: unknown): boolean {
  const status = (error as { response?: { status?: number } } | null)?.response?.status;
  return status === 404 || status === 422;
}
