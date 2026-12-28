/**
 * Shared status vocabulary for pipelines. Kept separate from the StatusBadge
 * component so the component file only exports a component (react-refresh).
 */
import { formatDuration, formatNumber } from "./utils";

export type StatusKind =
  | "healthy"
  | "lagging"
  | "degraded"
  | "failed"
  | "paused"
  | "initial"
  | "draft"
  | "neutral";

/** Map a raw backend status string to a StatusKind. */
export function statusKind(raw?: string | null): StatusKind {
  switch ((raw ?? "").toLowerCase()) {
    case "active":
    case "running":
    case "healthy":
    case "success":
    case "succeeded":
    case "completed":
    case "ok":
      return "healthy";
    case "lagging":
    case "behind":
      return "lagging";
    case "degraded":
    case "retrying":
    case "warning":
      return "degraded";
    case "error":
    case "failed":
    case "failure":
    case "unhealthy":
      return "failed";
    case "paused":
    case "inactive":
    case "stopped":
      return "paused";
    case "initial_load":
    case "snapshot":
    case "assigning":
    case "starting":
    case "pending":
      return "initial";
    case "draft":
      return "draft";
    default:
      return "neutral";
  }
}

/** Human label for a StatusKind. */
export const STATUS_LABEL: Record<StatusKind, string> = {
  healthy: "Healthy",
  lagging: "Lagging",
  degraded: "Degraded",
  failed: "Failed",
  paused: "Paused",
  initial: "Initial load",
  draft: "Draft",
  neutral: "Unknown",
};

/** CSS variable stem for a StatusKind: `var(--status-${statusToken(kind)})`. */
export function statusToken(kind: StatusKind): string {
  switch (kind) {
    case "draft":
    case "neutral":
      return "paused";
    default:
      return kind;
  }
}

/** An active pipeline more than this many seconds behind is "Lagging", not "Healthy". */
export const LAG_THRESHOLD_SECONDS = 60;

export interface LagSignals {
  /** null when the server can't tell. */
  lag_seconds?: number | null;
  lag_events?: number | null;
  events_per_hour?: number | null;
  initial_load_failed?: boolean;
}

/** "< 1 s", "4m 10s", "1,200 events behind" (seconds unknown) or the fallback. */
export function formatLag(lag: LagSignals | null | undefined, fallback = "Unknown"): string {
  const s = lag?.lag_seconds;
  if (typeof s === "number") return s < 1 ? "< 1 s" : formatDuration(s);
  const n = lag?.lag_events;
  if (typeof n === "number") return n > 0 ? `${formatNumber(n)} event${n === 1 ? "" : "s"} behind` : "< 1 s";
  return fallback;
}

/** Behind the threshold, or a backlog whose age is unknown. */
export function isLagging(lag: LagSignals): boolean {
  if (typeof lag.lag_seconds === "number") return lag.lag_seconds > LAG_THRESHOLD_SECONDS;
  return (lag.lag_events ?? 0) > 0;
}

/**
 * Badge for a connection, from its lifecycle status AND what is actually
 * happening. An active connection is only "Healthy" once its live stats say so.
 * Pass `stats: undefined` while loading.
 */
export function connectionHealth(
  status: string | null | undefined,
  { stats, statsFailed, initialLoadFailed, captureStopped }: {
    stats?: LagSignals | null;
    statsFailed?: boolean;
    initialLoadFailed?: boolean;
    captureStopped?: boolean;
  },
): { kind: StatusKind; label: string } {
  // A connection that copies once and is done: nothing flows, and nothing is wrong.
  if ((status ?? "").toLowerCase() === "completed") return { kind: "neutral", label: "Completed" };
  const base = statusKind(status);
  if (base !== "healthy") {
    const label = (status ?? "").toLowerCase() === "inactive" ? "Inactive" : STATUS_LABEL[base];
    return { kind: base, label };
  }
  if (captureStopped) return { kind: "failed", label: "Copying stopped" };
  if (initialLoadFailed || stats?.initial_load_failed) return { kind: "failed", label: "Initial load failed" };
  if (statsFailed) return { kind: "neutral", label: "Lag unknown" };
  if (!stats) return { kind: "neutral", label: "Checking" };
  if (isLagging(stats)) return { kind: "lagging", label: STATUS_LABEL.lagging };
  // The server sends null for all three when it could not read the stream.
  if (stats.events_per_hour === null && stats.lag_seconds == null && stats.lag_events == null) {
    return { kind: "neutral", label: "Lag unknown" };
  }
  return { kind: "healthy", label: STATUS_LABEL.healthy };
}

/** "auto_approved" -> "Auto approved". For backend status strings shown to people. */
export function humanizeStatus(raw?: string | null): string {
  const s = (raw ?? "").replace(/[_-]+/g, " ").trim();
  return s ? s.charAt(0).toUpperCase() + s.slice(1) : "Unknown";
}

/** True for states where data is actively flowing. */
export function isFlowing(kind: StatusKind): boolean {
  return kind === "healthy" || kind === "lagging" || kind === "initial";
}

/** Change-event operation. */
export type OpKind = "insert" | "update" | "delete" | "snapshot" | "unknown";

/** Map Debezium-style op codes / names (c, u, d, r, insert, UPDATE, ...) to an OpKind. */
export function opKind(raw?: string | null): OpKind {
  switch ((raw ?? "").toLowerCase()) {
    case "c":
    case "i":
    case "create":
    case "insert":
      return "insert";
    case "u":
    case "update":
    case "upsert":
      return "update";
    case "d":
    case "delete":
      return "delete";
    case "r":
    case "read":
    case "snapshot":
      return "snapshot";
    default:
      return "unknown";
  }
}
