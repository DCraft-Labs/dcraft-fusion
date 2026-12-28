import { useMemo, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Database, MoreHorizontal, Pencil, Plus, Radar, Trash2, Plug } from "lucide-react";
import { api, fetchAll } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { useAllConnections } from "@/hooks/use-connections";
import { ErrorState, StaleNotice } from "@/components/ui/error-state";
import { notify } from "@/lib/toast";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { EmptyState } from "@/components/ui/empty-state";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { connectorKind, CONNECTOR_LABEL } from "@/components/ui/connector-kind";
import { StatusBadge } from "@/components/ui/status-badge";
import { RelativeTime } from "@/components/ui/relative-time";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useCaptureStops } from "@/pages/connections/components/use-capture-stops";
import { addressOf, findConnector, useConnectTypes, type SystemRow } from "@/pages/connect/api";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { ReachabilityBadge, ResourceStatusBadge } from "@/pages/connectors/components/StatusChips";
import { connectionsForSource, reachability, type ConnectionRow } from "@/pages/connectors/components/connector-meta";

interface SourceRow extends SystemRow {
  source_id: string;
  source_name: string;
  host?: string | null;
  port?: number | null;
  database_name?: string | null;
  status?: string;
  connector_definition_name?: string;
  connector_definition_type?: string;
  connection_test_status?: string | null;
  connection_test_at?: string | null;
  created_at?: string;
}

const STATUS_OPTIONS = [
  ["active", "Active"],
  ["draft", "Draft"],
  ["inactive", "Inactive"],
  ["unreachable", "Unreachable"],
] as const;

