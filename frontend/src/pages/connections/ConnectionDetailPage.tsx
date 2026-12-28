import { useMemo, useState } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { Info, Pause, Play, RefreshCw, Pencil, Trash2, RotateCcw } from "lucide-react";
import { api, fetchList } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { DetailLoadError } from "@/components/ui/error-state";
import { connectionHealth, isFlowing } from "@/lib/status";
import { formatDuration, formatNumber } from "@/lib/utils";
import { Page } from "@/components/ui/page";
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs";
import { StatusBadge } from "@/components/ui/status-badge";
import { CopyableId } from "@/components/ui/copyable-id";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { CaptureStopped } from "./components/CaptureStopped";
import { useCaptureStops } from "./components/use-capture-stops";
import { isPostgresType } from "@/pages/connectors/components/connector-meta";
import { connectorKind } from "@/components/ui/connector-kind";
import { useWorkers } from "@/pages/monitoring/components/live";
import { CommitDetail } from "./detail/CommitLog";
import { SchemaTab, TransformsTab } from "./detail/ConfigTabs";
import { DetailHeader, type HeaderAction } from "./detail/DetailHeader";
import { Drawer } from "./detail/Drawer";
import { HealthTab } from "./detail/HealthTab";
import { activityOptions, eventsOptions, readActivity, useNow, type ActivityCommit, type LiveStats } from "./detail/live-data";
import { OverviewTab } from "./detail/OverviewTab";
import { PipelinePosition } from "./detail/PipelinePosition";
import { DetailsDrawer, IssuesDrawer } from "./detail/ConnectionDrawers";
import { buildIssues, describeLoadError } from "./detail/issues";
import { transformRows } from "./detail/transform-rows";
import { useConnectionMutations, type RetryMessage } from "./detail/use-connection-mutations";
import { CommitsTab, type FirstLoad } from "./detail/CommitsTab";
import { StreamsTab } from "./detail/StreamsTab";
import { TableChecksTab } from "./detail/TableChecksTab";
import { copyIssues, useCopyState } from "@/pages/platform/connect/api";
import { ReloadsBar, ReloadsDrawer } from "@/pages/platform/connect/Reloads";
import { SavedStepsPreview } from "@/pages/platform/connect/SavedStepsPreview";
import type { ConnectionRecord, LoadProgress, StreamRecord } from "@/lib/records";
import { useCopyAgain, useHolds } from "@/pages/platform/capture/api";
import { CopyTab } from "@/pages/platform/capture/CopyTab";
import { WaitingChanges } from "@/pages/platform/capture/WaitingChanges";
import { findConnector, useConnectTypes } from "@/pages/connect/api";

const STREAMS_PAGE_SIZE = 50;
const TAB_PANEL = "mt-0 min-h-0 flex-1 flex-col gap-3 data-[state=active]:flex";

