import { useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useQueries, useQuery } from "@tanstack/react-query";
import { CircleCheck, CircleAlert, Plus, RefreshCw, Search } from "lucide-react";
import { useDlqOverview } from "@/pages/dlq/api";
import { api, extractList } from "@/lib/api";
import { useAllConnections } from "@/hooks/use-connections";
import { loadFailed } from "@/lib/query-client";
import { FooterAction, Panel, PanelNote, Segments } from "@/components/charts/panel";
import { useSidePanels } from "@/components/charts/side-panels";
import { Button } from "@/components/ui/button";
import { LiveDot } from "@/components/ui/live-dot";
import { ErrorState } from "@/components/ui/error-state";
import { SearchInput } from "@/components/ui/filter-bar";
import { Page } from "@/components/ui/page";
import { RelativeTime } from "@/components/ui/relative-time";
import { SkeletonText } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { useCaptureStops } from "@/pages/connections/components/use-capture-stops";
import { connectionHealth, formatLag, statusKind, type StatusKind } from "@/lib/status";
import { cn, formatCompact, formatNumber, formatRate } from "@/lib/utils";
import { Drawer } from "@/pages/connections/detail/Drawer";
import { EventList, type EventItem } from "@/pages/connections/detail/EventList";
import { activityOptions, eventsOptions, readActivity, useNow, type LiveStats } from "@/pages/connections/detail/live-data";
import { HealthList } from "@/pages/monitoring/components/HealthList";
import { buildPlatformRows } from "@/pages/monitoring/components/health-rows";
import { LIVE_MS, noSinkHint, sinkLag, usableSink, useLiveSeries, useSystemHealth, useWorkers } from "@/pages/monitoring/components/live";
import { AttentionStrip, type Attention } from "./AttentionStrip";
import { DataAgeList } from "./DataAge";
import { KpiStrip, type Kpi } from "./KpiStrip";
import { dataAgeRows, severity, type ConnectionItem, type PipelineRow } from "./model";
import { OnboardingEmpty } from "./OnboardingEmpty";
import { PipelinesPanel } from "./PipelinesPanel";

/** Live stats are one request per connection, so only this many rows are polled. */
const DASHBOARD_ROWS = 50;
/** Events are another request per connection; active pipelines are asked first. */
const EVENT_CONNECTIONS = 20;

interface AlertItem {
  alert_id?: string;
  id?: string;
  alert_name?: string;
  title?: string;
  message?: string;
  severity?: string;
  connection_name?: string;
  created_at?: string;
}

function countTransforms(conn: ConnectionItem): number {
  return (conn.streams ?? []).reduce((sum, s) => sum + (s.transform_overrides?.transforms?.length ?? 0), 0);
}

