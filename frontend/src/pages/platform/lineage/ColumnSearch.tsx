import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Search } from "lucide-react";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Section } from "@/components/ui/section";
import { get } from "../api";
import { TagBadge } from "../components/badges";
import { TAGS } from "../labels";
import type { Tag } from "../types";
import { HOW, type Edge, type Found, type Trace } from "./api";

const where = (f: Found) => `${f.system}: ${f.table}.${f.column}`;
const asTag = (t: string): Tag => (TAGS as string[]).includes(t) ? (t as Tag) : "none";

function Edges({ title, edges, complete, side }: { title: string; edges: Edge[]; complete: boolean; side: "from" | "to" }) {
  return (
    <Section title={title} as="h3">
      {edges.length === 0 ? (
        <p className="text-ui text-muted-foreground">{side === "from" ? "Nothing before it is recorded." : "It is not copied further."}</p>
      ) : (
        <ul className="space-y-1.5 text-ui">
          {edges.map((e, i) => (
            <li key={i} style={{ paddingLeft: `${(e.depth - 1) * 16}px` }} className="break-all">
              <span className="font-mono text-xs">{where(e[side])}</span>
              <span className="text-muted-foreground"> · {HOW[e.how] ?? e.how} · by {e.connection}{e.steps.length > 0 && ` · ${e.steps.join(", ")}`}{!e.sure && " · not sure"}</span>
            </li>
          ))}
        </ul>
      )}
      {!complete && <p className="mt-1 text-xs text-muted-foreground">There is more than is shown here.</p>}
    </Section>
  );
}

/** Find a column by name and follow it backwards and forwards. */
export function ColumnSearch({ at }: { at?: string }) {
  const [typed, setTyped] = useState("");
  const [asked, setAsked] = useState("");
  const [picked, setPicked] = useState<Found | null>(null);
  const found = useQuery({
    queryKey: ["platform", "lineage", "search", asked, at ?? "now"],
    queryFn: () => get<Found[]>("/lineage/search", { q: asked, at }),
    enabled: !!asked,
    retry: false,
  });
  const trace = useQuery({
    queryKey: ["platform", "lineage", "trace", picked?.namespace, picked?.dataset, picked?.column, at ?? "now"],
    queryFn: () => get<Trace>("/lineage/trace", { namespace: picked!.namespace, dataset: picked!.dataset, column: picked!.column, at }),
    enabled: !!picked,
    retry: false,
  });

  const columns: DataTableColumn<Found>[] = [
    { id: "column", header: "Column", mobile: "primary", cell: (f) => <span className="break-all font-mono text-xs font-medium">{f.column}</span> },
    { id: "table", header: "Table", cell: (f) => <span className="break-all">{f.system}: {f.table}</span> },
    { id: "type", header: "Type", cell: (f) => f.type ?? <span className="text-faint">Not known</span> },
    { id: "tags", header: "Tags", cell: (f) => <span className="flex flex-wrap gap-1.5">{f.tags.map((t) => <TagBadge key={t} tag={asTag(t)} />)}</span> },
  ];

  return (
    <div className="space-y-4">
      <form
        className="flex flex-wrap gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          setPicked(null);
          setAsked(typed.trim());
        }}
      >
        <Input aria-label="Name of a column or table" placeholder="email, or customers" value={typed} onChange={(e) => setTyped(e.target.value)} maxLength={255} className="max-w-xs" />
        <Button type="submit" variant="outline" disabled={!typed.trim()} loading={found.isFetching}><Search />Find</Button>
      </form>
      {found.isError && <InlineAlert tone="error" title="The search did not work">{formatApiDetail(found.error)}</InlineAlert>}
      {asked && (
        <DataTable
          caption="Columns found"
          data={found.data}
          columns={columns}
          rowKey={(f) => `${f.namespace}|${f.dataset}|${f.column}`}
          onRowClick={setPicked}
          loading={found.isLoading}
          empty={<EmptyState variant="plain" icon={<Search />} title="No column of that name" description="Only columns of copied tables are known." />}
        />
      )}
      {(found.data?.length ?? 0) >= 50 && <p className="text-xs text-muted-foreground">The first 50 are shown. Type more of the name.</p>}
      {picked && trace.isError && <InlineAlert tone="error" title="The column could not be followed">{formatApiDetail(trace.error)}</InlineAlert>}
      {picked && trace.data && (
        <div className="space-y-4 rounded-lg border p-4" role="region" aria-label={`Path of ${where(picked)}`}>
          <p className="break-all text-ui font-medium">{where(picked)}</p>
          <Edges title="Comes from" edges={trace.data.upstream.edges} complete={trace.data.upstream.complete} side="from" />
          <Edges title="Goes to" edges={trace.data.downstream.edges} complete={trace.data.downstream.complete} side="to" />
        </div>
      )}
    </div>
  );
}