export function ConnectionDetailPage() {
  const { id } = useParams<{ id: string }>();
  const [tab, setTab] = useState("overview");
  const [drawer, setDrawer] = useState<"details" | "issues" | "reloads" | null>(null);
  const [commit, setCommit] = useState<ActivityCommit | null>(null);
  const now = useNow();
  const navigate = useNavigate();
  const { data: copy } = useCopyState(id);
  const { data: holds = [] } = useHolds(id);
  const { data: types } = useConnectTypes();
  const copyAgain = useCopyAgain(id!);
  const [streamsPage, setStreamsPage] = useState(1);
  const [streamsSearch, setStreamsSearch] = useState("");
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [streamToggle, setStreamToggle] = useState<{ streamId: string; name: string; isEnabled: boolean } | null>(null);
  const [retryOpen, setRetryOpen] = useState(false);
  const [retryMsg, setRetryMsg] = useState<RetryMessage | null>(null);

  const connectionQuery = useQuery({
    queryKey: ["connections", id],
    queryFn: () => api.get<ConnectionRecord>(`/connections/${id}`).then((r) => r.data),
    enabled: !!id,
  });
  const { data: connection, isLoading } = connectionQuery;

  // Paginated + searchable at the SQL level so large connections stay responsive.
  const streamsQuery = useQuery({
    queryKey: ["connections", id, "streams", streamsPage, streamsSearch],
    queryFn: () =>
      api
        .get(`/streams/connections/${id}/streams`, {
          params: {
            page: streamsPage,
            page_size: STREAMS_PAGE_SIZE,
            search: streamsSearch || undefined,
          },
        })
        .then((r) => r.data),
    enabled: !!id,
  });
  const { data: streamsPageData } = streamsQuery;
  const streamsFailed = loadFailed(streamsQuery);
  const streamsLoading = streamsQuery.isLoading && !streamsFailed;

  // Full stream configs (includes transform_overrides) for the FlowPath transform count and Transforms tab.
  const detailedQuery = useQuery<StreamRecord[]>({
    queryKey: ["connections", id, "streams-detail"],
    queryFn: () =>
      api.get(`/connections/${id}/streams`).then((r) => (Array.isArray(r.data) ? r.data : r.data?.streams ?? [])),
    enabled: !!id,
  });
  const detailedStreams = useMemo(() => detailedQuery.data ?? [], [detailedQuery.data]);
  const transformsFailed = loadFailed(detailedQuery);

  const statsQuery = useQuery<LiveStats>({
    queryKey: ["connections", id, "stats"],
    queryFn: () => api.get(`/connections/${id}/stats`).then((r) => r.data),
    enabled: !!id,
    refetchInterval: 15000,
  });
  const statsFailed = statsQuery.isError || loadFailed(statsQuery);
  // Stale numbers from before an outage must not pass as current ones.
  const stats = statsFailed ? undefined : statsQuery.data;
  const statsLoading = statsQuery.isLoading && !statsFailed;

  const runsQuery = useQuery<FirstLoad[]>({
    queryKey: ["connections", id, "runs"],
    queryFn: () => fetchList(`/connections/${id}/runs`),
    enabled: !!id,
    refetchInterval: (query) => (query.state.data?.[0]?.status === "running" ? 3000 : false),
  });
  const firstLoad = runsQuery.data?.[0];
  const runsFailed = loadFailed(runsQuery) || (runsQuery.isError && !runsQuery.data);

  const loadQuery = useQuery({
    queryKey: ["connections", id, "initial-load-progress"],
    queryFn: () => api.get<LoadProgress>(`/connections/${id}/initial-load/progress`).then((r) => r.data),
    enabled: !!id,
    refetchInterval: (query) => {
      const d = query.state.data;
      if (!d) return 5000;
      const phase = d.phase;
      if (phase === "completed" || phase === "failed" || phase === "idle" || phase === "n/a") {
        return false;
      }
      return 5000;
    },
  });
  const loadProgress = loadQuery.data;
  const loadStatusFailed = loadFailed(loadQuery);

  const schemaQuery = useQuery({
    queryKey: ["connections", id, "schema-changes"],
    queryFn: () => api.get(`/schema-evolution/connections/${id}/schema-changes`).then((r) => r.data),
    enabled: !!id,
  });
  const schemaChangesData = schemaQuery.data;
  const schemaFailed = loadFailed(schemaQuery);

  const activityQuery = useQuery(activityOptions(id));
  const { activity, note: activityNote } = readActivity(activityQuery);
  const eventsQuery = useQuery(eventsOptions(id));
  const eventItems = useMemo(
    () =>
      eventsQuery.data === undefined || eventsQuery.data === null
        ? eventsQuery.data
        : eventsQuery.data.map((e, i) => ({ ...e, key: `${e.at}-${i}` })),
    [eventsQuery.data],
  );

  const stopsQuery = useCaptureStops();
  const workersQuery = useWorkers(15000);
  // The capture worker reads sources and does not say which connections it serves.
  const captured =
    !["draft", "inactive"].includes(connection?.status ?? "") &&
    ["mongodb", "postgres", "mysql"].includes(connectorKind(connection?.source?.connector_type));
  const workers = useMemo(() => {
    const all = workersQuery.data ?? [];
    const own = all.filter((w) => w.connection_id === id);
    return own.length || !captured ? own : all.filter((w) => w.worker_type === "cdc-worker");
  }, [workersQuery.data, id, captured]);
  const workersFailed = loadFailed(workersQuery);

  const streams: StreamRecord[] = streamsPageData?.streams ?? [];
  const streamsTotal: number = streamsPageData?.total ?? 0;
  const streamsTotalPages: number = streamsPageData?.total_pages ?? 0;

  const streamTransforms = useMemo(() => transformRows(detailedStreams), [detailedStreams]);

  const {
    pauseMutation,
    resumeMutation,
    activateMutation,
    restartMutation,
    retryInitialLoadMutation,
    deleteMutation,
    toggleStreamMutation,
  } = useConnectionMutations(id, setRetryMsg);

  if (isLoading) {
    return (
      <Page fit>
        <Skeleton className="h-8 w-64 shrink-0" />
        <Skeleton className="h-28 w-full shrink-0 rounded-lg" />
        <Skeleton className="h-9 w-full shrink-0" />
        <div className="grid min-h-0 flex-1 gap-3 lg:grid-cols-2">
          <Skeleton className="h-full min-h-40 rounded-lg" />
          <Skeleton className="h-full rounded-lg max-lg:hidden" />
        </div>
      </Page>
    );
  }

  if (!connection) {
    return (
      <Page fit>
        <div className="min-h-0 flex-1 overflow-auto">
          <DetailLoadError
            error={connectionQuery.error}
            what="Connection"
            backTo="/connections"
            backLabel="Back to connections"
            onRetry={() => connectionQuery.refetch()}
          />
        </div>
      </Page>
    );
  }

  const phase = loadProgress?.phase;
  const isActive = connection.status === "active" || connection.status === "running";
  // Nothing reads a paused connection, so an open message says nothing about it.
  const stop = isActive ? stopsQuery.data?.get(connection.connection_id) : undefined;
  const { kind, label: healthLabel } = connectionHealth(connection.status, {
    stats,
    statsFailed,
    initialLoadFailed: phase === "failed",
    captureStopped: !!stop,
  });
  const isDraftOrInactive = connection.status === "draft" || connection.status === "inactive";
  const stateAction: HeaderAction = isActive
    ? { label: "Pause", icon: <Pause />, loading: pauseMutation.isPending, onSelect: () => pauseMutation.mutate() }
    : isDraftOrInactive
      ? { label: "Activate", icon: <Play />, primary: true, loading: activateMutation.isPending, onSelect: () => activateMutation.mutate() }
      : connection.status === "completed"
      ? { label: "Copy again", icon: <Play />, primary: true, loading: copyAgain.isPending, onSelect: () => copyAgain.mutate() }
      : { label: "Resume", icon: <Play />, primary: true, loading: resumeMutation.isPending, onSelect: () => resumeMutation.mutate() };

  // After a load that succeeded, the same request reads every table again.
  const loadedBefore = loadProgress?.phase === "completed";
  const loadLabel = loadedBefore ? "Load the tables again" : "Retry initial load";

  const actions: HeaderAction[] = [
    ...(connection.status === "completed" || isDraftOrInactive
      ? []
      : [{ label: loadLabel, icon: <RotateCcw />, loading: retryInitialLoadMutation.isPending, onSelect: () => setRetryOpen(true) }]),
    { label: "Edit", icon: <Pencil />, href: `/connections/${id}/edit` },
  ];
  const menu: HeaderAction[] = [
    ...(isActive
      ? [{ label: "Restart streaming", icon: <RefreshCw />, loading: restartMutation.isPending, onSelect: () => restartMutation.mutate() }]
      : []),
    { label: "Connection details", icon: <Info />, onSelect: () => setDrawer("details") },
    { label: "Delete", icon: <Trash2 />, destructive: true, onSelect: () => setDeleteOpen(true) },
  ];

  const loadErrorText = describeLoadError(loadProgress);

  const snapshotNote =
    loadProgress && phase === "completed"
      ? `Initial load completed: ${formatNumber(loadProgress.rows_written ?? 0)} rows written${
          loadProgress.duration_seconds != null ? ` in ${formatDuration(loadProgress.duration_seconds)}` : ""
        }`
      : phase === "n/a"
        ? "Changes only: no first load is recorded for this connection"
        : undefined;

  const worker = workers[0];
  const ofCopy = copyIssues(copy, { destination: (to) => navigate(`/destinations/${to}`), reloads: () => setDrawer("reloads") });
  const found = buildIssues({
    kind,
    isDraftOrInactive,
    phase,
    loadErrorText,
    stats,
    statsFailed,
    statsQuery,
    connectionQuery,
    loadStatusFailed,
    loadQuery,
    stopsQuery,
    worker,
    retryMsg,
    dismissRetry: () => setRetryMsg(null),
    retryAction: {
      label: "Retry initial load",
      loading: retryInitialLoadMutation.isPending,
      onClick: () => {
        setDrawer(null);
        setRetryOpen(true);
      },
    },
  });
  const issues = [...ofCopy.first, ...found, ...ofCopy.last];

  return (
    <Page fit>
      <DetailHeader
        title={connection.connection_name}
        meta={
          <>
            <StatusBadge kind={kind} label={healthLabel} pulse={isFlowing(kind)} className="shrink-0" />
            <span className="shrink-0 @max-[1060px]:hidden">
              <CopyableId value={connection.connection_id} label="connection ID" />
            </span>
          </>
        }
        actions={actions}
        stateAction={stateAction}
        menu={menu}
      />

      {holds.length > 0 ? <WaitingChanges connectionId={id!} holds={holds} /> : stop && <CaptureStopped alert={stop} className="shrink-0" />}

      <PipelinePosition
        captureStopped={!!stop}
        connection={connection}
        kind={kind}
        stats={stats}
        statsFailed={statsFailed}
        statsLoading={statsLoading}
        worker={worker}
        workersFailed={workersFailed}
        loadProgress={loadProgress}
        now={now}
        issues={issues}
        onDetails={() => setDrawer("issues")}
      />

      <Tabs value={tab} onValueChange={setTab} className="flex min-h-0 flex-1 flex-col gap-3">
        <TabsList className="shrink-0 [&>button]:h-9">
          <TabsTrigger value="overview">Overview</TabsTrigger>
          <TabsTrigger value="streams">Tables{streamsTotal > 0 ? ` (${streamsTotal})` : ""}</TabsTrigger>
          <TabsTrigger value="transforms">
            Transforms{streamTransforms.length > 0 ? ` (${streamTransforms.length})` : ""}
          </TabsTrigger>
          <TabsTrigger value="copy">Copy</TabsTrigger>
          <TabsTrigger value="schema-evolution">Schema evolution</TabsTrigger>
          <TabsTrigger value="checks">Table checks</TabsTrigger>
          <TabsTrigger value="commits">Commits</TabsTrigger>
          <TabsTrigger value="health">Health</TabsTrigger>
        </TabsList>

        <TabsContent value="overview" className={TAB_PANEL}>
          <OverviewTab
            kind={kind}
            streams={{
              data: detailedQuery.data,
              failed: transformsFailed,
              error: detailedQuery.error,
              retry: () => void detailedQuery.refetch(),
              retrying: detailedQuery.isFetching,
            }}
            total={streamsTotal}
            activity={activity}
            activityNote={activityNote}
            loadTables={firstLoad?.tables ?? []}
            loadProgress={loadProgress}
            events={{
              items: eventItems,
              failed: loadFailed(eventsQuery),
              error: eventsQuery.error,
              retry: () => void eventsQuery.refetch(),
              retrying: eventsQuery.isFetching,
            }}
            now={now}
            onOpenCommit={setCommit}
            onTab={setTab}
          />
        </TabsContent>

        <TabsContent value="streams" className={TAB_PANEL}>
          <StreamsTab
            connectionId={id!}
            kind={kind}
            streams={streams}
            total={streamsTotal}
            totalPages={streamsTotalPages}
            page={streamsPage}
            onPage={setStreamsPage}
            search={streamsSearch}
            onSearch={(v) => {
              setStreamsSearch(v);
              setStreamsPage(1);
            }}
            loading={streamsLoading}
            failed={streamsFailed || (streamsQuery.isError && streams.length === 0)}
            error={streamsQuery.error}
            onRetry={() => void streamsQuery.refetch()}
            activity={activity}
            activityNote={activityNote}
            now={now}
            onToggle={setStreamToggle}
          />
        </TabsContent>

        <TabsContent value="transforms" className={TAB_PANEL}>
          <TransformsTab
            connectionId={id!}
            rows={streamTransforms}
            query={detailedQuery}
            failed={transformsFailed}
            preview={<SavedStepsPreview connectionId={id!} streams={detailedStreams} toPostgres={isPostgresType(connection.destination?.connector_type)} />}
          />
        </TabsContent>

        <TabsContent value="copy" className={`${TAB_PANEL} overflow-auto`}>
          <CopyTab
            connectionId={id!}
            status={connection.status}
            sourceType={connection.source?.connector_type}
            wholeOnly={!!findConnector(types, "source", connection.source?.connector_type)}
            tableNames={new Map(detailedStreams.map((s) => [s.stream_id, [s.source_schema_name, s.source_table_name].filter(Boolean).join(".")]))}
          />
        </TabsContent>

        <TabsContent value="schema-evolution" className={TAB_PANEL}>
          <SchemaTab connectionId={id!} data={schemaChangesData} query={schemaQuery} failed={schemaFailed} />
        </TabsContent>

        <TabsContent value="checks" className={TAB_PANEL}>
          <TableChecksTab connectionId={id!} now={now} />
        </TabsContent>

        <TabsContent value="commits" className={TAB_PANEL}>
          <CommitsTab
            load={firstLoad}
            loading={runsQuery.isLoading && !runsFailed}
            failed={runsFailed}
            onRetry={() => void runsQuery.refetch()}
            retrying={runsQuery.isFetching}
            commits={activity?.commits ?? []}
            note={activityNote}
            onOpenCommit={setCommit}
          />
          <ReloadsBar reloads={copy?.reloads ?? []} />
        </TabsContent>

        <TabsContent value="health" className={TAB_PANEL}>
          <HealthTab
            activity={activity}
            activityNote={activityNote}
            workers={workers}
            workersFailed={workersFailed}
            now={now}
          />
        </TabsContent>
      </Tabs>

      <IssuesDrawer
        open={drawer === "issues"}
        onClose={() => setDrawer(null)}
        connectionId={id!}
        name={connection.connection_name}
        issues={issues}
        loadTables={firstLoad?.tables ?? []}
        loadFailed={phase === "failed" || !!stats?.initial_load_failed}
      />
      <ReloadsDrawer open={drawer === "reloads"} onClose={() => setDrawer(null)} reloads={copy?.reloads ?? []} />
      <DetailsDrawer
        open={drawer === "details"}
        onClose={() => setDrawer(null)}
        connectionId={id!}
        connection={connection}
        stats={stats}
        statsFailed={statsFailed}
        streamsLabel={streamsFailed ? "Unavailable" : `${streamsTotal} configured`}
        snapshotNote={snapshotNote}
      />

      <Drawer open={!!commit} onClose={() => setCommit(null)} title={commit ? `Commit #${commit.seq}` : ""}>
        {commit && <CommitDetail commit={commit} />}
      </Drawer>

      <ConfirmDialog
        open={!!streamToggle}
        onOpenChange={(open) => !open && setStreamToggle(null)}
        title={`${streamToggle?.isEnabled ? "Enable" : "Disable"} ${streamToggle?.name ?? "stream"}?`}
        description={
          streamToggle?.isEnabled
            ? "The connection is running: this table is copied again."
            : "The connection is running: this table is not copied until you enable it again."
        }
        confirmLabel={streamToggle?.isEnabled ? "Enable stream" : "Disable stream"}
        destructive={!streamToggle?.isEnabled}
        loading={toggleStreamMutation.isPending}
        onConfirm={async () => {
          if (!streamToggle) return;
          await toggleStreamMutation.mutateAsync({ streamId: streamToggle.streamId, isEnabled: streamToggle.isEnabled });
        }}
      />

      <ConfirmDialog
        open={retryOpen}
        onOpenChange={setRetryOpen}
        title={`${loadLabel}?`}
        description="Reads the tables from the source again and writes them to the destination. Where one capture worker loads the source, its other running connections are loaded again too."
        confirmLabel={loadLabel}
        destructive={false}
        loading={retryInitialLoadMutation.isPending}
        onConfirm={async () => {
          setRetryMsg(null);
          await retryInitialLoadMutation.mutateAsync();
        }}
      />

      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={`Delete ${connection.connection_name}?`}
        description="Stops copying and forgets how far this connection had read. Data already written to the destination stays intact."
        confirmLabel="Delete connection"
        destructive
        loading={deleteMutation.isPending}
        onConfirm={async () => {
          await deleteMutation.mutateAsync();
        }}
      />
    </Page>
  );
}
