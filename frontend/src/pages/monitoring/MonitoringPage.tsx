import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Box, RefreshCw, ScrollText, Terminal } from "lucide-react";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { LiveDot } from "@/components/ui/live-dot";
import { MetricStrip, type Metric } from "@/components/ui/metric-strip";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { ErrorState, StaleNotice } from "@/components/ui/error-state";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { useAuthStore } from "@/stores/auth-store";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StatusBadge } from "@/components/ui/status-badge";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { formatLag } from "@/lib/status";
import { formatCompact, formatDuration, formatNumber, formatRate } from "@/lib/utils";
import { HealthList } from "./components/HealthList";
import { buildPlatformRows } from "./components/health-rows";
import { LiveChart, type LivePoint } from "./components/LiveChart";
import { WorkersTable } from "./components/WorkersTable";
import { isStale, LIVE_MS, noSinkHint, sinkLag, usableSink, useLiveSeries, useSystemHealth, useWorkers } from "./components/live";

interface PodItem {
  name: string;
  phase: string;
  ready: boolean;
  start_time: string | null;
  node: string | null;
  restart_count: number;
}

interface PodsResponse {
  pods: PodItem[];
  error?: string;
  /** "own": only the pods that serve the person's own connections. */
  scope?: "all" | "own";
}

