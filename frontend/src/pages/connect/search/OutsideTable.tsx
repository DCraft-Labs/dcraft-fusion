import { useState } from "react";
import { MoreHorizontal, Plus, ScanSearch } from "lucide-react";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { isOpen, useCan } from "@/pages/platform/api";
import { JobBadge } from "@/pages/platform/components/badges";
import { LeakReport } from "./LeakReport";
import { OutsideDialog } from "./OutsideDialog";
import { post, useOutsideStores, useOutsideTypes, useSend, type OutsideStore } from "./api";

/** Stores that somebody else filled. They are only read. */
export function OutsideTable() {
  const canAdd = useCan("destinations:create");
  const query = useOutsideStores();
  const types = useOutsideTypes();
  const [editing, setEditing] = useState<OutsideStore | "new" | null>(null);
  const [removing, setRemoving] = useState<OutsideStore | null>(null);
  const [shown, setShown] = useState<string | null>(null);
  const scan = useSend((id: string) => post(`/search/outside/${id}/scan`), undefined, "The scan was not started");
  const remove = useSend((id: string) => api.delete(`/search/outside/${id}`), "Store removed from the list", "The store was not removed");
  const report = query.data?.find((s) => s.store_id === shown);
  const toggle = (s: OutsideStore) => setShown(s.store_id === shown ? null : s.store_id);
  const nameOf = (s: OutsideStore) => types.data?.find((t) => t.connector_type === s.connector_type)?.name ?? s.connector_type;
  const columns: DataTableColumn<OutsideStore>[] = [
    { id: "name", header: "Store", mobile: "primary", cell: (s) => <span className="font-medium">{s.name}</span> },
    { id: "kind", header: "Kind", cell: nameOf },
    { id: "place", header: "Place", cell: (s) => <span className="break-all font-mono text-xs">{[s.mapping.schema, s.mapping.collection].filter(Boolean).join(".") || "The whole index"}</span> },
    { id: "last", header: "Last scan", mobile: "status", cell: (s) => (s.last ? <span className="flex flex-wrap items-center gap-2"><JobBadge status={s.last.status} /><RelativeTime date={s.last.finished_at ?? s.last.created_at} /></span> : "Never") },
  ];
  const add = canAdd && <Button size="sm" variant="outline" disabled={!types.data} onClick={() => setEditing("new")}><Plus />Add a store</Button>;
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <p className="max-w-3xl text-ui text-muted-foreground">Check a vector store that another program fills: does it hold personal data, documents without rights, rights that are wider than at the source, or documents that are gone? It is only read. Reports hold counts and IDs, never texts.</p>
        {!!query.data?.length && add}
      </div>
      <DataTable
        caption="Other stores"
        data={query.data}
        columns={columns}
        rowKey={(s) => s.store_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        onRowClick={(s) => s.last && !isOpen(s.last) && toggle(s)}
        rowActions={(s) => (
          <span className="flex justify-end gap-2">
            <Button size="xs" loading={!!s.last && isOpen(s.last)} disabled={scan.isPending} onClick={() => { setShown(s.store_id); scan.mutate(s.store_id); }}>Scan</Button>
            <DropdownMenu>
              <DropdownMenuTrigger asChild><Button size="xs" variant="outline" aria-label={`More for ${s.name}`}><MoreHorizontal /></Button></DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                {s.last && !isOpen(s.last) && <DropdownMenuItem onSelect={() => toggle(s)}>{s.store_id === shown ? "Hide report" : "Show report"}</DropdownMenuItem>}
                {canAdd && types.data && <DropdownMenuItem onSelect={() => setEditing(s)}>Change</DropdownMenuItem>}
                <DropdownMenuItem onSelect={() => setRemoving(s)}>Remove</DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </span>
        )}
        empty={<EmptyState variant="plain" icon={<ScanSearch />} title="No other stores yet" description="Add one with a login that may only read." action={add} />}
      />
      {report?.last && !isOpen(report.last) && <LeakReport store={report} run={report.last} />}
      {editing && types.data && <OutsideDialog saved={editing === "new" ? undefined : editing} types={types.data} onClose={() => setEditing(null)} />}
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={`Remove ${removing?.name} from this list?`}
        description="Its login is deleted here. Nothing in the store changes."
        confirmLabel="Remove it"
        destructive
        loading={remove.isPending}
        onConfirm={() => (removing ? remove.mutateAsync(removing.store_id) : undefined)}
      />
    </div>
  );
}
