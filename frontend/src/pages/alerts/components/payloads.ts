/**
 * Form state -> request body for the alerting create endpoints
 * (control-plane/app/schemas/alerting.py).
 *
 * Keep this file free of imports: control-plane/tests/test_alerting_payloads.py
 * transpiles it and validates its output against the Pydantic create schemas.
 */

export type FormErrors = Record<string, string>;

const isWebUrl = (value: string) => /^https:\/\/\S+$/i.test(value.trim());

/** Whole number >= 1 (and <= max), or null when the text is anything else. */
function positiveInt(value: string, max = Number.MAX_SAFE_INTEGER): number | null {
  const n = Number(value.trim());
  return value.trim() !== "" && Number.isInteger(n) && n >= 1 && n <= max ? n : null;
}

const splitList = (value: string) =>
  value
    .split(",")
    .map((v) => v.trim())
    .filter(Boolean);

/* ---------------------------------------------------------- channels */

export interface ChannelForm {
  name: string;
  type: string;
  webhook_url: string;
  webhook_method: string;
  integration_key: string;
  region: string;
  email_recipients: string;
  rate_limit_per_hour: string;
  rate_limit_per_day: string;
}

export const EMPTY_CHANNEL_FORM: ChannelForm = {
  name: "",
  type: "slack",
  webhook_url: "",
  webhook_method: "POST",
  integration_key: "",
  region: "us",
  email_recipients: "",
  rate_limit_per_hour: "",
  rate_limit_per_day: "",
};

export function validateChannel(form: ChannelForm): FormErrors {
  const errors: FormErrors = {};
  if (!form.name.trim()) errors.name = "Enter a name for this channel.";
  if (["slack", "teams", "webhook"].includes(form.type) && !isWebUrl(form.webhook_url)) {
    errors.webhook_url = "Enter a webhook URL starting with https://.";
  }
  if (form.type === "pagerduty" && !/^[a-zA-Z0-9]{32}$/.test(form.integration_key.trim())) {
    errors.integration_key = "Enter the integration key: 32 letters and digits.";
  }
  if (form.type === "email") {
    const list = splitList(form.email_recipients);
    if (list.length === 0 || list.some((e) => !/^[^\s@]+@[^\s@]+$/.test(e))) {
      errors.email_recipients = "Enter at least one valid email address.";
    }
  }
  for (const key of ["rate_limit_per_hour", "rate_limit_per_day"] as const) {
    if (form[key].trim() && positiveInt(form[key]) === null) errors[key] = "Enter a whole number of 1 or more.";
  }
  return errors;
}

function channelConfig(form: ChannelForm): Record<string, unknown> {
  const url = form.webhook_url.trim();
  switch (form.type) {
    case "email":
      return { recipients: splitList(form.email_recipients) };
    case "pagerduty":
      return { integration_key: form.integration_key.trim(), region: form.region };
    case "webhook":
      return { url, method: form.webhook_method };
    default:
      return { webhook_url: url };
  }
}

export function buildChannelPayload(form: ChannelForm) {
  return {
    channel_name: form.name.trim(),
    channel_type: form.type,
    config: channelConfig(form),
    rate_limit_per_hour: positiveInt(form.rate_limit_per_hour) ?? undefined,
    rate_limit_per_day: positiveInt(form.rate_limit_per_day) ?? undefined,
  };
}

/* ------------------------------------------------------------- rules */

export interface RuleForm {
  name: string;
  severity: string;
  scope_type: string;
  scope_id: string;
  metric: string;
  operator: string;
  threshold: string;
  window_minutes: string;
  /** Tell every channel, also those added later. */
  all_channels: boolean;
  channels: string[];
  /** Resolve the alert when the condition has been clear for `auto_resolve_minutes`. */
  auto_resolve: boolean;
  auto_resolve_minutes: string;
}

export const EMPTY_RULE_FORM: RuleForm = {
  name: "",
  severity: "warning",
  scope_type: "global",
  scope_id: "",
  metric: "replication_lag_seconds",
  operator: "gt",
  threshold: "",
  window_minutes: "5",
  all_channels: true,
  channels: [],
  auto_resolve: true,
  auto_resolve_minutes: "",
};

export function validateRule(form: RuleForm): FormErrors {
  const errors: FormErrors = {};
  if (!form.name.trim()) errors.name = "Enter a name for this rule.";
  if (form.threshold.trim() === "" || !Number.isFinite(Number(form.threshold))) errors.threshold = "Enter a numeric threshold.";
  if (form.window_minutes.trim() && positiveInt(form.window_minutes, 1440) === null) {
    errors.window_minutes = "Enter whole minutes from 1 to 1440, or leave it empty.";
  }
  if (form.scope_type !== "global" && !form.scope_id) errors.scope_id = `Pick a ${form.scope_type} for this scope.`;
  if (!form.all_channels && form.channels.length === 0) errors.channels = "Pick at least one notification channel.";
  if (form.auto_resolve && form.auto_resolve_minutes.trim() && positiveInt(form.auto_resolve_minutes, 10080) === null) {
    errors.auto_resolve_minutes = "Enter whole minutes from 1 to 10080, or leave it empty.";
  }
  return errors;
}