export function MonitoringPage() {
  const [activeTab, setActiveTab] = useState("overview");
  const [logPod, setLogPod] = useState("");
  const [logLines, setLogLines] = useState("100");
  const [logsData, setLogsData] = useState<{ pod: string; lines: string[]; error?: string } | null>(null);
  const [logsLoading, setLogsLoading] = useState(false);

  const healthQuery = useSystemHealth(LIVE_MS);
  const { data: health, isFetching: healthFetching, dataUpdatedAt: healthStamp, refetch: refetchHealth } = healthQuery;
  const healthFailed = healthQuery.isError || loadFailed(healthQuery);
  const healthLoading = healthQuery.isLoading && !healthFailed;

  const workersQuery = useWorkers(15000);
  const { refetch: refetchWorkers } = workersQuery;
  const workers = useMemo(() => workersQuery.data ?? [], [workersQuery.data]);
  const workersFailed = workersQuery.isError || loadFailed(workersQuery);
  const workersUnknown = loadFailed(workersQuery);
  const workersLoading = workersQuery.isLoading && !workersUnknown;

  const isSuperuser = useAuthStore((s) => !!s.user?.is_superuser);

  const podsQuery = useQuery<PodsResponse>({
    queryKey: ["monitoring", "pods"],
    queryFn: () => api.get("/monitoring/pods").then((r) => r.data),
    refetchInterval: 30000,
  });
  const { data: podsRaw, refetch: refetchPods } = podsQuery;
  const podsUnknown = loadFailed(podsQuery);
  const podsLoading = podsQuery.isLoading && !podsUnknown;

  const pods = useMemo(() => podsRaw?.pods ?? [], [podsRaw]);
  const runningPods = pods.filter((p) => p.phase === "Running" && p.ready).length;
  const activeWorkers = workers.filter((w) => !isStale(w));
  const staleWorkers = workers.length - activeWorkers.length;

  const sink = usableSink(health, healthFailed);
  const lag = sink ? sinkLag(sink) : null;
  const chartSample: LivePoint | null = useMemo(
    () =>
      sink && healthStamp
        ? {
            t: healthStamp,
            eps: sink.events_per_second,
            lag: lag ? lag.lag_seconds : null,
          }
        : null,
    // eslint-disable-next-line react-hooks/exhaustive-deps -- lag derives from sink
    [sink, healthStamp],
  );
  const livePoints = useLiveSeries(chartSample, healthStamp);
  const epsSpark = useMemo(() => livePoints.map((p) => p.eps), [livePoints]);

  const allTargets = useMemo(() => {
    const names = new Set<string>();
    for (const p of pods) if (p.name) names.add(p.name);
    for (const w of workers) {
      if (w.pod_name) names.add(w.pod_name);
      else if (w.worker_id) names.add(w.worker_id);
    }
    return [...names];
  }, [pods, workers]);

  const fetchLogs = async (pod?: string, linesOverride?: string) => {
    const target = pod ?? logPod;
    if (!target) return;
    const count = linesOverride ?? logLines;
    setLogsLoading(true);
    try {
      const r = await api.get(`/monitoring/logs/${encodeURIComponent(target)}`, { params: { lines: Number(count) } });
      setLogsData({ pod: target, lines: r.data?.lines ?? [], error: r.data?.error });
    } catch (e: unknown) {
      const msg = formatApiDetail(e);
      setLogsData({ pod: target, lines: [], error: msg });
    } finally {
      setLogsLoading(false);
    }
  };

  const openLogs = (target: string) => {
    setLogPod(target);
    setActiveTab("logs");
    void fetchLogs(target);
  };

  const refreshAll = () => {
    refetchHealth();
    refetchWorkers();
    refetchPods();
  };

  const overallKind = healthFailed || !health ? "neutral" : health.status === "healthy" ? "healthy" : "degraded";
  const platformRows = buildPlatformRows(health, workersQuery.data, undefined, {
    health: healthFailed,
    workers: workersFailed,
  });
  const noSink = noSinkHint(health, healthFailed);

  const metrics: Metric[] = [
    {
      id: "eps",
      label: "Throughput",
      value: sink ? formatRate(sink.events_per_second) : "—",
      hint: sink ? `${formatCompact(sink.events_applied)} applied` : noSink,
      sparkline: epsSpark,
      sparklineColor: 1,
      live: !!sink,
    },
    {
      id: "lag",
      label: "Lag",
      value: lag ? formatLag(lag) : "—",
      hint: lag ? `${formatNumber(lag.lag_events)} queued` : noSink,
      live: !!lag,
    },
    {
      id: "workers",
      label: "Workers reporting",
      value: workersUnknown ? "—" : `${activeWorkers.length} / ${workers.length}`,
      hint: workersFailed
        ? "Unavailable"
        : workersLoading
          ? undefined
          : workers.length === 0
            ? "None registered"
            : staleWorkers > 0
              ? `${staleWorkers} stale`
              : "All heartbeats current",
      href: "/monitoring/workers",
    },
    {
      id: "pods",
      label: "Ready pods",
      value: podsUnknown || podsRaw?.error ? "—" : `${runningPods} / ${pods.length}`,
      hint: podsQuery.isError || podsUnknown
        ? "Unavailable"
        : podsRaw?.error
          ? "Cluster API unreachable"
          : podsRaw
            ? `${pods.reduce((a, p) => a + (p.restart_count ?? 0), 0)} restarts`
            : undefined,
    },
  ];

  const podColumns: DataTableColumn<PodItem>[] = [
    {
      id: "name",
      header: "Pod",
      mobile: "primary",
      sortable: true,
      sortValue: (p) => p.name,
      cell: (p) => <span className="font-mono text-xs text-foreground">{p.name}</span>,
    },
    {
      id: "status",
      header: "Status",
      mobile: "status",
      width: "130px",
      sortable: true,
      sortValue: (p) => (p.phase === "Running" && p.ready ? 0 : 1),
      cell: (p) => (
        <StatusBadge
          kind={p.phase === "Running" && p.ready ? "healthy" : p.phase === "Pending" ? "initial" : "failed"}
          label={p.phase === "Running" ? (p.ready ? "Ready" : "Not ready") : p.phase}
          variant="dot"
          size="sm"
        />
      ),
    },
    {
      id: "restarts",
      header: "Restarts",
      numeric: true,
      sortable: true,
      sortValue: (p) => p.restart_count ?? 0,
      cell: (p) =>
        p.restart_count > 0 ? (
          <span className="font-medium text-[var(--status-lagging)]">{p.restart_count}</span>
        ) : (
          <span className="text-faint">0</span>
        ),
    },
    {
      id: "started",
      header: "Started",
      sortable: true,
      sortValue: (p) => (p.start_time ? new Date(p.start_time) : null),
      cell: (p) => <RelativeTime date={p.start_time} className="text-muted-foreground" />,
    },
    {
      id: "node",
      header: "Node",
      hideBelow: "lg",
      mobile: "hidden",
      cell: (p) => <span className="font-mono text-xs text-muted-foreground">{p.node ?? "—"}</span>,
    },
  ];


  return (
    <Page>
      <PageHeader
        title="Monitoring"
        meta={
          <>
            <StatusBadge
              kind={overallKind}
              label={healthFailed ? "Status unavailable" : overallKind === "healthy" ? "Platform healthy" : overallKind === "degraded" ? "Degraded" : "Checking"}
            />
            {!healthFailed && <LiveDot tone="flow" label="Health every 5s · workers every 15s · pods every 30s" />}
            {health?.checked_at && (
              <span>
                Checked <RelativeTime date={health.checked_at} refreshMs={5000} />
              </span>
            )}
          </>
        }
        actions={
          <Button variant="outline" size="sm" onClick={refreshAll} loading={healthFetching && !healthLoading}>
            <RefreshCw />
            Refresh
          </Button>
        }
      />

      <StaleNotice queries={[healthQuery, workersQuery, podsQuery]} />

      <MetricStrip aria-label="Monitoring summary" loading={healthLoading} metrics={metrics} />

      <Tabs value={activeTab} onValueChange={setActiveTab}>
        <TabsList>
          <TabsTrigger value="overview">Overview</TabsTrigger>
          <TabsTrigger value="workers">Workers{workersQuery.data ? ` (${workers.length})` : ""}</TabsTrigger>
          <TabsTrigger value="pods">Pods{podsRaw ? ` (${pods.length})` : ""}</TabsTrigger>
          <TabsTrigger value="logs">Logs</TabsTrigger>
        </TabsList>

        <TabsContent value="overview" className="space-y-6">
          <div className="grid grid-cols-1 gap-6 xl:grid-cols-3">
            <Section
              variant="panel"
              title="Throughput and lag"
              description="Live numbers of the writer, read every 5 seconds while this page is open."
              className="xl:col-span-2"
            >
              {healthFailed && livePoints.length === 0 ? (
                <ErrorState
                  variant="plain"
                  title="The writer's numbers are not available"
                  error={healthQuery.error}
                  onRetry={() => refetchHealth()}
                  retrying={healthFetching}
                />
              ) : (
              <LiveChart
                aria-label="Live throughput and lag"
                data={livePoints}
                series={[
                  { key: "eps", label: "Events / s", color: 1, format: (v) => formatRate(v), kind: "area" },
                  { key: "lag", label: "Lag", color: 2, format: (v) => formatDuration(v), kind: "line" },
                ]}
              />
              )}
            </Section>

            <Section variant="panel" flush title="Platform health">
              <HealthList rows={platformRows} loading={healthLoading && workersLoading} />
            </Section>
          </div>
        </TabsContent>

        <TabsContent value="workers">
          <WorkersTable
            workers={workers}
            loading={workersLoading}
            error={workersUnknown || (workersQuery.isError && workers.length === 0) ? (workersQuery.error ?? true) : undefined}
            onRetry={() => refetchWorkers()}
            onLogs={openLogs}
          />
        </TabsContent>

        <TabsContent value="pods" className="space-y-4">
          {podsRaw?.scope === "own" && (
            <InlineAlert title="Only the pods of your own connections are listed">
              The pods that everybody shares, and those of other customers, are shown to administrators of the installation.
            </InlineAlert>
          )}
          {podsRaw?.error && (
            <InlineAlert tone="warning" title="Kubernetes API unreachable">
              {podsRaw.error}
            </InlineAlert>
          )}
          <DataTable
            data={pods}
            columns={podColumns}
            rowKey={(p) => p.name}
            loading={podsLoading}
            error={podsUnknown || (podsQuery.isError && pods.length === 0) ? (podsQuery.error ?? true) : undefined}
            onRetry={() => refetchPods()}
            caption="Platform pods"
            defaultSort={{ id: "restarts", desc: true }}
            rowActions={(p) => (
              <Button variant="ghost" size="sm" onClick={() => openLogs(p.name)} aria-label={`Logs for ${p.name}`}>
                <ScrollText />
                <span className="hidden sm:inline">Logs</span>
              </Button>
            )}
            empty={
              <EmptyState
                variant="plain"
                size="sm"
                icon={<Box />}
                title="No pods returned"
                description={
                  podsRaw?.error
                    ? "The control plane could not list pods from the cluster API. Check service-account RBAC permissions."
                    : podsRaw?.scope === "own"
                      ? "None of your connections has a pod of its own."
                      : "No pods were found in the Fusion namespace."
                }
              />
            }
          />
        </TabsContent>

        <TabsContent value="logs" className="space-y-4">
          {!isSuperuser ? (
            <InlineAlert title="Only an administrator of the installation can read pod logs">
              The logs of a pod can hold details of every customer's work.
            </InlineAlert>
          ) : (
            <>
              <div className="flex flex-wrap items-center gap-2">
                <Select value={logPod} onValueChange={(v) => { setLogPod(v); void fetchLogs(v); }}>
                  <SelectTrigger className="w-full sm:w-80" aria-label="Target pod">
                    <SelectValue placeholder="Select a pod" />
                  </SelectTrigger>
                  <SelectContent>
                    {allTargets.map((name) => (
                      <SelectItem key={name} value={name}>
                        <span className="font-mono text-xs">{name}</span>
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>

                <Select value={logLines} onValueChange={(v) => { setLogLines(v); if (logPod) void fetchLogs(logPod, v); }}>
                  <SelectTrigger className="w-32" aria-label="Line count">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="50">50 lines</SelectItem>
                    <SelectItem value="100">100 lines</SelectItem>
                    <SelectItem value="250">250 lines</SelectItem>
                    <SelectItem value="500">500 lines</SelectItem>
                  </SelectContent>
                </Select>

                <Button size="sm" onClick={() => fetchLogs()} disabled={!logPod} loading={logsLoading}>
                  <RefreshCw />
                  Fetch logs
                </Button>
              </div>

              {logsData?.error && (
                <InlineAlert tone="error" title="Could not read pod logs">
                  {logsData.error}
                  {logsData.error.toLowerCase().includes("forbidden") && (
                    <span> Grant the control-plane service account read access to pods/log.</span>
                  )}
                </InlineAlert>
              )}

              {logsData && !logsData.error ? (
                <CodeBlock
                  title={logsData.pod}
                  language="text"
                  maxHeight="520px"
                  lineNumbers
                  code={logsData.lines.length > 0 ? logsData.lines.join("\n") : "(no log output)"}
                />
              ) : (
                !logsLoading && (
                  <EmptyState
                    icon={<Terminal />}
                    title="Select a pod to inspect logs"
                    description="Choose any running worker or platform pod above to tail its recent stdout/stderr output."
                  />
                )
              )}
            </>
          )}
        </TabsContent>
      </Tabs>
    </Page>
  );
}
