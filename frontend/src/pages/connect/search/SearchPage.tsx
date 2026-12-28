import { useState } from "react";
import { Plus, Search } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { StatusBadge } from "@/components/ui/status-badge";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useCan } from "@/pages/platform/api";
import { Answer, type AnswerText } from "@/pages/platform/components/Answer";
import { count } from "@/pages/platform/labels";
import { CollectionDialog } from "./CollectionDialog";
import { HeldTable } from "./HeldTable";
import { LogTable } from "./LogTable";
import { ModelsTable } from "./ModelsTable";
import { OutsideTable } from "./OutsideTable";
import { useCollections, type Collection } from "./api";

function answerOf(rows: Collection[]): AnswerText {
  if (rows.length === 0) return { tone: "neutral", title: "Nothing can be searched yet" };
  const open = rows.filter((r) => !r.problem);
  const closed = rows.length - open.length;
  return {
    tone: closed > 0 ? "warning" : "success",
    title: open.length === 0 ? "Nothing can be searched now" : `${count(open.length, "collection")} can be searched`,
    body: closed > 0 ? `${count(closed, "collection")} cannot be searched now. The reason is in the list.` : undefined,
  };
}

const columns: DataTableColumn<Collection>[] = [
  { id: "name", header: "Collection", mobile: "primary", sortable: true, sortValue: (c) => c.name, cell: (c) => <span className="font-medium">{c.name}</span> },
  {
    id: "state",
    header: "State",
    mobile: "status",
    cell: (c) =>
      c.problem ? (
        <span className="flex flex-col gap-0.5">
          <StatusBadge kind={c.enabled ? "failed" : "paused"} label={c.enabled ? "Cannot be searched" : "Switched off"} size="sm" variant="plain" />
          {c.enabled && <span className="whitespace-normal text-xs text-muted-foreground">{c.problem}</span>}
        </span>
      ) : (
        <StatusBadge kind="healthy" label={c.changing ? "Can be searched, new model is being filled" : "Can be searched"} size="sm" variant="plain" />
      ),
  },
  { id: "table", header: "Table", cell: (c) => <span className="break-all font-mono text-xs">{c.dest_schema}.{c.dest_table}</span> },
  { id: "store", header: "Store", cell: (c) => <Link to={`/destinations/${c.destination_id}`} className="hover:underline">{c.destination_name}</Link> },
  { id: "asked", header: "Questions, 7 days", numeric: true, width: "150px", sortable: true, sortValue: (c) => c.questions_7d, cell: (c) => formatNumber(c.questions_7d) },
];

function Collections() {
  const canWrite = useCan("platform:write");
  const query = useCollections();
  const [adding, setAdding] = useState(false);
  const add = canWrite && <Button size="sm" variant="outline" onClick={() => setAdding(true)}><Plus />Add a collection</Button>;
  return (
    <div className="space-y-3">
      <StaleNotice queries={[query]} />
      <Answer answer={loadFailed(query) ? { tone: "error", title: "Couldn't load the collections" } : query.data && answerOf(query.data)} />
      {query.data && query.data.length > 0 && <div className="flex justify-end">{add}</div>}
      <DataTable
        caption="Collections"
        data={query.data}
        columns={columns}
        rowKey={(c) => c.collection_id}
        rowHref={(c) => `/ai-search/${c.collection_id}`}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<Search />}
            title="No collections yet"
            description="A collection is a table with documents in a vector store that people and agents may search. Copy documents into a vector store first."
            action={add}
          />
        }
      />
      {adding && <CollectionDialog onClose={() => setAdding(false)} />}
    </div>
  );
}

const TABS = [["collections", "Collections"], ["log", "Questions"], ["models", "Models"], ["held", "Held documents"], ["stores", "Other stores"]] as const;

export function SearchPage() {
  const canWrite = useCan("platform:write");
  const [params, setParams] = useSearchParams();
  const tabs = TABS.filter(([id]) => canWrite || (id !== "log" && id !== "held" && id !== "stores"));
  const tab = tabs.find(([id]) => id === params.get("tab"))?.[0] ?? "collections";
  return (
    <Page>
      <PageHeader
        title="AI search"
        description="People and agents search your documents and find only what they may see at the source. Whoever asks needs an account here, or is registered as an agent."
      />
      <Tabs value={tab} onValueChange={(t) => setParams(t === "collections" ? {} : { tab: t }, { replace: true })}>
        <TabsList>{tabs.map(([id, label]) => <TabsTrigger key={id} value={id}>{label}</TabsTrigger>)}</TabsList>
        <TabsContent value="collections"><Collections /></TabsContent>
        <TabsContent value="log"><LogTable /></TabsContent>
        <TabsContent value="models"><ModelsTable /></TabsContent>
        <TabsContent value="held"><HeldTable /></TabsContent>
        <TabsContent value="stores"><OutsideTable /></TabsContent>
      </Tabs>
    </Page>
  );
}