/** The scope and condition alone, for "Check now". */
export function buildRuleTestPayload(form: RuleForm) {
  return {
    scope_type: form.scope_type,
    connection_id: form.scope_type === "connection" ? form.scope_id : undefined,
    source_id: form.scope_type === "source" ? form.scope_id : undefined,
    destination_id: form.scope_type === "destination" ? form.scope_id : undefined,
    condition_definition: { metric: form.metric, operator: form.operator, value: Number(form.threshold) },
  };
}

export function buildRulePayload(form: RuleForm) {
  return {
    rule_name: form.name.trim(),
    severity: form.severity,
    ...buildRuleTestPayload(form),
    // Omitted when empty so the server applies its default.
    evaluation_window_minutes: positiveInt(form.window_minutes, 1440) ?? undefined,
    auto_resolve: form.auto_resolve,
    auto_resolve_after_minutes: (form.auto_resolve && positiveInt(form.auto_resolve_minutes, 10080)) || undefined,
    all_channels: form.all_channels,
    notification_channel_ids: form.all_channels ? [] : form.channels,
  };
}

/* ------------------------------------------------------- escalation */

export interface EscalationForm {
  name: string;
  min_severity: string;
  after_minutes: string;
  /** Empty: told once. */
  repeat_minutes: string;
  channels: string[];
  is_active: boolean;
}

export const EMPTY_ESCALATION_FORM: EscalationForm = {
  name: "",
  min_severity: "critical",
  after_minutes: "15",
  repeat_minutes: "",
  channels: [],
  is_active: true,
};

export function validateEscalation(form: EscalationForm): FormErrors {
  const errors: FormErrors = {};
  if (!form.name.trim()) errors.name = "Enter a name for this step.";
  if (positiveInt(form.after_minutes, 10080) === null) errors.after_minutes = "Enter whole minutes from 1 to 10080.";
  const repeat = positiveInt(form.repeat_minutes, 10080);
  if (form.repeat_minutes.trim() && (repeat === null || repeat < 5)) {
    errors.repeat_minutes = "Enter whole minutes from 5 to 10080, or leave it empty.";
  }
  if (form.channels.length === 0) errors.channels = "Pick at least one channel.";
  return errors;
}

export function buildEscalationPayload(form: EscalationForm) {
  return {
    escalation_name: form.name.trim(),
    min_severity: form.min_severity,
    after_minutes: positiveInt(form.after_minutes, 10080),
    repeat_minutes: positiveInt(form.repeat_minutes, 10080),
    channel_ids: form.channels,
    is_active: form.is_active,
  };
}

/* ------------------------------------------------------ suppressions */

export interface SuppressionForm {
  name: string;
  scope_type: string;
  scope_id: string;
  /** datetime-local values, in the browser's timezone. */
  start_at: string;
  end_at: string;
  recurring: boolean;
  days: string[];
  daily_start: string;
  daily_end: string;
  reason: string;
}

/** `datetime-local` value for a Date, in local time. */
export function toLocalInput(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

export function emptySuppressionForm(now: Date = new Date()): SuppressionForm {
  return {
    name: "",
    scope_type: "all",
    scope_id: "",
    start_at: toLocalInput(now),
    end_at: toLocalInput(new Date(now.getTime() + 3_600_000)),
    recurring: false,
    days: [],
    daily_start: "",
    daily_end: "",
    reason: "",
  };
}

export function validateSuppression(form: SuppressionForm, now: Date = new Date()): FormErrors {
  const errors: FormErrors = {};
  if (!form.name.trim()) errors.name = "Enter a name for this suppression.";
  if (form.scope_type !== "all" && !form.scope_id) errors.scope_id = `Pick a ${form.scope_type}.`;
  if (!form.start_at) errors.start_at = "Enter a start time.";
  if (!form.end_at) errors.end_at = "Enter an end time.";
  else if (form.start_at && new Date(form.end_at) <= new Date(form.start_at)) errors.end_at = "End must be after start.";
  else if (new Date(form.end_at) <= now) errors.end_at = "End must be in the future.";
  if (form.recurring) {
    if (form.days.length === 0) errors.days = "Pick at least one day.";
    if (!form.daily_start || !form.daily_end) errors.daily = "Enter the daily start and end time.";
    else if (form.daily_start === form.daily_end) errors.daily = "Daily start and end must differ.";
  }
  return errors;
}

export function buildSuppressionPayload(form: SuppressionForm) {
  return {
    suppression_name: form.name.trim(),
    description: form.reason.trim() || undefined,
    scope_type: form.scope_type,
    rule_ids: form.scope_type === "rule" ? [form.scope_id] : undefined,
    connection_ids: form.scope_type === "connection" ? [form.scope_id] : undefined,
    start_time: new Date(form.start_at).toISOString(),
    end_time: new Date(form.end_at).toISOString(),
    is_recurring: form.recurring,
    recurrence_pattern: form.recurring
      ? {
          days: form.days,
          start_time: form.daily_start,
          end_time: form.daily_end,
          timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        }
      : undefined,
  };
}

/** "Suppress connection" on an alert: a one-time suppression starting now. */
export function buildAlertSuppressionPayload(title: string, connectionId: string, hours: number, now: Date = new Date()) {
  return {
    suppression_name: `Suppressed from alert: ${title}`.slice(0, 255),
    scope_type: "connection",
    connection_ids: [connectionId],
    start_time: now.toISOString(),
    end_time: new Date(now.getTime() + hours * 3_600_000).toISOString(),
    is_recurring: false,
  };
}
