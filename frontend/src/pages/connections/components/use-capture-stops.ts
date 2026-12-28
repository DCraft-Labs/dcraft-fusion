import { useQuery } from "@tanstack/react-query";
import { fetchAllPages, type Alert } from "@/pages/alerts/components/api";

/** The open alerts of workers that had to stop reading a source, by connection. */
export function useCaptureStops() {
  return useQuery({
    queryKey: ["alerts", "capture-stopped"],
    queryFn: async () => {
      const open = await Promise.all(
        ["active", "acknowledged"].map((status) => fetchAllPages<Alert>("/alerts", "alerts", { alert_type: "capture_stopped", status })),
      );
      return new Map(open.flat().flatMap((a) => (a.connection_id ? [[a.connection_id, a] as const] : [])));
    },
    refetchInterval: 30_000,
  });
}
