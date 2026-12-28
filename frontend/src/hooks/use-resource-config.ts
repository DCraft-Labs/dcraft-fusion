import { useQuery, type UseQueryOptions } from "@tanstack/react-query";
import { api } from "@/lib/api";

// Contract with the ACTUAL backend (app/schemas/resource_config.py —
// ResourceConfigResponse / ResourceConfigUpsert).
//
// Bug found live: MainLayout.tsx and ResourceConfigPage.tsx each defined
// their OWN useQuery for the same ["resource-config"] queryKey, with two
// DIFFERENT queryFn implementations — one raw (`r => r.data`), one
// (attempted) null-safe. Since React Query caches by queryKey alone,
// whichever component's query resolves first wins the cache for that
// key; the other component's queryFn never runs while the cached data is
// still fresh (staleTime), silently discarding its own null-handling.
// Fixing ResourceConfigPage.tsx alone did NOT fix the crash for exactly
// this reason. One shared hook, one queryFn, used by both call sites,
// closes that gap for good.
//
// Also: an unconfigured pool (fresh install, nothing saved yet) returns
// every numeric/string field as an EXPLICIT null, not a missing key —
// {...DEFAULT, ...r.data} alone does NOT fall back to the default in
// that case, since spread still copies over a present key even when its
// value is null. Each field needs its own ?? fallback.
export interface ResourceConfig {
  resource_configured: boolean;
  total_cpu_min_millis: number | null;
  total_cpu_max_millis: number | null;
  total_memory_min_mi: number | null;
  total_memory_max_mi: number | null;
  instance_type: string;
  instance_count: number;
  pool_scope: "dedicated" | "shared";
}

export const DEFAULT_RESOURCE_CONFIG: ResourceConfig = {
  resource_configured: false,
  total_cpu_min_millis: null,
  total_cpu_max_millis: null,
  total_memory_min_mi: null,
  total_memory_max_mi: null,
  instance_type: "",
  instance_count: 1,
  pool_scope: "dedicated",
};

function normalize(raw: { [K in keyof ResourceConfig]?: ResourceConfig[K] | null } | null | undefined): ResourceConfig {
  const d = raw ?? {};
  return {
    resource_configured: d.resource_configured ?? false,
    total_cpu_min_millis: d.total_cpu_min_millis ?? null,
    total_cpu_max_millis: d.total_cpu_max_millis ?? null,
    total_memory_min_mi: d.total_memory_min_mi ?? null,
    total_memory_max_mi: d.total_memory_max_mi ?? null,
    instance_type: d.instance_type ?? "",
    instance_count: d.instance_count ?? 1,
    pool_scope: d.pool_scope ?? "dedicated",
  };
}

export function useResourceConfig(options?: Partial<UseQueryOptions<ResourceConfig>>) {
  return useQuery<ResourceConfig>({
    queryKey: ["resource-config"],
    // Errors must surface: "not configured" sends every user to the setup page.
    queryFn: () => api.get("/resource-config").then((r) => normalize(r.data)),
    staleTime: 60_000,
    ...options,
  });
}
