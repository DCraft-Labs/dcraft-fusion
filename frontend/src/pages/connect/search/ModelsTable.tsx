import { Boxes } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StatusBadge } from "@/components/ui/status-badge";
import { useModels, type StoreModel } from "./api";

const columns: DataTableColumn<StoreModel>[] = [
  { id: "store", header: "Vector store", mobile: "primary", sortable: true, sortValue: (m) => m.destination_name, cell: (m) => <span className="font-medium">{m.destination_name}</span> },
  { id: "model", header: "Model in use", cell: (m) => String(m.current.embed_model ?? "") },
  { id: "dimensions", header: "Dimensions", numeric: true, width: "120px", cell: (m) => String(m.current.embed_dimensions ?? "") },
  {
    id: "change",
    header: "Change",
    mobile: "status",
    cell: (m) => (m.change ? <StatusBadge kind="initial" size="sm" label={`${m.change.switched_at ? "Switched to" : "Filling"} ${m.change.new_model}`} /> : <span className="text-faint">None</span>),
  },
];

/** The embedding model of every vector store. */
export function ModelsTable() {
  const query = useModels();
  return (
    <div className="space-y-3">
      <p className="text-ui text-muted-foreground">Open a store to move to another model. The search keeps working with the old one until the new copy is complete.</p>
      <DataTable
        caption="Embedding models"
        data={query.data}
        columns={columns}
        rowKey={(m) => m.destination_id}
        rowHref={(m) => `/ai-search/models/${m.destination_id}`}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={<EmptyState variant="plain" icon={<Boxes />} title="No vector stores yet" description="Add a destination of the kind pgvector, Qdrant, OpenSearch, Elasticsearch or Pinecone first." />}
      />
    </div>
  );
}
