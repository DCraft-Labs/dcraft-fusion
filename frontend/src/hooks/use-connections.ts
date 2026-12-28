import { useQuery, type UseQueryOptions } from "@tanstack/react-query";
import { fetchAll } from "@/lib/api";
import type { ConnectionRecord } from "@/lib/records";

/**
 * Every connection (all pages). Its own key, under ["connections"] so
 * invalidation still reaches it, so no other queryFn can seed its cache.
 */
export function useAllConnections<T = ConnectionRecord>(options?: Partial<UseQueryOptions<T[]>>) {
  return useQuery<T[]>({
    queryKey: ["connections", "all"],
    queryFn: () => fetchAll<T>("/connections", "connections"),
    ...options,
  });
}