export function SourcesPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState("all");
  const [typeFilter, setTypeFilter] = useState("all");
  const [toDelete, setToDelete] = useState<SourceRow | null>(null);

  const sourcesQuery = useQuery<SourceRow[]>({
    queryKey: ["sources", "all"],
    queryFn: () => fetchAll("/sources", "sources"),
  });
  const { data: sources } = sourcesQuery;
  const failed = loadFailed(sourcesQuery) || (sourcesQuery.isError && !sources?.length);
  const isLoading = sourcesQuery.isLoading && !failed;

  const { data: types } = useConnectTypes();
  const connsQuery = useAllConnections<ConnectionRow>();
  const { data: connections } = connsQuery;
  const connsUnavailable = loadFailed(connsQuery);

  const testMutation = useMutation({
    mutationFn: (s: SourceRow) => api.post(`/sources/${s.source_id}/test-connection`).then((r) => ({ s, data: r.data })),
    onSuccess: ({ s, data }) => {
      queryClient.invalidateQueries({ queryKey: ["sources"] });
      if (data?.status === "success") notify.success(`${s.source_name} is reachable`);
      else notify.error(`${s.source_name} is unreachable`, { description: data?.message ?? data?.error_details ?? data?.error });
    },
    onError: (err, s) => notify.error(`Could not test ${s.source_name}`, { description: formatApiDetail(err) }),
  });

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.delete(`/sources/${id}`),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["sources"] }),
  });

  const discoverMutation = useMutation({
    mutationFn: (s: SourceRow) => api.post(`/sources/${s.source_id}/discover-schemas`).then(() => s),
    onSuccess: (s) => {
      queryClient.invalidateQueries({ queryKey: ["sources"] });
      notify.success(`Schemas discovered for ${s.source_name}`);
    },
    onError: (err, s) => notify.error(`Discovery failed for ${s.source_name}`, { description: formatApiDetail(err) }),
  });

  const typeOptions = useMemo(() => {
    const seen = new Map<string, string>();
    (sources ?? []).forEach((s) => {
      const t = s.connector_definition_type;
      if (t && !seen.has(t)) seen.set(t, s.connector_definition_name ?? CONNECTOR_LABEL[connectorKind(t)]);
    });
    return [...seen.entries()];
  }, [sources]);

  const connectionCount = useMemo(() => {
    const counts = new Map<string, number>();
    (sources ?? []).forEach((s) => counts.set(s.source_id, connectionsForSource(connections ?? [], s.source_id).length));
    return counts;
  }, [sources, connections]);

  const filtered = useMemo(
    () =>
      (sources ?? []).filter((s) => {
        if (search && !s.source_name.toLowerCase().includes(search.toLowerCase())) return false;
        if (statusFilter === "unreachable" ? reachability(s.connection_test_status) !== "unreachable" : statusFilter !== "all" && s.status !== statusFilter) return false;
        if (typeFilter !== "all" && s.connector_definition_type !== typeFilter) return false;
        return true;
      }),
    [sources, search, statusFilter, typeFilter],
  );

  const { data: stops } = useCaptureStops();
  const isStopped = (s: SourceRow) =>
    connectionsForSource(connections ?? [], s.source_id).some((c) => c.status === "active" && stops?.has(c.connection_id));

  const activeFilters = Number(statusFilter !== "all") + Number(typeFilter !== "all") + Number(!!search);
  const clearFilters = () => {
    setStatusFilter("all");
    setTypeFilter("all");
    setSearch("");
  };
  const noSources = !isLoading && !failed && (sources?.length ?? 0) === 0;

  const columns: DataTableColumn<SourceRow>[] = [
    {
      id: "name",
      header: "Name",
      cell: (s) => (
        <span className="flex min-w-0 items-center gap-2.5">
          <SystemIcon type={s.connector_definition_type} category="source" />
          <span className="min-w-0">
            <span className="block truncate font-medium">{s.source_name}</span>
            <span className="block truncate text-xs text-muted-foreground">
              {s.connector_definition_name ?? CONNECTOR_LABEL[connectorKind(s.connector_definition_type)]}
            </span>
          </span>
        </span>
      ),
      sortable: true,
      sortValue: (s) => s.source_name.toLowerCase(),
      mobile: "primary",
    },
    {
      id: "endpoint",
      header: "Endpoint",
      cell: (s) => {
        const address = addressOf(s, findConnector(types, "source", s.connector_definition_type));
        if (address) return <span className="block max-w-[26ch] truncate font-mono text-xs" title={address}>{address}</span>;
        return s.host ? (
          <span className="block max-w-[26ch] truncate font-mono text-xs" title={`${s.host}${s.port ? `:${s.port}` : ""}${s.database_name ? `/${s.database_name}` : ""}`}>
            {s.host}
            {s.port ? `:${s.port}` : ""}
            {s.database_name ? <span className="text-muted-foreground">/{s.database_name}</span> : null}
          </span>
        ) : (
          <span className="text-faint">Not set</span>
        );
      },
      hideBelow: "lg",
      mobile: "secondary",
      mobileLabel: "Endpoint",
    },
    {
      id: "reach",
      header: "Reachability",
      cell: (s) => <ReachabilityBadge status={s.connection_test_status} at={s.connection_test_at} />,
      sortable: true,
      sortValue: (s) => s.connection_test_status ?? "",
      mobile: "secondary",
      mobileLabel: "Last test",
      hideBelow: "lg",
    },
    {
      id: "connections",
      header: "Connections",
      numeric: true,
      cell: (s) => (connections ? (connectionCount.get(s.source_id) ?? 0) : connsUnavailable ? "Unavailable" : "…"),
      sortable: true,
      sortValue: (s) => connectionCount.get(s.source_id) ?? 0,
      mobile: "secondary",
      mobileLabel: "Connections",
      width: "120px",
    },
    {
      id: "created",
      header: "Created",
      cell: (s) => <RelativeTime date={s.created_at} />,
      sortable: true,
      sortValue: (s) => (s.created_at ? new Date(s.created_at).getTime() : 0),
      hideBelow: "xl",
      mobile: "hidden",
    },
    {
      id: "status",
      header: "Status",
      cell: (s) =>
        isStopped(s) ? (
          <StatusBadge kind="failed" label="Copying stopped" variant="dot" size="sm" />
        ) : (
          <ResourceStatusBadge status={s.status} variant="dot" size="sm" />
        ),
      sortable: true,
      sortValue: (s) => s.status ?? "",
      mobile: "status",
      width: "150px",
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Sources"
        description="Systems that changes are captured from."
        actions={
          <Button asChild>
            <Link to="/sources/new">
              <Plus />
              New source
            </Link>
          </Button>
        }
      />

      <StaleNotice queries={[sourcesQuery, connsQuery]} />

      {failed ? (
        <ErrorState
          title="Couldn't load sources"
          error={sourcesQuery.error}
          onRetry={() => sourcesQuery.refetch()}
          retrying={sourcesQuery.isFetching}
        />
      ) : noSources ? (
        <EmptyState
          icon={<Database />}
          title="No sources yet"
          description="A source is a system Fusion reads changes from. Add one, test that it is reachable, and discover its tables before building a connection."
          action={
            <Button asChild>
              <Link to="/sources/new">
                <Plus />
                Create a source
              </Link>
            </Button>
          }
        />
      ) : (
        <div className="space-y-4">
          <FilterBar
            search={{ value: search, onChange: setSearch, placeholder: "Search sources" }}
            activeCount={activeFilters}
            onClear={clearFilters}
            resultLabel={isLoading ? undefined : `${filtered.length} ${filtered.length === 1 ? "source" : "sources"}`}
            filters={
              <>
                <FilterField label="Status">
                  <Select value={statusFilter} onValueChange={setStatusFilter}>
                    <SelectTrigger className="w-full md:w-36">
                      <SelectValue placeholder="Status" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="all">All statuses</SelectItem>
                      {STATUS_OPTIONS.map(([v, l]) => (
                        <SelectItem key={v} value={v}>
                          {l}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </FilterField>
                <FilterField label="Type">
                  <Select value={typeFilter} onValueChange={setTypeFilter}>
                    <SelectTrigger className="w-full md:w-44">
                      <SelectValue placeholder="Type" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="all">All types</SelectItem>
                      {typeOptions.map(([v, l]) => (
                        <SelectItem key={v} value={v}>
                          {l}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </FilterField>
              </>
            }
          />
          <DataTable
            caption="Sources"
            data={filtered}
            columns={columns}
            rowKey={(s) => s.source_id}
            rowHref={(s) => `/sources/${s.source_id}`}
            loading={isLoading}
            defaultSort={{ id: "name" }}
            rowActions={(s) => (
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${s.source_name}`}>
                    <MoreHorizontal />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent>
                  <DropdownMenuItem onSelect={() => testMutation.mutate(s)}>
                    <Plug />
                    Test connection
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => discoverMutation.mutate(s)}>
                    <Radar />
                    Discover tables
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => navigate(`/sources/${s.source_id}/edit`)}>
                    <Pencil />
                    Edit
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem destructive onSelect={() => setToDelete(s)}>
                    <Trash2 />
                    Delete
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            )}
            empty={
              <EmptyState
                variant="plain"
                icon={<Database />}
                title="No sources match"
                description="Nothing matches the current search and filters."
                action={
                  <Button variant="outline" size="sm" onClick={clearFilters}>
                    Clear filters
                  </Button>
                }
              />
            }
          />
        </div>
      )}

      <ConfirmDialog
        open={!!toDelete}
        onOpenChange={(o) => !o && setToDelete(null)}
        title={`Delete ${toDelete?.source_name ?? "source"}?`}
        description={
          toDelete && !connections
            ? "Couldn't check which connections use this source. If any do, deleting it can stop their copying."
            : toDelete && (connectionCount.get(toDelete.source_id) ?? 0) > 0
            ? `${connectionCount.get(toDelete.source_id)} connection(s) use this source. Deleting it can stop their copying.`
            : "This removes the source and its discovered schema. It cannot be undone."
        }
        confirmLabel="Delete source"
        onConfirm={async () => {
          if (!toDelete) return;
          try {
            await deleteMutation.mutateAsync(toDelete.source_id);
            notify.success(`Deleted ${toDelete.source_name}`);
          } catch (err) {
            notify.error("Could not delete source", { description: formatApiDetail(err) });
            throw err;
          }
        }}
      />
    </Page>
  );
}
