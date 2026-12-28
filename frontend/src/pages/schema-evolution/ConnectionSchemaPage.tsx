import { useMemo } from "react";
import { Link, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { ArrowUpRight, GitBranch, Table2 } from "lucide-react";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { DetailLoadError, ErrorState, StaleNotice } from "@/components/ui/error-state";
import { Skeleton, SkeletonText } from "@/components/ui/skeleton";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CopyableId } from "@/components/ui/copyable-id";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { StatusBadge } from "@/components/ui/status-badge";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { humanizeStatus, statusKind } from "@/lib/status";
import { SchemaTimeline, type SchemaChangeEvent } from "./components/SchemaTimeline";

interface ConnectionDetail {
  connection_id: string;
  connection_name: string;
  status: string;
  source_id: string;
  streams?: Array<{
    stream_id: string;
    source_schema_name?: string | null;
    source_table_name?: string | null;
    stream_name?: string | null;
  }>;
}

interface DiscoveredColumn {
  column_name: string;
  data_type: string;
  is_nullable?: boolean;
  is_primary_key?: boolean;
  is_json_candidate?: boolean;
  default_value?: string | null;
}

interface DiscoveredTable {
  table_name: string;
  schema_name: string;
  columns: DiscoveredColumn[];
}

interface FlatColumnRow extends DiscoveredColumn {
  id: string;
  table: string;
}

export function ConnectionSchemaPage() {
  const { connectionId } = useParams<{ connectionId: string }>();
  const connQuery = useQuery<ConnectionDetail>({
    queryKey: ["connections", connectionId],
    queryFn: () => api.get(`/connections/${connectionId}`).then((r) => r.data),
    enabled: !!connectionId,
  });
  const conn = connQuery.data;

  const streamTables = useMemo(
    () => new Set((conn?.streams ?? []).map((s) => (s.source_table_name ?? s.stream_name ?? "").toLowerCase()).filter(Boolean)),
    [conn],
  );

  const discoveredQuery = useQuery<{ tables: DiscoveredTable[] }>({
    queryKey: ["sources", conn?.source_id, "schemas", "for-connection"],
    queryFn: () => api.get(`/sources/${conn!.source_id}/schemas`, { params: { page_size: 200 } }).then((r) => r.data),
    enabled: !!conn?.source_id,
  });
  const discovered = discoveredQuery.data;
  const schemaFailed = loadFailed(discoveredQuery);
  const schemaLoading = discoveredQuery.isLoading && !schemaFailed;

  const changesQuery = useQuery<SchemaChangeEvent[]>({
    queryKey: ["schema-evolution", connectionId, "changes"],
    queryFn: () =>
      api.get(`/schema-evolution/connections/${connectionId}/schema-changes`).then((r) => r.data?.schema_changes ?? []),
    enabled: !!connectionId,
  });
  const changes = changesQuery.data ?? [];
  const changesFailed = loadFailed(changesQuery);

  const currentColumns: FlatColumnRow[] = useMemo(() => {
    const tables = discovered?.tables ?? [];
    const matching = streamTables.size > 0 ? tables.filter((t) => streamTables.has(t.table_name.toLowerCase())) : tables;
    const rows: FlatColumnRow[] = [];
    for (const t of matching) {
      const label = t.schema_name ? `${t.schema_name}.${t.table_name}` : t.table_name;
      for (const col of t.columns ?? []) {
        rows.push({
          ...col,
          id: `${label}.${col.column_name}`,
          table: label,
        });
      }
    }
    return rows;
  }, [discovered, streamTables]);

  const columnTableColumns: DataTableColumn<FlatColumnRow>[] = [
    {
      id: "column",
      header: "Column",
      mobile: "primary",
      mono: true,
      sortable: true,
      sortValue: (c) => c.column_name,
      cell: (c) => (
        <span className="inline-flex items-center gap-2">
          <span className="font-mono text-xs font-medium text-foreground">{c.column_name}</span>
          {c.is_primary_key && <Badge variant="mono">PK</Badge>}
          {/* the flag also covers text columns that may hold JSON: only the type says it */}
          {c.is_json_candidate && /json/i.test(c.data_type ?? "") && <Badge variant="secondary">JSON</Badge>}
        </span>
      ),
    },
    {
      id: "table",
      header: "Table",
      mono: true,
      sortable: true,
      sortValue: (c) => c.table,
      cell: (c) => <span className="text-muted-foreground">{c.table}</span>,
    },
    {
      id: "type",
      header: "Type",
      mobile: "status",
      sortable: true,
      sortValue: (c) => c.data_type,
      cell: (c) => <Badge variant="mono">{c.data_type}</Badge>,
    },
    {
      id: "nullable",
      header: "Nullable",
      hideBelow: "lg",
      cell: (c) => <span className="text-muted-foreground">{c.is_nullable === false ? "NOT NULL" : "Nullable"}</span>,
    },
  ];

  if (!conn) {
    return (
      <Page>
        {connQuery.isLoading ? (
          <Skeleton className="h-40 w-full" />
        ) : (
          <DetailLoadError
            error={connQuery.error}
            what="Connection"
            backTo="/schema-evolution"
            backLabel="Back to schema evolution"
            onRetry={() => connQuery.refetch()}
          />
        )}
      </Page>
    );
  }

  return (
    <Page>
      <PageHeader
        back={{ to: "/schema-evolution", label: "Schema evolution" }}
        title={conn.connection_name}
        meta={
          <>
            {conn.status && <StatusBadge kind={statusKind(conn.status)} label={humanizeStatus(conn.status)} />}
            {connectionId && <CopyableId value={connectionId} label="connection ID" />}
          </>
        }
        actions={
          connectionId && (
            <Button variant="outline" size="sm" asChild>
              <Link to={`/connections/${connectionId}`}>
                Connection details
                <ArrowUpRight />
              </Link>
            </Button>
          )
        }
      />

      <StaleNotice queries={[discoveredQuery, changesQuery]} />

      <Tabs defaultValue="current">
        <TabsList>
          <TabsTrigger value="current">Current schema{discovered ? ` (${currentColumns.length})` : ""}</TabsTrigger>
          <TabsTrigger value="changes">Change timeline{changesQuery.data ? ` (${changes.length})` : ""}</TabsTrigger>
        </TabsList>

        <TabsContent value="current">
          <DataTable
            data={currentColumns}
            columns={columnTableColumns}
            rowKey={(c) => c.id}
            loading={schemaLoading}
            error={schemaFailed ? (discoveredQuery.error ?? true) : undefined}
            onRetry={() => discoveredQuery.refetch()}
            caption="Current source schema"
            empty={
              <EmptyState
                variant="plain"
                icon={<Table2 />}
                title="No discovered columns yet"
                description="Run schema discovery on this connection's source to inspect its current table columns here."
              />
            }
          />
        </TabsContent>

        <TabsContent value="changes">
          {changesFailed ? (
            <ErrorState
              title="Couldn't load schema changes"
              error={changesQuery.error}
              onRetry={() => changesQuery.refetch()}
              retrying={changesQuery.isFetching}
            />
          ) : changesQuery.data === undefined ? (
            <SkeletonText lines={4} />
          ) : changes.length === 0 ? (
            <EmptyState
              icon={<GitBranch />}
              title="No schema changes recorded"
              description="Column additions, removals, and type changes detected on this connection will appear here in chronological order."
            />
          ) : (
            <SchemaTimeline events={changes} />
          )}
        </TabsContent>

      </Tabs>

    </Page>
  );
}
