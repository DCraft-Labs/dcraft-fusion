import { useNavigate } from "react-router-dom";
import { RefreshCw } from "lucide-react";
import { Button } from "@/components/ui/button";
import { MetricStrip, type Metric } from "@/components/ui/metric-strip";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { StaleNotice } from "@/components/ui/error-state";
import { loadFailed } from "@/lib/query-client";
import { formatCompact, formatNumber } from "@/lib/utils";
import { WorkersTable } from "./components/WorkersTable";
import { isStale, useWorkers } from "./components/live";

export function WorkersPage() {
  const navigate = useNavigate();
  const workersQuery = useWorkers(10000);
  const { isFetching, refetch } = workersQuery;
  const workers = workersQuery.data ?? [];
  const failed = loadFailed(workersQuery);
  const isLoading = workersQuery.isLoading && !failed;

  const reporting = workers.filter((w) => !isStale(w)).length;
  const stale = workers.length - reporting;
  const totalEvents = workers.reduce((sum, w) => sum + (w.events_processed ?? 0), 0);
  const totalErrors = workers.reduce((sum, w) => sum + (w.errors_count ?? 0), 0);

  const metrics: Metric[] = failed
    ? ["Reporting", "Stale (>5m)", "Events processed", "Errors"].map((label) => ({ id: label, label, value: "—", hint: "Unavailable" }))
    : [
    { id: "reporting", label: "Reporting", value: `${reporting} / ${workers.length}`, hint: stale > 0 ? `${stale} stale` : "All heartbeats current" },
    { id: "stale", label: "Stale (>5m)", value: formatNumber(stale), hint: stale > 0 ? "Check worker pods" : "None" },
    // a worker that does not count sends nothing, which arrives here as zero
    { id: "events", label: "Events processed", value: totalEvents > 0 ? formatCompact(totalEvents) : "—", hint: totalEvents > 0 ? undefined : "No counts reported" },
    { id: "errors", label: "Errors", value: totalErrors > 0 ? formatNumber(totalErrors) : "—", hint: totalErrors > 0 ? undefined : "No errors reported" },
  ];

  return (
    <Page>
      <PageHeader
        back={{ to: "/monitoring", label: "Monitoring" }}
        title="Capture workers"
        description="Live heartbeats reported by the running capture workers."
        actions={
          <Button variant="outline" size="sm" onClick={() => refetch()} loading={isFetching && !isLoading}>
            <RefreshCw />
            Refresh
          </Button>
        }
      />

      <StaleNotice queries={[workersQuery]} />

      <MetricStrip aria-label="Worker summary" loading={isLoading} metrics={metrics} />

      <WorkersTable
        workers={workers}
        loading={isLoading}
        error={failed || (workersQuery.isError && workers.length === 0) ? (workersQuery.error ?? true) : undefined}
        onRetry={() => refetch()}
        onLogs={() => navigate("/monitoring")}
      />
    </Page>
  );
}
