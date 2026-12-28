import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { FileCheck2, Plus } from "lucide-react";
import { Link, useNavigate } from "react-router-dom";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StatusBadge } from "@/components/ui/status-badge";
import { get, useCan } from "../api";
import { useTables } from "../lineage/api";
import { count } from "../labels";
import { needsSomebody, type Contract } from "./api";

function State({ c }: { c: Contract }) {
  if (!c.enabled) return <StatusBadge size="sm" kind="paused" label="Off" />;
  if (c.waiting.length) return <StatusBadge size="sm" kind="failed" label="Waits for a decision" />;
  if (c.columns_differ.length) return <StatusBadge size="sm" kind="degraded" label="Columns differ" />;
  if (c.broken_rows.length) return <StatusBadge size="sm" kind="degraded" label="Rows break it" />;
  if (c.writer !== "current") return <StatusBadge size="sm" kind="neutral" label={c.writer === "older" ? "Writer has an older version" : "Writer not heard from"} />;
  return <StatusBadge size="sm" kind="healthy" label="Kept" />;
}

const columns: DataTableColumn<Contract>[] = [
  { id: "table", header: "Table", mobile: "primary", sortable: true, sortValue: (c) => c.table_ref, cell: (c) => <Link to={`/contracts/${c.stream_id}`} className="break-all font-mono text-xs font-medium hover:underline">{c.table_ref}</Link> },
  { id: "state", header: "State", mobile: "status", cell: (c) => <State c={c} /> },
  { id: "connection", header: "Connection", cell: (c) => c.connection_name },
  { id: "owner", header: "Responsible", hideBelow: "lg", cell: (c) => c.owner?.name ?? <span className="text-faint">Nobody</span> },
  { id: "rows", header: "Checked, 30 days", numeric: true, cell: (c) => count(c.checked_rows, "row") },
];

export function ContractsPage() {
  const canWrite = useCan("platform:write");
  const [adding, setAdding] = useState(false);
  const contracts = useQuery({ queryKey: ["platform", "contracts", "all"], queryFn: () => get<Contract[]>("/contracts"), refetchInterval: 30_000 });
  const waiting = contracts.data?.filter((c) => c.enabled && needsSomebody(c)).length ?? 0;

  return (
    <Page>
      <PageHeader
        title="Data contracts"
        description={waiting ? `${count(waiting, "contract")} ${waiting === 1 ? "needs" : "need"} somebody.` : "What each table promises, checked on every row the source sends."}
        actions={canWrite && <Button onClick={() => setAdding(true)}><Plus />Add a contract</Button>}
      />
      <DataTable
        caption="Data contracts"
        data={contracts.data}
        columns={columns}
        rowKey={(c) => c.contract_id}
        loading={contracts.isLoading}
        error={contracts.isError ? contracts.error : undefined}
        onRetry={() => contracts.refetch()}
        empty={<EmptyState variant="plain" icon={<FileCheck2 />} title="No contract yet" description="A contract says which columns a table has and what their values may be. The writers check it on every row." />}
      />
      {adding && <AddDialog have={new Set(contracts.data?.map((c) => c.stream_id))} onClose={() => setAdding(false)} />}
    </Page>
  );
}

function AddDialog({ have, onClose }: { have: Set<string>; onClose: () => void }) {
  const navigate = useNavigate();
  const tables = useTables();
  const [chosen, setChosen] = useState("");
  const free = tables.data?.tables.filter((t) => !have.has(t.stream_id)) ?? [];

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-md">
        <DialogHeader>
          <DialogTitle>Add a contract</DialogTitle>
          <DialogDescription>Choose a copied table. A first proposal is made from its columns.</DialogDescription>
        </DialogHeader>
        {tables.data && free.length === 0 ? (
          <p className="text-ui">{tables.data.tables.length ? "Every copied table has a contract." : "No copied table is known yet. It appears about a minute after a connection copies it."}</p>
        ) : (
          <Select value={chosen} onValueChange={setChosen}>
            <SelectTrigger aria-label="Table"><SelectValue placeholder={tables.data ? "Choose a table" : "Loading"} /></SelectTrigger>
            <SelectContent>{free.map((t) => <SelectItem key={t.stream_id} value={t.stream_id}>{t.table_ref} · {t.connection_name}</SelectItem>)}</SelectContent>
          </Select>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button disabled={!chosen} onClick={() => navigate(`/contracts/${chosen}`)}>Continue</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
