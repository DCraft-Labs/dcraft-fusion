import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Plug } from "lucide-react";
import { fetchAll } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { ErrorState, StaleNotice } from "@/components/ui/error-state";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { EmptyState } from "@/components/ui/empty-state";
import { SystemIcon } from "@/pages/connect/SystemIcon";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";

interface ConnectorRow {
  connector_id: string;
  connector_name: string;
  connector_type: string;
  category: "source" | "destination";
  latest_version?: string;
  usage_count?: number;
  is_active?: boolean;
}

export function ConnectorsPage() {
  const [category, setCategory] = useState<"all" | "source" | "destination">("all");
  const [search, setSearch] = useState("");

  const listQuery = useQuery<ConnectorRow[]>({
    queryKey: ["connector-definitions", "all"],
    queryFn: () => fetchAll("/connector-definitions", "connectors"),
  });
  const connectors = useMemo(() => listQuery.data ?? [], [listQuery.data]);
  const failed = loadFailed(listQuery);
  const isLoading = listQuery.isLoading && !failed;

  const filtered = useMemo(
    () =>
      connectors.filter((c) => {
        if (category !== "all" && c.category !== category) return false;
        if (search && !c.connector_name.toLowerCase().includes(search.toLowerCase()) && !c.connector_type.toLowerCase().includes(search.toLowerCase())) {
          return false;
        }
        return true;
      }),
    [connectors, category, search],
  );

  const columns: DataTableColumn<ConnectorRow>[] = [
    {
      id: "name",
      header: "Connector",
      cell: (c) => (
        <span className="flex min-w-0 items-center gap-2.5">
          <SystemIcon type={c.connector_type} category={c.category} />
          <span className="min-w-0">
            <span className="block truncate font-medium">{c.connector_name}</span>
            <span className="block truncate font-mono text-xs text-muted-foreground">{c.connector_type}</span>
          </span>
        </span>
      ),
      sortable: true,
      sortValue: (c) => c.connector_name.toLowerCase(),
      mobile: "primary",
    },
    {
      id: "category",
      header: "Category",
      cell: (c) => <Badge variant="outline">{c.category === "source" ? "Source" : "Destination"}</Badge>,
      sortable: true,
      sortValue: (c) => c.category,
      mobile: "status",
      width: "120px",
    },
    {
      id: "version",
      header: "Version",
      cell: (c) => (c.latest_version ? `v${c.latest_version}` : "—"),
      mono: true,
      hideBelow: "lg",
      mobile: "secondary",
      mobileLabel: "Version",
      width: "100px",
    },
    {
      id: "usage",
      header: "In use",
      numeric: true,
      cell: (c) => c.usage_count ?? 0,
      sortable: true,
      sortValue: (c) => c.usage_count ?? 0,
      mobile: "secondary",
      mobileLabel: "In use",
      width: "90px",
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Connectors"
        description="The databases you can copy from and the places you can copy to. They come with each release."
      />

      <StaleNotice queries={[listQuery]} />

      {failed || (listQuery.isError && connectors.length === 0) ? (
        <ErrorState
          title="Couldn't load connectors"
          error={listQuery.error}
          onRetry={() => listQuery.refetch()}
          retrying={listQuery.isFetching}
        />
      ) : !isLoading && connectors.length === 0 ? (
        <EmptyState
          icon={<Plug />}
          title="No connectors installed"
          description="The connector list is created when the platform is installed. Ask your administrator to run the seed step."
        />
      ) : (
        <div className="space-y-4">
          <FilterBar
            search={{ value: search, onChange: setSearch, placeholder: "Search connectors" }}
            activeCount={Number(category !== "all")}
            onClear={() => {
              setCategory("all");
              setSearch("");
            }}
            resultLabel={isLoading ? undefined : `${filtered.length} ${filtered.length === 1 ? "connector" : "connectors"}`}
            filters={
              <FilterField label="Category">
                <Select value={category} onValueChange={(v) => setCategory(v as "all" | "source" | "destination")}>
                  <SelectTrigger className="w-full md:w-40">
                    <SelectValue placeholder="Category" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all">All categories</SelectItem>
                    <SelectItem value="source">Sources</SelectItem>
                    <SelectItem value="destination">Destinations</SelectItem>
                  </SelectContent>
                </Select>
              </FilterField>
            }
          />
          <DataTable
            caption="Connectors"
            data={filtered}
            columns={columns}
            rowKey={(c) => c.connector_id}
            rowHref={(c) => `/connectors/${c.connector_id}`}
            loading={isLoading}
            defaultSort={{ id: "name" }}
            empty={
              <EmptyState
                variant="plain"
                icon={<Plug />}
                title="No connectors match"
                description="Nothing matches the current search and filter."
                action={
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => {
                      setCategory("all");
                      setSearch("");
                    }}
                  >
                    Clear filters
                  </Button>
                }
              />
            }
          />
        </div>
      )}

    </Page>
  );
}
