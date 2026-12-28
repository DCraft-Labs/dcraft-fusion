import { useCallback, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useQuery, useQueries, useMutation, useQueryClient } from "@tanstack/react-query";
import { Cable, ChevronLeft, ChevronRight, Plus } from "lucide-react";
import { api, fetchAll } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { useCaptureStops } from "@/pages/connections/components/use-capture-stops";
import { connectionHealth } from "@/lib/status";
import { loadFailed } from "@/lib/query-client";
import { useAllConnections } from "@/hooks/use-connections";
import { StaleNotice } from "@/components/ui/error-state";
import { notify } from "@/lib/toast";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { DataTable } from "@/components/ui/data-table";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { EmptyState } from "@/components/ui/empty-state";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import { ConnectionRowActions } from "./list/ConnectionRowActions";
import { connectionColumns, type Connection, type ConnectionStats, type StatsById } from "./list/columns";
import type { DestinationRecord, SourceRecord } from "@/lib/records";

const PAGE_SIZE = 15;

export function ConnectionsPage() {
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState("all");
  const [sourceFilter, setSourceFilter] = useState("all");
  const [destFilter, setDestFilter] = useState("all");
  const [page, setPage] = useState(1);
  const [sort, setSort] = useState<{ id: string; desc: boolean } | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<Connection | null>(null);

  const connsQuery = useAllConnections<Connection>({ refetchInterval: 10000 });
  const connections = useMemo(() => connsQuery.data ?? [], [connsQuery.data]);
  const connsFailed = loadFailed(connsQuery);
  const isLoading = connsQuery.isLoading && !connsFailed;

  // Filter options only: if these fail the list still works, and the filter says so.
  const sourcesQuery = useQuery<SourceRecord[]>({
    queryKey: ["sources", "all"],
    queryFn: () => fetchAll("/sources", "sources"),
  });
  const sources = sourcesQuery.data ?? [];

  const destinationsQuery = useQuery<DestinationRecord[]>({
    queryKey: ["destinations", "all"],
    queryFn: () => fetchAll("/destinations", "destinations"),
  });
  const destinations = destinationsQuery.data ?? [];

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return connections.filter((conn) => {
      if (q) {
        const hay = `${conn.connection_name ?? ""} ${conn.source?.source_name ?? ""} ${conn.destination?.destination_name ?? ""}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      if (statusFilter !== "all" && conn.status !== statusFilter) return false;
      if (sourceFilter !== "all" && conn.source_id !== sourceFilter) return false;
      if (destFilter !== "all" && conn.destination_id !== destFilter) return false;
      return true;
    });
  }, [connections, search, statusFilter, sourceFilter, destFilter]);

  // Lag, events/hr and last sync are only fetched for the visible page, so those
  // columns are sortable only when everything fits on one page.
  const singlePage = filtered.length <= PAGE_SIZE;
  const liveSort = sort && ["events", "lag", "last_sync"].includes(sort.id);
  const activeSort = liveSort && !singlePage ? null : sort;

  // Sort the whole list here, before slicing out a page.
  const ordered = useMemo(() => {
    const key =
      activeSort?.id === "name"
        ? (c: Connection) => c.connection_name ?? ""
        : activeSort?.id === "status"
          ? (c: Connection) => c.status ?? ""
          : null;
    if (!key) return filtered;
    const dir = activeSort!.desc ? -1 : 1;
    return [...filtered].sort((a, b) => dir * key(a).localeCompare(key(b), undefined, { numeric: true, sensitivity: "base" }));
  }, [filtered, activeSort]);

  const totalPages = Math.max(1, Math.ceil(ordered.length / PAGE_SIZE));
  const safePage = Math.min(page, totalPages);
  const paginated = useMemo(
    () => ordered.slice((safePage - 1) * PAGE_SIZE, safePage * PAGE_SIZE),
    [ordered, safePage],
  );

  // Fetch live stats per visible row so Lag, Events/hr and Last sync show real values.
  const statsQueries = useQueries({
    queries: paginated.map((conn) => ({
      queryKey: ["connections", conn.connection_id, "stats"],
      queryFn: () => api.get<ConnectionStats>(`/connections/${conn.connection_id}/stats`).then((r) => r.data),
      refetchInterval: 15000,
      staleTime: 10000,
    })),
  });

  const statsById = useMemo(() => {
    const map: StatsById = new Map();
    paginated.forEach((conn, i) => {
      const q = statsQueries[i];
      const failed = !!q && (q.isError || loadFailed(q));
      map.set(conn.connection_id, {
        data: failed ? undefined : q?.data,
        isLoading: Boolean(q?.isLoading) && !failed,
        failed,
      });
    });
    return map;
  }, [paginated, statsQueries]);

  const { data: stops } = useCaptureStops();
  const healthOf = useCallback(
    (c: Connection) => {
      const entry = statsById.get(c.connection_id);
      return connectionHealth(c.status, { stats: entry?.data, statsFailed: entry?.failed, captureStopped: stops?.has(c.connection_id) });
    },
    [statsById, stops],
  );

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.delete(`/connections/${id}`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["connections"] });
      notify.success("Connection deleted");
    },
    onError: (err) => notify.error("Could not delete connection", { description: formatApiDetail(err) }),
  });

  const activeFilterCount =
    Number(search.trim().length > 0) +
    Number(statusFilter !== "all") +
    Number(sourceFilter !== "all") +
    Number(destFilter !== "all");

  const clearFilters = () => {
    setSearch("");
    setStatusFilter("all");
    setSourceFilter("all");
    setDestFilter("all");
    setPage(1);
  };

  const columns = useMemo(() => connectionColumns(statsById, healthOf, singlePage), [statsById, singlePage, healthOf]);

  const hasFiltersOrSearch = activeFilterCount > 0;

  return (
    <Page>
      <PageHeader
        title="Connections"
        actions={
          <Button asChild>
            <Link to="/connections/new">
              <Plus />
              New connection
            </Link>
          </Button>
        }
      />

      <FilterBar
        search={{
          value: search,
          onChange: (v) => {
            setSearch(v);
            setPage(1);
          },
          placeholder: "Search connections, sources, destinations",
        }}
        activeCount={activeFilterCount}
        onClear={clearFilters}
        resultLabel={
          connsQuery.data === undefined
            ? undefined
            : `${filtered.length} ${filtered.length === 1 ? "connection" : "connections"}`
        }
        filters={
          <>
            <FilterField label="Status">
              <Select
                value={statusFilter}
                onValueChange={(v) => {
                  setStatusFilter(v);
                  setPage(1);
                }}
              >
                <SelectTrigger>
                  <SelectValue placeholder="All statuses" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">All statuses</SelectItem>
                  <SelectItem value="active">Active</SelectItem>
                  <SelectItem value="paused">Paused</SelectItem>
                  <SelectItem value="completed">Completed</SelectItem>
                  <SelectItem value="draft">Draft</SelectItem>
                  <SelectItem value="inactive">Inactive</SelectItem>
                </SelectContent>
              </Select>
            </FilterField>

            <FilterField label="Source">
              <Select
                value={sourceFilter}
                onValueChange={(v) => {
                  setSourceFilter(v);
                  setPage(1);
                }}
              >
                <SelectTrigger>
                  <SelectValue placeholder="All sources" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">All sources</SelectItem>
                  {loadFailed(sourcesQuery) && (
                    <SelectItem value="unavailable" disabled>
                      Sources unavailable
                    </SelectItem>
                  )}
                  {sources.map((s) => (
                    <SelectItem key={s.source_id} value={s.source_id}>
                      {s.source_name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </FilterField>

            <FilterField label="Destination">
              <Select
                value={destFilter}
                onValueChange={(v) => {
                  setDestFilter(v);
                  setPage(1);
                }}
              >
                <SelectTrigger>
                  <SelectValue placeholder="All destinations" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">All destinations</SelectItem>
                  {loadFailed(destinationsQuery) && (
                    <SelectItem value="unavailable" disabled>
                      Destinations unavailable
                    </SelectItem>
                  )}
                  {destinations.map((d) => (
                    <SelectItem key={d.destination_id} value={d.destination_id}>
                      {d.destination_name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </FilterField>
          </>
        }
      />

      <StaleNotice queries={[connsQuery]} />

      <DataTable
        error={connsQuery.isError || connsFailed ? (connsQuery.error ?? true) : undefined}
        onRetry={() => connsQuery.refetch()}
        sort={activeSort}
        onSortChange={(next) => {
          setSort(next);
          setPage(1);
        }}
        data={paginated}
        columns={columns}
        rowKey={(c) => c.connection_id}
        rowHref={(c) => `/connections/${c.connection_id}`}
        rowActions={(c) => <ConnectionRowActions conn={c} onDelete={() => setDeleteTarget(c)} />}
        loading={isLoading}
        caption="Connections"
        mobileFacts={2}
        empty={
          hasFiltersOrSearch ? (
            <EmptyState
              variant="plain"
              icon={<Cable />}
              title="No matching connections"
              description="No connections match the current search or filters."
              action={
                <Button variant="outline" onClick={clearFilters}>
                  Clear filters
                </Button>
              }
            />
          ) : (
            <EmptyState
              variant="plain"
              icon={<Cable />}
              title="Connect a source to a destination"
              description="A connection copies the changes of a source into a destination."
              action={
                <Button asChild>
                  <Link to="/connections/new">
                    <Plus />
                    New connection
                  </Link>
                </Button>
              }
            />
          )
        }
      />

      {filtered.length > PAGE_SIZE && (
        <div className="flex flex-wrap items-center justify-between gap-2 text-ui text-muted-foreground">
          <span className="num">
            Showing {(safePage - 1) * PAGE_SIZE + 1}–{Math.min(safePage * PAGE_SIZE, filtered.length)} of{" "}
            {filtered.length}
          </span>
          <div className="flex items-center gap-1">
            <Button
              variant="outline"
              size="icon-sm"
              aria-label="Previous page"
              disabled={safePage === 1}
              onClick={() => setPage(safePage - 1)}
            >
              <ChevronLeft />
            </Button>
            <span className="num px-2 text-foreground">
              {safePage} / {totalPages}
            </span>
            <Button
              variant="outline"
              size="icon-sm"
              aria-label="Next page"
              disabled={safePage === totalPages}
              onClick={() => setPage(safePage + 1)}
            >
              <ChevronRight />
            </Button>
          </div>
        </div>
      )}

      <ConfirmDialog
        open={Boolean(deleteTarget)}
        onOpenChange={(open) => {
          if (!open) setDeleteTarget(null);
        }}
        title={`Delete ${deleteTarget?.connection_name ?? "connection"}?`}
        description="Stops copying and forgets how far this connection had read. Data already written to the destination stays intact."
        confirmLabel="Delete connection"
        destructive
        onConfirm={async () => {
          if (!deleteTarget) return;
          await deleteMutation.mutateAsync(deleteTarget.connection_id);
        }}
      />
    </Page>
  );
}
