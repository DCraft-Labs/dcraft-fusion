import { useEffect, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";

/** Polling cadence for live views. */
export const LIVE_MS = 5000;
/** Samples kept client-side (60 × 5 s = 5 minutes). */
export const LIVE_SAMPLES = 60;
/** A worker whose last heartbeat is older than this is treated as stale. */
export const STALE_MS = 5 * 60 * 1000;

export interface SinkMetrics {
  active_sinks: number;
  events_per_second: number;
  events_last_hour: number;
  events_applied: number;
  lag_events: number;
  lag_seconds: number | null;
  errors: number;
}

export interface SystemHealth {
  status: "healthy" | "degraded" | string;
  services: {
    database?: string;
    redis?: string;
    seed?: string;
  };
  sink_metrics: SinkMetrics | null;
  checked_at: string;
}

export interface WorkerHeartbeat {
  heartbeat_id: string;
  worker_id: string;
  worker_type: string | null;
  connection_id: string | null;
  status: string | null;
  last_heartbeat_at: string | null;
  hostname: string | null;
  pod_name: string | null;
  events_processed: number | null;
  errors_count: number | null;
  last_error: string | null;
}

/**
 * Sink metrics worth showing. None when the health check failed or Redis is down
 * (the server then reports zeros, which would read as "caught up").
 */
export function usableSink(health: SystemHealth | undefined, failed: boolean): SinkMetrics | null {
  if (failed || !health || health.services.redis !== "healthy" || !health.sink_metrics?.active_sinks) return null;
  return health.sink_metrics;
}

/** Why there are no sink figures. Only the lake writer publishes them. */
export function noSinkHint(health: SystemHealth | undefined, failed: boolean): string | undefined {
  if (failed || (health && health.services.redis !== "healthy")) return "Unavailable";
  return health ? "Only the lake writer reports this" : undefined;
}

/** With zero throughput the server's seconds figure is just the backlog size, so drop it. */
export function sinkLag(sink: SinkMetrics): { lag_seconds: number | null; lag_events: number } {
  const stalled = sink.lag_events > 0 && !(sink.events_per_second > 0);
  return { lag_seconds: stalled ? null : sink.lag_seconds, lag_events: sink.lag_events };
}

export interface ConnectionStats {
  connection_id: string;
  status?: string;
  events_per_hour?: number | null;
  lag_seconds?: number | null;
  lag_events?: number | null;
  initial_load_failed?: boolean;
  last_sync_at?: string | null;
  total_rows_synced?: number | null;
}

export function useSystemHealth(intervalMs = LIVE_MS) {
  return useQuery<SystemHealth>({
    queryKey: ["monitoring", "health"],
    queryFn: () => api.get("/monitoring/health").then((r) => r.data),
    refetchInterval: intervalMs,
  });
}

export function useWorkers(intervalMs = 15000) {
  return useQuery<WorkerHeartbeat[]>({
    queryKey: ["monitoring", "workers"],
    queryFn: () => api.get("/monitoring/workers").then((r) => r.data?.workers ?? []),
    refetchInterval: intervalMs,
  });
}

export function isStale(w: Pick<WorkerHeartbeat, "last_heartbeat_at">, now = Date.now()): boolean {
  if (!w.last_heartbeat_at) return true;
  return now - new Date(w.last_heartbeat_at).getTime() > STALE_MS;
}

/**
 * Accumulates one sample per successful poll (keyed by `stamp`, e.g. a query's
 * `dataUpdatedAt`) and keeps the last `limit` samples. History starts when the
 * page mounts; the backend exposes no time series for these metrics.
 */
export function useLiveSeries<T>(sample: T | null | undefined, stamp: number | string | null | undefined, limit = LIVE_SAMPLES): T[] {
  const [series, setSeries] = useState<T[]>([]);
  const last = useRef<unknown>(null);
  useEffect(() => {
    if (sample == null || !stamp || stamp === last.current) return;
    last.current = stamp;
    setSeries((s) => [...s.slice(-(limit - 1)), sample]);
  }, [sample, stamp, limit]);
  return series;
}

/** Same as useLiveSeries, but for a map of named values sampled together. */
export function useLiveSeriesMap(values: Record<string, number | null | undefined>, stamp: number | null | undefined, limit = 24) {
  const [series, setSeries] = useState<Record<string, Array<number | null>>>({});
  const last = useRef<unknown>(null);
  const valuesRef = useRef(values);
  useEffect(() => {
    valuesRef.current = values;
  });
  useEffect(() => {
    if (!stamp || stamp === last.current) return;
    last.current = stamp;
    const snapshot = valuesRef.current;
    setSeries((prev) => {
      const next: Record<string, Array<number | null>> = {};
      for (const [k, v] of Object.entries(snapshot)) {
        next[k] = [...(prev[k] ?? []).slice(-(limit - 1)), typeof v === "number" ? v : null];
      }
      return next;
    });
  }, [stamp, limit]);
  return series;
}

/** Whether the capture worker loads sources of this type, so the older workers' options do nothing. */
export function useCapturedType(type: string | null | undefined): boolean {
  const { data } = useQuery<string[]>({
    queryKey: ["monitoring", "copying"],
    queryFn: () => api.get("/monitoring/copying").then((r) => r.data?.capture_loads ?? []),
    staleTime: 5 * 60_000,
  });
  return !!type && !!data?.includes(type.toLowerCase());
}
