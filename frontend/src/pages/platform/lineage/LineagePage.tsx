import { useState } from "react";
import { Download, Waypoints } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useCan } from "../api";
import { downloadFile } from "../components/download";
import { ColumnSearch } from "./ColumnSearch";
import { KNOWN, useTables, type TableLine } from "./api";
import { OwnerDialog } from "./OwnerDialog";
import { UntaggedTable } from "./UntaggedTable";
import { formatExact } from "@/lib/relative";

const when = formatExact;

export function LineagePage() {
  const [params, setParams] = useSearchParams();
  const tab = params.get("tab") ?? "tables";
  const at = params.get("at") ?? undefined;
  const [typed, setTyped] = useState("");
  const [naming, setNaming] = useState<TableLine | null>(null);
  const canWrite = useCan("platform:write");
  const tables = useTables(at);
  const go = (next: Record<string, string | undefined>) => {
    const all = { tab: tab === "tables" ? undefined : tab, at, ...next };
    setParams(Object.fromEntries(Object.entries(all).filter((e): e is [string, string] => !!e[1])), { replace: true });
  };

  const columns: DataTableColumn<TableLine>[] = [
    {
      id: "table",
      header: "Table",
      mobile: "primary",
      sortable: true,
      sortValue: (t) => t.table_ref,
      cell: (t) => <Link to={`/lineage/${t.stream_id}${at ? `?at=${encodeURIComponent(at)}` : ""}`} className="break-all font-mono text-xs font-medium hover:underline">{t.table_ref}</Link>,
    },
    { id: "path", header: "From → to", cell: (t) => <span className="break-all">{t.source} ({t.source_table}) → {t.destination}{!t.enabled && " · not copied now"}</span> },
    { id: "columns", header: "Columns", numeric: true, cell: (t) => `${t.columns}${t.not_sure ? `, ${t.not_sure} not sure` : ""}` },
    { id: "known", header: "Known", hideBelow: "lg", cell: (t) => KNOWN[t.known] },
    {
      id: "owner",
      header: "Responsible",
      cell: (t) => (t.owner ? <span>{t.owner.name}{!t.owner.active && " (no active account)"}</span> : <span className="text-faint">Nobody</span>),
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Lineage"
        description="Where does every copied column come from, and who answers for its table?"
        secondaryActions={[
          { label: "Export CSV", icon: <Download />, onSelect: () => downloadFile("/lineage/export", "lineage.csv", { format: "csv", at }) },
          { label: "Export OpenLineage", icon: <Download />, onSelect: () => downloadFile("/lineage/export", "lineage.openlineage.ndjson", { format: "openlineage", at }) },
        ]}
      />
      <p className="text-ui text-muted-foreground">
        {tables.data && (tables.data.recorded_since ? `Recorded since ${when(tables.data.recorded_since)}. ` : "Nothing is recorded yet. ")}
        The record is taken once a minute and starts when this version is installed. Tags are those of today, also for an earlier moment.
      </p>
      <form
        className="flex flex-wrap items-center gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          go({ at: typed ? new Date(typed).toISOString() : undefined });
        }}
      >
        <label htmlFor="lineage-at" className="text-ui">As it was on</label>
        <Input id="lineage-at" type="datetime-local" value={typed} onChange={(e) => setTyped(e.target.value)} className="w-56" />
        <Button type="submit" size="sm" variant="outline" disabled={!typed}>Show</Button>
        {at && <Button type="button" size="sm" variant="ghost" onClick={() => { setTyped(""); go({ at: undefined }); }}>Back to now</Button>}
      </form>
      {at && <InlineAlert tone="info">Showing how it was on {when(at)}.</InlineAlert>}
      {tables.isError && tables.data && <InlineAlert tone="error">{formatApiDetail(tables.error)}</InlineAlert>}
      <Tabs value={tab} onValueChange={(t) => go({ tab: t === "tables" ? undefined : t })}>
        <TabsList>
          <TabsTrigger value="tables">Tables</TabsTrigger>
          <TabsTrigger value="columns">Find a column</TabsTrigger>
          <TabsTrigger value="untagged">Without a tag</TabsTrigger>
        </TabsList>
        <TabsContent value="tables">
          <DataTable
            caption="Copied tables"
            data={tables.data?.tables}
            columns={columns}
            rowKey={(t) => t.stream_id}
            loading={tables.isLoading}
            error={tables.isError && !tables.data ? tables.error : undefined}
            onRetry={() => tables.refetch()}
            rowActions={canWrite ? (t) => <Button size="sm" variant="ghost" onClick={() => setNaming(t)} aria-label={`Name who answers for ${t.table_ref}`}>Name a person</Button> : undefined}
            empty={<EmptyState variant="plain" icon={<Waypoints />} title="No copied table yet" description="Lineage appears about a minute after a connection copies a table." action={<Button asChild size="sm" variant="outline"><Link to="/connections">Open connections</Link></Button>} />}
          />
        </TabsContent>
        <TabsContent value="columns"><ColumnSearch at={at} /></TabsContent>
        <TabsContent value="untagged"><UntaggedTable /></TabsContent>
      </Tabs>
      {naming && <OwnerDialog tableRef={naming.table_ref} owner={naming.owner} onClose={() => setNaming(null)} />}
    </Page>
  );
}
