import type { StatusKind } from "@/lib/status";
import { isStale, type SystemHealth, type WorkerHeartbeat } from "./live";

export interface HealthRow {
  id: string;
  name: string;
  detail: string;
  kind: StatusKind;
  label: string;
  href?: string;
}

function unavailableRow(id: string, name: string, href?: string): HealthRow {
  return { id, name, detail: "Could not load", kind: "neutral", label: "Unavailable", href };
}

function serviceRow(id: string, name: string, detail: string, raw: string | undefined, failed: boolean): HealthRow {
  if (failed) return unavailableRow(id, name);
  if (raw === "healthy") return { id, name, detail, kind: "healthy", label: "Healthy" };
  if (raw === "unhealthy") return { id, name, detail, kind: "failed", label: "Unreachable" };
  return { id, name, detail, kind: "neutral", label: "Checking" };
}

/** Rows for the platform health list: only components the control plane actually checks. */
export function buildPlatformRows(
  health: SystemHealth | undefined,
  workers: WorkerHeartbeat[] | undefined,
  /** null: the DLQ request failed. undefined: not shown / still loading. */
  dlqPending?: number | null,
  failed: { health?: boolean; workers?: boolean } = {},
): HealthRow[] {
  const rows: HealthRow[] = [
    serviceRow("database", "Metadata database", "PostgreSQL", health?.services.database, !!failed.health),
    serviceRow("redis", "Redis", "Change queues and writer numbers", health?.services.redis, !!failed.health),
  ];

  if (failed.workers) {
    rows.push(unavailableRow("workers", "Capture workers", "/monitoring/workers"));
  } else if (workers) {
    const now = Date.now();
    const stale = workers.filter((w) => isStale(w, now)).length;
    const running = workers.length - stale;
    rows.push({
      id: "workers",
      name: "Capture workers",
      detail: workers.length === 0 ? "None registered" : `${running} reporting${stale ? ` · ${stale} stale` : ""}`,
      kind: workers.length === 0 || running === 0 ? "failed" : stale > 0 ? "degraded" : "healthy",
      label: workers.length === 0 || running === 0 ? "Down" : stale > 0 ? "Degraded" : "Healthy",
      href: "/monitoring/workers",
    });
  }

  if (dlqPending === null) {
    rows.push(unavailableRow("dlq", "Dead letter queue", "/dlq"));
  } else if (typeof dlqPending === "number") {
    rows.push({
      id: "dlq",
      name: "Dead letter queue",
      detail: dlqPending === 0 ? "Nothing is set aside" : `${dlqPending.toLocaleString()} change${dlqPending === 1 ? "" : "s"} or loads not written`,
      kind: dlqPending === 0 ? "healthy" : "failed",
      label: dlqPending === 0 ? "Empty" : dlqPending.toLocaleString(),
      href: "/dlq",
    });
  }

  return rows;
}
