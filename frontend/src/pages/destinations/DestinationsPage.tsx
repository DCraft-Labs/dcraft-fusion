import { useMemo, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { HardDrive, MoreHorizontal, Pencil, Plug, Plus, Trash2 } from "lucide-react";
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
import { RelativeTime } from "@/components/ui/relative-time";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { addressOf, findConnector, testDestination, useConnectTypes, type Connector } from "@/pages/connect/api";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { ReachabilityBadge, ResourceStatusBadge } from "@/pages/connectors/components/StatusChips";
import { connectionsForDestination, reachability, readsHistoryOnly, type ConnectionRow } from "@/pages/connectors/components/connector-meta";

interface DestinationRow {
  destination_id: string;
  destination_name: string;
  host?: string | null;
  port?: number | null;
  database_name?: string | null;
  status?: string;
  connection_config?: Record<string, unknown> | null;
  config?: Record<string, unknown> | null;
  connector_definition?: { connector_type?: string; connector_name?: string } | null;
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

function destinationEndpoint(d: DestinationRow, types?: Connector[]): string | null {
  const address = addressOf(d, findConnector(types, "destination", d.connector_definition?.connector_type));
  if (address) return address;
  if (d.host) return `${d.host}${d.port ? `:${d.port}` : ""}${d.database_name ? `/${d.database_name}` : ""}`;
  const cfg = (d.connection_config ?? d.config ?? {}) as Record<string, string | undefined>;
  return cfg.warehouse || cfg.nessie_uri || cfg.catalog_uri || cfg.hive_uri || cfg.s3_endpoint || null;
}

export function DestinationsPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState("all");
  const [typeFilter, setTypeFilter] = useState("all");
  const [toDelete, setToDelete] = useState<DestinationRow | null>(null);

  const destinationsQuery = useQuery<DestinationRow[]>({
    queryKey: ["destinations", "all"],
    queryFn: () => fetchAll("/destinations", "destinations"),
    select: (all) => all.filter((x) => !readsHistoryOnly(x)),
  });
  const { data: destinations } = destinationsQuery;
  const failed = loadFailed(destinationsQuery) || (destinationsQuery.isError && !destinations?.length);
  const isLoading = destinationsQuery.isLoading && !failed;

  const { data: types } = useConnectTypes();
  const connsQuery = useAllConnections<ConnectionRow>();
  const { data: connections } = connsQuery;
  const connsUnavailable = loadFailed(connsQuery);

  const testMutation = useMutation({
    mutationFn: (d: DestinationRow) => testDestination(d.destination_id, d).then((data) => ({ d, data })),
    onSuccess: ({ d, data }) => {
      queryClient.invalidateQueries({ queryKey: ["destinations"] });
      if (data?.status === "success") notify.success(`${d.destination_name} is reachable`);
      else notify.error(`${d.destination_name} is unreachable`, { description: data?.message ?? data?.error_details ?? data?.error });
    },
    onError: (err, d) => notify.error(`Could not test ${d.destination_name}`, { description: formatApiDetail(err) }),
  });

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.delete(`/destinations/${id}`),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["destinations"] }),
  });

  const typeOptions = useMemo(() => {
    const seen = new Map<string, string>();
    (destinations ?? []).forEach((d) => {
      const t = d.connector_definition?.connector_type;
      if (t && !seen.has(t)) seen.set(t, d.connector_definition?.connector_name ?? CONNECTOR_LABEL[connectorKind(t)]);
    });
    return [...seen.entries()];
  }, [destinations]);

  const connectionCount = useMemo(() => {
    const counts = new Map<string, number>();
    (destinations ?? []).forEach((d) => counts.set(d.destination_id, connectionsForDestination(connections ?? [], d.destination_id).length));
    return counts;
  }, [destinations, connections]);

  const filtered = useMemo(
    () =>
      (destinations ?? []).filter((d) => {
        if (search && !d.destination_name.toLowerCase().includes(search.toLowerCase())) return false;
        if (statusFilter === "unreachable" ? reachability(d.connection_test_status) !== "unreachable" : statusFilter !== "all" && d.status !== statusFilter) return false;
        if (typeFilter !== "all" && d.connector_definition?.connector_type !== typeFilter) return false;
        return true;
      }),
    [destinations, search, statusFilter, typeFilter],
  );

  const activeFilters = Number(statusFilter !== "all") + Number(typeFilter !== "all") + Number(!!search);
  const clearFilters = () => {
    setStatusFilter("all");
    setTypeFilter("all");
    setSearch("");
  };
  const noDestinations = !isLoading && !failed && (destinations?.length ?? 0) === 0;

  const columns: DataTableColumn<DestinationRow>[] = [
    {
      id: "name",
      header: "Name",
      cell: (d) => {
        const t = d.connector_definition?.connector_type;
        return (
          <span className="flex min-w-0 items-center gap-2.5">
            <SystemIcon type={t} category="destination" />
            <span className="min-w-0">
              <span className="block truncate font-medium">{d.destination_name}</span>
              <span className="block truncate text-xs text-muted-foreground">
                {findConnector(types, "destination", t)?.name ?? d.connector_definition?.connector_name ?? CONNECTOR_LABEL[connectorKind(t)]}
              </span>
            </span>
          </span>
        );
      },
      sortable: true,
      sortValue: (d) => d.destination_name.toLowerCase(),
      mobile: "primary",
    },
    {
      id: "endpoint",
      header: "Target",
      cell: (d) => {
        const ep = destinationEndpoint(d, types);
        return ep ? (
          <span className="block max-w-[30ch] truncate font-mono text-xs" title={ep}>
            {ep}
          </span>
        ) : (
          <span className="text-faint">Not set</span>
        );
      },
      hideBelow: "lg",
      mobile: "secondary",
      mobileLabel: "Target",
    },
    {
      id: "reach",
      header: "Reachability",
      cell: (d) => <ReachabilityBadge status={d.connection_test_status} at={d.connection_test_at} />,
      sortable: true,
      sortValue: (d) => d.connection_test_status ?? "",
      hideBelow: "lg",
      mobile: "secondary",
      mobileLabel: "Last test",
    },
    {
      id: "connections",
      header: "Connections",
      numeric: true,
      cell: (d) => (connections ? (connectionCount.get(d.destination_id) ?? 0) : connsUnavailable ? "Unavailable" : "…"),
      sortable: true,
      sortValue: (d) => connectionCount.get(d.destination_id) ?? 0,
      mobile: "secondary",
      mobileLabel: "Connections",
      width: "120px",
    },
    {
      id: "created",
      header: "Created",
      cell: (d) => <RelativeTime date={d.created_at} />,
      sortable: true,
      sortValue: (d) => (d.created_at ? new Date(d.created_at).getTime() : 0),
      hideBelow: "xl",
      mobile: "hidden",
    },
    {
      id: "status",
      header: "Status",
      cell: (d) => <ResourceStatusBadge status={d.status} variant="dot" size="sm" />,
      sortable: true,
      sortValue: (d) => d.status ?? "",
      mobile: "status",
      width: "110px",
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Destinations"
        description="Warehouses, lakes and databases that receive a copy."
        actions={
          <Button asChild>
            <Link to="/destinations/new">
              <Plus />
              New destination
            </Link>
          </Button>
        }
      />

      <StaleNotice queries={[destinationsQuery, connsQuery]} />

      {failed ? (
        <ErrorState
          title="Couldn't load destinations"
          error={destinationsQuery.error}
          onRetry={() => destinationsQuery.refetch()}
          retrying={destinationsQuery.isFetching}
        />
      ) : noDestinations ? (
        <EmptyState
          icon={<HardDrive />}
          title="No destinations yet"
          description="A destination is where the copy goes — for example an Iceberg warehouse or PostgreSQL database. Add one and verify write access before creating a connection."
          action={
            <Button asChild>
              <Link to="/destinations/new">
                <Plus />
                Create a destination
              </Link>
            </Button>
          }
        />
      ) : (
        <div className="space-y-4">
          <FilterBar
            search={{ value: search, onChange: setSearch, placeholder: "Search destinations" }}
            activeCount={activeFilters}
            onClear={clearFilters}
            resultLabel={isLoading ? undefined : `${filtered.length} ${filtered.length === 1 ? "destination" : "destinations"}`}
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
            caption="Destinations"
            data={filtered}
            columns={columns}
            rowKey={(d) => d.destination_id}
            rowHref={(d) => `/destinations/${d.destination_id}`}
            loading={isLoading}
            defaultSort={{ id: "name" }}
            rowActions={(d) => (
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${d.destination_name}`}>
                    <MoreHorizontal />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent>
                  <DropdownMenuItem onSelect={() => testMutation.mutate(d)}>
                    <Plug />
                    Test connection
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => navigate(`/destinations/${d.destination_id}/edit`)}>
                    <Pencil />
                    Edit
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem destructive onSelect={() => setToDelete(d)}>
                    <Trash2 />
                    Delete
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            )}
            empty={
              <EmptyState
                variant="plain"
                icon={<HardDrive />}
                title="No destinations match"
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
        title={`Delete ${toDelete?.destination_name ?? "destination"}?`}
        description={
          toDelete && !connections
            ? "Couldn't check which connections write to this destination. If any do, deleting it can stop their copying."
            : toDelete && (connectionCount.get(toDelete.destination_id) ?? 0) > 0
            ? `${connectionCount.get(toDelete.destination_id)} connection(s) write to this destination. Deleting it can stop their copying.`
            : "This removes the destination configuration. Data already written to it stays."
        }
        confirmLabel="Delete destination"
        onConfirm={async () => {
          if (!toDelete) return;
          try {
            await deleteMutation.mutateAsync(toDelete.destination_id);
            notify.success(`Deleted ${toDelete.destination_name}`);
          } catch (err) {
            notify.error("Could not delete destination", { description: formatApiDetail(err) });
            throw err;
          }
        }}
      />
    </Page>
  );
}
