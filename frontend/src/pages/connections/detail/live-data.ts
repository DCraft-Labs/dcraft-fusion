/**
 * Data the dashboard and the connection page add to the existing endpoints.
 * Every field is optional: an older sink or server leaves it out, and the UI
 * says "not reported" instead of showing a zero.
 */
import { useEffect, useState } from "react";
import { api } from "@/lib/api";
import { errorStatus, formatApiDetail } from "@/lib/api-errors";
import type { MinuteBucket } from "@/components/charts/change-tape";
import type { ConnectionStats } from "@/pages/monitoring/components/live";

export interface LiveStats extends ConnectionStats {
  sink_errors?: number | null;
  sink_last_error?: string | null;
  commits?: number | null;
  last_commit_at?: string | null;
}

export interface ActivityTable {
  table: string;
  destination_table?: string | null;
  last_commit_at?: string | null;
  inserts_1h: number;
  updates_1h: number;
  deletes_1h: number;
}

export interface ActivityCommit {
  seq: number;
  at: string;
  duration_ms?: number | null;
  inserts: number;
  updates: number;
  deletes: number;
  tables?: Array<{ table: string; rows: number }>;
  /** Sent only when `tables` was cut. */
  tables_total?: number;
}

export interface Activity {
  available: boolean;
  updated_at?: string | null;
  minutes: MinuteBucket[];
  tables: ActivityTable[];
  commits: ActivityCommit[];
}

export interface PipelineEvent {
  at: string;
  kind: "schema_change" | "alert" | "initial_load" | "sink_error" | "connection" | string;
  severity: "info" | "warning" | "error" | string;
  message: string;
}

/** null = the server has no such endpoint (older release), which is not an error. */
async function optional<T>(url: string, params?: Record<string, unknown>): Promise<T | null> {
  try {
    return (await api.get<T>(url, { params })).data;
  } catch (err) {
    if (errorStatus(err) === 404) return null;
    throw err;
  }
}

export function activityOptions(id: string | undefined, intervalMs = 10_000) {
  return {
    queryKey: ["connections", id, "activity"],
    queryFn: async (): Promise<Activity | null> => {
      const a = await optional<Partial<Activity>>(`/connections/${id}/activity`);
      if (!a) return null;
      return {
        available: a.available === true,
        updated_at: a.updated_at,
        minutes: a.minutes ?? [],
        tables: a.tables ?? [],
        commits: a.commits ?? [],
      };
    },
    enabled: !!id,
    refetchInterval: intervalMs,
  };
}

export function eventsOptions(id: string | undefined, limit = 50) {
  return {
    queryKey: ["connections", id, "events", limit],
    queryFn: async (): Promise<PipelineEvent[] | null> => {
      const data = await optional<PipelineEvent[]>(`/connections/${id}/events`, { limit });
      return Array.isArray(data) ? data : null;
    },
    enabled: !!id,
    refetchInterval: 30_000,
  };
}

/** The activity worth drawing, or why there is none. */
export function readActivity(q: { data?: Activity | null; isError: boolean; error: unknown }): {
  activity?: Activity;
  note?: string;
} {
  if (q.data?.available) return { activity: q.data };
  if (q.data === null) return { note: "Not reported by this server." };
  if (q.data) return { note: "Nothing reported. Only the lake writer reports commits and table timings." };
  if (q.isError) return { note: `Couldn't load activity: ${formatApiDetail(q.error)}` };
  return { note: "Loading activity…" };
}

/** Activity tables are "schema.name"; streams carry the two apart. */
export function findTable(tables: ActivityTable[] | undefined, schema: string | null | undefined, table: string) {
  if (!tables) return undefined;
  return (
    tables.find((t) => t.table === `${schema}.${table}`) ??
    tables.find((t) => t.table === table || (!schema && t.table.endsWith(`.${table}`)))
  );
}

/** Seconds since an ISO time; null when there is none. */
export function secondsSince(iso: string | null | undefined, now: number): number | null {
  const t = iso ? Date.parse(iso) : NaN;
  return Number.isNaN(t) ? null : Math.max(0, (now - t) / 1000);
}

export function useNow(intervalMs = 5000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), intervalMs);
    return () => window.clearInterval(id);
  }, [intervalMs]);
  return now;
}
