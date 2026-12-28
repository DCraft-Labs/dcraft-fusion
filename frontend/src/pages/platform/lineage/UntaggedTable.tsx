import { useQuery } from "@tanstack/react-query";
import { ShieldCheck } from "lucide-react";
import { Link } from "react-router-dom";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { get } from "../api";
import { sentence } from "../labels";
import { HOW, type Untagged } from "./api";

const columns: DataTableColumn<Untagged>[] = [
  {
    id: "column",
    header: "Column without a tag",
    mobile: "primary",
    cell: (u) => <Link to={`/column-tags/${encodeURIComponent(u.table_ref)}`} className="break-all font-mono text-xs font-medium hover:underline">{u.table_ref}.{u.column}</Link>,
  },
  { id: "from", header: "Comes from", cell: (u) => <span className="break-all font-mono text-xs">{[u.comes_from].flat().join(", ")}</span> },
  { id: "tags", header: "Which is tagged", cell: (u) => u.tags.map(sentence).join(", ") },
  { id: "how", header: "How", cell: (u) => HOW[u.how] ?? u.how },
];

/** Columns that hold what a tagged column holds, so rules that work by tag do not cover them. */
export function UntaggedTable() {
  const rows = useQuery({ queryKey: ["platform", "lineage", "untagged"], queryFn: () => get<Untagged[]>("/lineage/untagged") });
  return (
    <div className="space-y-2">
      <p className="text-ui text-muted-foreground">These columns hold what a tagged column holds but have no tag, so rules that work by tag do not cover them. Open one to tag it.</p>
      <DataTable
        caption="Columns without a tag"
        data={rows.data}
        columns={columns}
        rowKey={(u) => `${u.table_ref}.${u.column}`}
        loading={rows.isLoading}
        error={rows.isError ? rows.error : undefined}
        onRetry={() => rows.refetch()}
        empty={<EmptyState variant="plain" icon={<ShieldCheck />} title="Nothing found" description="Every column that holds tagged data has a tag too." />}
      />
    </div>
  );
}