export function DashboardPage() {
  const [segment, setSegment] = useState<"pipes" | "age" | "events">("pipes");
  const [drawer, setDrawer] = useState<"platform" | "age" | "events" | null>(null);
  const [ageSearch, setAgeSearch] = useState("");
  const now = useNow();
  const side = useSidePanels(["age", "events"], ["Data age", "Events"]);
  const healthQuery = useSystemHealth(LIVE_MS);
  const { data: health, isFetching: healthFetching, dataUpdatedAt: healthStamp } = healthQuery;
  const healthFailed = healthQuery.isError || loadFailed(healthQuery);
  const healthLoading = healthQuery.isLoading && !healthFailed;

  const workersQuery = useWorkers(15000);
  const workers = workersQuery.data;
  const workersFailed = workersQuery.isError || loadFailed(workersQuery);
  const workersLoading = workersQuery.isLoading && !workersFailed;

  const connsQuery = useAllConnections<ConnectionItem>({ refetchInterval: 10000 });
  const connections = useMemo(() => connsQuery.data ?? [], [connsQuery.data]);
  const connsFailed = loadFailed(connsQuery);
  const connsLoading = connsQuery.isLoading && !connsFailed;

  // Active pipelines first, so the rows that can fall behind are the ones checked.
  const shown = useMemo(
    () =>
      [...connections]
        .sort((a, b) => Number(statusKind(b.status) === "healthy") - Number(statusKind(a.status) === "healthy"))
        .slice(0, DASHBOARD_ROWS),
    [connections],
  );

  const statsQueries = useQueries({
    queries: shown.map((c) => ({
      queryKey: ["connections", c.connection_id, "stats"],
      queryFn: () => api.get<LiveStats>(`/connections/${c.connection_id}/stats`).then((r) => r.data),
      refetchInterval: 10000,
      staleTime: 5000,
    })),
  });

  const activityQueries = useQueries({
    queries: shown.map((c) => activityOptions(c.connection_id, 30_000)),
  });

  const eventQueries = useQueries({
    queries: shown.slice(0, EVENT_CONNECTIONS).map((c) => eventsOptions(c.connection_id, 10)),
  });

  const alertsQuery = useQuery<{ items: AlertItem[]; total: number }>({
    queryKey: ["alerts", "dashboard"],
    queryFn: () =>
      api.get("/alerts", { params: { page_size: 5, status: "active" } }).then((r) => {
        const items = extractList<AlertItem>(r.data, "alerts");
        return { items, total: r.data?.total ?? items.length };
      }),
    refetchInterval: 30000,
  });
  const alerts = alertsQuery.data?.items ?? [];
  const alertsFailed = alerts.length === 0 && (alertsQuery.isError || loadFailed(alertsQuery));

  const dlqQuery = useDlqOverview();
  const dlqFailed = dlqQuery.isError || loadFailed(dlqQuery);

  const sink = usableSink(health, healthFailed);
  const lag = sink ? sinkLag(sink) : null;
  const epsSeries = useLiveSeries(sink?.events_per_second, healthStamp);
  const lagSeries = useLiveSeries(lag?.lag_seconds, healthStamp);

  const { data: stops } = useCaptureStops();
  const rows: PipelineRow[] = useMemo(
    () =>
      shown.map((conn, i) => {
        const q = statsQueries[i];
        const statsFailed = !!q && (q.isError || loadFailed(q));
        const stats = statsFailed ? undefined : q?.data;
        const a = activityQueries[i];
        const { activity, note } = a ? readActivity(a) : { activity: undefined, note: undefined };
        return {
          conn,
          stats,
          statsFailed,
          health: connectionHealth(conn.status, { stats, statsFailed, captureStopped: stops?.has(conn.connection_id) }),
          transforms: countTransforms(conn),
          activity,
          activityNote: note,
        };
      }),
    [shown, statsQueries, activityQueries, stops],
  );

  if (connsFailed) {
    return (
      <Page fit>
        <h1 className="text-xl font-semibold">Dashboard</h1>
        <div className="min-h-0 flex-1 overflow-auto">
          <ErrorState
            error={connsQuery.error}
            title="Couldn't load your connections"
            onRetry={() => connsQuery.refetch()}
            retrying={connsQuery.isFetching}
          />
        </div>
      </Page>
    );
  }

  if (!connsLoading && connections.length === 0 && !connsQuery.isError) {
    return <OnboardingEmpty />;
  }

  const activeCount = connections.filter((c) => statusKind(c.status) === "healthy").length;
  const attentionCount = rows.filter((r) => ["lagging", "degraded", "failed"].includes(r.health.kind)).length;
  const unknownCount = rows.filter((r) => r.health.label === "Lag unknown").length;
  const noSinkText = noSinkHint(health, healthFailed);

  const platformRows = buildPlatformRows(health, workers, dlqFailed ? null : dlqQuery.data?.total, {
    health: healthFailed,
    workers: workersFailed,
  });
  const platformDown = health?.status !== "healthy" || platformRows.some((r) => r.kind === "failed" || r.kind === "degraded");
  const overall: { kind: StatusKind; label: string } = healthFailed
    ? { kind: "neutral", label: "Status unavailable" }
    : !health || connsLoading
      ? { kind: "neutral", label: "Checking health" }
      : platformDown
        ? { kind: "degraded", label: "Platform degraded" }
        : attentionCount > 0
          ? { kind: "lagging", label: `${attentionCount} pipeline${attentionCount === 1 ? " needs" : "s need"} attention` }
          : workersFailed || dlqFailed || unknownCount > 0
            ? { kind: "neutral", label: "Some checks unavailable" }
            : { kind: "healthy", label: "All systems operational" };

  const refreshAll = () => {
    healthQuery.refetch();
    workersQuery.refetch();
    connsQuery.refetch();
    alertsQuery.refetch();
    dlqQuery.refetch();
    statsQueries.forEach((q) => q.refetch());
    activityQueries.forEach((q) => q.refetch());
    eventQueries.forEach((q) => q.refetch());
  };

  const workerCount = workersFailed ? undefined : workers?.length;
  const platformProblems = platformRows.filter((r) => ["database", "redis", "workers"].includes(r.id) && (r.kind === "failed" || r.kind === "degraded"));
  const platformValue = healthFailed
    ? "Unavailable"
    : !health
      ? "Checking"
      : platformProblems.length > 0
        ? platformProblems.map((r) => `${r.name === "Metadata database" ? "DB" : r.name}: ${r.label}`).join(" · ")
        : `DB · Redis${workerCount != null ? ` · ${workerCount} worker${workerCount === 1 ? "" : "s"}` : ""}`;

  const kpis: Kpi[] = [
    {
      id: "eps",
      label: "Throughput",
      value: sink ? formatRate(sink.events_per_second) : "—",
      hint: sink ? `${formatCompact(sink.events_last_hour)} in last hour` : noSinkText,
      series: epsSeries,
      seriesColor: 1,
      live: !!sink,
    },
    {
      id: "lag",
      label: "Lag",
      value: lag ? formatLag(lag).replace(/ events? behind$/, "") : "—",
      hint: lag ? (lag.lag_events > 0 ? `${formatNumber(lag.lag_events)} events queued` : "Caught up") : noSinkText,
      series: lagSeries,
      seriesColor: 2,
      live: !!lag,
    },
    {
      id: "applied",
      label: "Events applied",
      value: sink ? formatCompact(sink.events_applied) : "—",
      hint: sink ? `${sink.active_sinks} sink${sink.active_sinks === 1 ? "" : "s"}` : noSinkText,
    },
    {
      id: "errors",
      label: "Writer errors",
      value: sink ? formatNumber(sink.errors) : "—",
      hint: sink ? (sink.errors > 0 ? "Inspect monitoring" : "None") : noSinkText,
      href: "/monitoring",
    },
    {
      id: "platform",
      label: "Platform",
      className: "col-span-2 md:col-span-1",
      onClick: () => setDrawer("platform"),
      value: (
        <span className="flex min-w-0 items-center gap-1.5 text-sm" title={platformValue}>
          {platformDown && health ? (
            <CircleAlert className="size-3.5 shrink-0 text-[var(--status-degraded)]" aria-hidden="true" />
          ) : health && !healthFailed ? (
            <CircleCheck className="size-3.5 shrink-0 text-[var(--status-healthy)]" aria-hidden="true" />
          ) : null}
          <span className="truncate">{platformValue}</span>
        </span>
      ),
    },
  ];

  // Every problem, worst first, as one row of chips.
  const attention: Attention[] = [];
  const stale = [connsQuery, alertsQuery].filter((q) => q.isError && q.data !== undefined);
  if (stale.length > 0)
    attention.push({ key: "stale", tone: "lagging", icon: "retry", text: "Couldn't refresh · Retry", onClick: () => stale.forEach((q) => void q.refetch()) });
  if (healthFailed)
    attention.push({ key: "health", tone: "degraded", icon: "retry", text: "Platform status unavailable · Retry", onClick: () => void healthQuery.refetch() });
  else if (platformProblems.length > 0)
    attention.push({ key: "platform", tone: "degraded", text: platformValue, onClick: () => setDrawer("platform") });
  for (const r of [...rows].sort((x, y) => severity(x) - severity(y))) {
    const s = severity(r);
    if (s !== 0 && s !== 1 && s !== 3) continue;
    const behind = r.health.kind === "lagging" ? `${formatLag(r.stats, "lagging")}${typeof r.stats?.lag_seconds === "number" ? " behind" : ""}` : null;
    attention.push({
      key: r.conn.connection_id,
      tone: s === 0 ? "failed" : s === 1 ? "lagging" : "paused",
      icon: s === 0 ? "failed" : s === 1 ? "lagging" : "paused",
      text: `${r.conn.connection_name} · ${behind ?? r.health.label.toLowerCase()}`,
      to: `/connections/${r.conn.connection_id}`,
    });
  }
  const dlqPending = dlqFailed ? 0 : (dlqQuery.data?.total ?? 0);
  if (dlqPending > 0)
    attention.push({ key: "dlq", tone: "failed", icon: "inbox", text: `${formatNumber(dlqPending)} dead letter${dlqPending === 1 ? "" : "s"}`, to: "/dlq" });
  if (dlqFailed) attention.push({ key: "dlq-failed", tone: "degraded", icon: "retry", text: "Dead letter queue unavailable · Retry", onClick: () => void dlqQuery.refetch() });
  if (sink && sink.errors > 0)
    attention.push({ key: "sink-errors", tone: "degraded", text: `${formatNumber(sink.errors)} writer error${sink.errors === 1 ? "" : "s"}`, to: "/monitoring" });
  if (alertsFailed)
    attention.push({ key: "alerts-failed", tone: "degraded", icon: "retry", text: "Couldn't load alerts · Retry", onClick: () => void alertsQuery.refetch() });
  for (const a of alerts.slice(0, 4)) {
    const id = a.alert_id ?? a.id ?? "";
    attention.push({
      key: `alert-${id}`,
      tone: a.severity === "critical" ? "failed" : "lagging",
      text: `${a.alert_name ?? a.title ?? a.message ?? "Alert"}${a.connection_name ? ` · ${a.connection_name}` : ""}`,
      to: `/alerts/${id}`,
    });
  }
  const checking = connsLoading || healthLoading || rows.some((r) => r.health.label === "Checking");

  const age = dataAgeRows(rows, now);
  const ageFiltered = age.rows.filter((r) => `${r.label} ${r.sub}`.toLowerCase().includes(ageSearch.trim().toLowerCase()));

  const eventItems: EventItem[] = eventQueries
    .flatMap((q, i) =>
      (q.data ?? []).map((ev, j) => ({
        ...ev,
        key: `${shown[i].connection_id}-${ev.at}-${j}`,
        connection: { id: shown[i].connection_id, name: shown[i].connection_name },
      })),
    )
    .sort((a, b) => Date.parse(b.at) - Date.parse(a.at))
    .slice(0, 100);
  const eventsLoading = connsLoading || eventQueries.some((q) => q.isLoading);
  const eventsBroken = eventQueries.filter((q) => loadFailed(q));
  const eventsUnsupported = eventQueries.length > 0 && eventQueries.every((q) => q.data === null);

  const summary = connsLoading
    ? ""
    : [
        `${activeCount} active`,
        unknownCount > 0 && `lag unknown for ${unknownCount}`,
        `${connections.length} total`,
        connections.length > shown.length && `showing ${shown.length}, active first`,
      ]
        .filter(Boolean)
        .join(" · ");
  const show = (s: typeof segment) => cn(segment !== s && "max-lg:hidden");

  return (
    <Page fit>
      <header className="flex min-h-9 shrink-0 items-center gap-3">
        <h1 className="text-lg font-semibold tracking-[-0.015em] md:text-xl">Dashboard</h1>
        <StatusBadge kind={overall.kind} label={overall.label} className="min-w-0" />
        <div className="hidden min-w-0 items-center gap-3 truncate text-ui text-muted-foreground xl:flex">
          {!healthFailed && <LiveDot tone="flow" label="Health every 5s · connections every 10s" />}
          {health?.checked_at && (
            <span>
              Updated <RelativeTime date={health.checked_at} refreshMs={5000} />
            </span>
          )}
        </div>
        <div className="ml-auto flex shrink-0 gap-2">
          <Button variant="outline" size="sm" onClick={refreshAll} loading={healthFetching && !healthLoading} aria-label="Refresh" title="Refresh">
            <RefreshCw className="size-4" />
            <span className="max-md:hidden">Refresh</span>
          </Button>
          <Button size="sm" asChild>
            <Link to="/connections/new" aria-label="New connection">
              <Plus />
              <span className="max-sm:hidden">New connection</span>
            </Link>
          </Button>
        </div>
      </header>

      <KpiStrip items={kpis} loading={healthLoading} />

      <AttentionStrip
        items={attention}
        emptyText={checking ? "Checking connections…" : overall.kind === "healthy" ? "Nothing needs attention" : overall.label}
        alerts={alertsQuery.data?.total}
      />

      <Segments label="Dashboard panels" value={segment} onChange={setSegment} options={[["pipes", "Connections"], ["age", "Data age"], ["events", "Events"]]} />

      <div className="grid min-h-0 flex-1 grid-cols-1 grid-rows-[minmax(0,1fr)] gap-3 lg:grid-cols-[minmax(0,1.7fr)_minmax(16rem,1fr)]">
        <PipelinesPanel rows={rows} loading={connsLoading} total={connections.length} summary={summary} className={show("pipes")} />
        <div className={side.column}>
          <Panel
            title="Data age"
            count={age.byTable ? "by table" : "by connection"}
            className={cn(show("age"), side.hidden("age"))}
            actions={side.toggle}
            footer={
              <>
                <span className="min-w-0 truncate">Since last commit · problems, then oldest</span>
                <FooterAction onClick={() => setDrawer("age")}>View all</FooterAction>
              </>
            }
          >
            {connsLoading ? <SkeletonText lines={3} className="p-4" /> : <DataAgeList rows={age.rows.slice(0, 50)} />}
          </Panel>
          <Panel
            title="Events"
            count={eventItems.length || undefined}
            className={cn(show("events"), side.hidden("events"))}
            actions={side.toggle}
            footer={
              <>
                <span className="min-w-0 truncate">
                  {eventsBroken.length > 0 && eventItems.length > 0 ? `${eventsBroken.length} connections failed to load` : "Newest first"}
                </span>
                {eventItems.length > 0 && <FooterAction onClick={() => setDrawer("events")}>View all</FooterAction>}
              </>
            }
          >
            {eventItems.length > 0 ? (
              <EventList items={eventItems.slice(0, 20)} />
            ) : eventsBroken.length > 0 ? (
              <ErrorState
                variant="plain"
                size="sm"
                title="Couldn't load the events"
                error={eventsBroken[0].error}
                onRetry={() => eventsBroken.forEach((q) => void q.refetch())}
                retrying={eventsBroken.some((q) => q.isFetching)}
              />
            ) : eventsLoading ? (
              <SkeletonText lines={3} className="p-4" />
            ) : (
              <PanelNote>{eventsUnsupported ? "Not reported by this server." : "No events recorded."}</PanelNote>
            )}
          </Panel>
        </div>
      </div>

      <Drawer open={drawer === "platform"} onClose={() => setDrawer(null)} title="Platform health">
        <HealthList rows={platformRows} loading={healthLoading && workersLoading} className="-mx-4" />
        {(healthFailed || workersFailed) && (
          <Button size="sm" variant="outline" onClick={() => void (healthQuery.refetch(), workersQuery.refetch())}>
            <RefreshCw className="size-4" />
            Retry
          </Button>
        )}
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="outline" asChild>
            <Link to="/monitoring">Monitoring</Link>
          </Button>
        </div>
      </Drawer>

      <Drawer open={drawer === "age"} onClose={() => setDrawer(null)} title="Data age" description="Time since the writer last committed, problems first.">
        <SearchInput value={ageSearch} onValueChange={setAgeSearch} placeholder="Filter tables" />
        <div className="-mx-4">
          {ageFiltered.length > 0 ? (
            <DataAgeList rows={ageFiltered} />
          ) : (
            <p className="flex items-center gap-2 px-4 text-ui text-muted-foreground">
              <Search className="size-4" aria-hidden="true" />
              No matches.
            </p>
          )}
        </div>
      </Drawer>

      <Drawer open={drawer === "events"} onClose={() => setDrawer(null)} title="Events">
        <div className="-mx-4">
          <EventList items={eventItems} wrap />
        </div>
      </Drawer>
    </Page>
  );
}
