import { useState } from "react";
import { ArrowLeftRight, KeyRound, Plus, RefreshCw, Trash2 } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { useCan } from "../api";
import { BillDialog } from "./BillDialog";
import { CLOUD_LABEL, KIND_LABEL, money, useBills, useReadBill, useRemoveBill, useTransfers, type Bill, type TransferRow, type Transfers } from "./transfers";

const gb = (v: number | null) => (v ? `${formatNumber(Math.round(v * 10) / 10)} GB` : "—");
const why = (r: TransferRow) =>
  r.basis === "tag" ? "From the tag"
    : r.basis === "resource" ? "Only this connection uses the resource. Other programs may use it too"
      : r.shared_by > 1 ? `${r.shared_by} connections use it` : r.service;

const columns: DataTableColumn<TransferRow>[] = [
  {
    id: "who", header: "Where", mobile: "primary",
    cell: (r) => (
      <div className="space-y-0.5">
        <span className="break-all font-medium">{r.connection ?? (r.resource || "Resource not on the bill")}</span>
        <span className="block whitespace-normal text-xs text-muted-foreground">{why(r)}</span>
      </div>
    ),
  },
  {
    id: "kinds", header: "Transfer",
    cell: (r) => (
      <ul className="space-y-0.5 text-xs">
        {r.kinds.slice(0, 4).map((k) => <li key={k.kind + k.route}>{KIND_LABEL[k.kind]}{k.route && <span className="text-muted-foreground"> {k.route}</span>}: {money(k.amount, r.currency)}</li>)}
        {r.kinds.length > 4 && <li className="text-muted-foreground">and {r.kinds.length - 4} more</li>}
      </ul>
    ),
  },
  { id: "gb", header: "Data", numeric: true, width: "120px", sortable: true, sortValue: (r) => r.gb, cell: (r) => gb(r.gb) },
  { id: "amount", header: "Cost", numeric: true, width: "120px", sortable: true, sortValue: (r) => r.amount, cell: (r) => money(r.amount, r.currency) },
];

const totals: DataTableColumn<Transfers["totals"][number]>[] = [
  { id: "kind", header: "Transfer", mobile: "primary", cell: (t) => <span className="font-medium">{KIND_LABEL[t.kind]}</span> },
  { id: "gb", header: "Data", numeric: true, width: "120px", cell: (t) => gb(t.gb) },
  { id: "amount", header: "Cost", numeric: true, width: "120px", cell: (t) => money(t.amount, t.currency) },
];

function Bills() {
  const query = useBills();
  const canWrite = useCan("platform:write");
  const read = useReadBill();
  const remove = useRemoveBill();
  const [open, setOpen] = useState<Bill | "new" | null>(null);
  const [removing, setRemoving] = useState<Bill | null>(null);
  const bills: DataTableColumn<Bill>[] = [
    { id: "name", header: "Bill", mobile: "primary", cell: (b) => <><span className="font-medium">{b.name}</span><span className="block text-xs text-muted-foreground">{CLOUD_LABEL[b.cloud]}</span></> },
    {
      id: "state", header: "State", mobile: "status",
      cell: (b) => b.error
        ? <div className="space-y-1"><Badge variant="warning">Not read</Badge><p className="whitespace-normal text-xs text-muted-foreground">{b.error}</p></div>
        : b.read_at ? <span>Read <RelativeTime date={b.read_at} /></span> : <span className="text-muted-foreground">Waiting for the first reading</span>,
    },
    ...(canWrite ? [{
      id: "do", header: "", width: "150px",
      cell: (b: Bill) => (
        <div className="flex justify-end gap-1">
          <Button size="sm" variant="ghost" aria-label={`Read ${b.name} now`} title="Read now" onClick={() => read.mutate(b.cost_bill_id)}><RefreshCw /></Button>
          <Button size="sm" variant="ghost" aria-label={`New secret for ${b.name}`} title="New secret" onClick={() => setOpen(b)}><KeyRound /></Button>
          <Button size="sm" variant="ghost" aria-label={`Remove ${b.name}`} title="Remove" onClick={() => setRemoving(b)}><Trash2 /></Button>
        </div>
      ),
    }] : []),
  ];
  return (
    <Section title="Bills" description="Exports of your cloud accounts. We only read them." actions={canWrite && <Button size="sm" variant="outline" onClick={() => setOpen("new")}><Plus />Add bill</Button>}>
      <DataTable
        caption="Cloud bills" data={query.data} columns={bills} rowKey={(b) => b.cost_bill_id} loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined} onRetry={() => query.refetch()}
        empty={<EmptyState variant="plain" size="sm" icon={<ArrowLeftRight />} title="No bill yet" description="Add the bill export of your AWS, Azure or Google Cloud account to see what moving data costs." />}
      />
      {open && <BillDialog bill={open === "new" ? undefined : open} onClose={() => setOpen(null)} />}
      <ConfirmDialog
        open={!!removing} onOpenChange={(o) => !o && setRemoving(null)} title={`Remove the bill ${removing?.name}?`}
        description="The transfer costs read from it are removed too. The export in your cloud stays." loading={remove.isPending}
        onConfirm={() => (removing ? remove.mutateAsync(removing.cost_bill_id) : undefined)}
      />
    </Section>
  );
}

export function TransfersPanel({ days }: { days: number }) {
  const query = useTransfers(days);
  const state = { loading: query.isLoading, error: loadFailed(query) ? query.error ?? true : undefined, onRetry: () => query.refetch() };
  const none = (title: string, description: string) => <EmptyState variant="plain" size="sm" icon={<ArrowLeftRight />} title={title} description={description} />;
  return (
    <div className="space-y-6">
      <StaleNotice queries={[query]} />
      <Bills />
      <Section title="What moving data cost" description="From the bills, in their currency. AWS lists transfer between zones once for each direction. Bills are often a day late.">
        <DataTable caption="Transfer cost per kind" data={query.data?.totals} columns={totals} rowKey={(t) => t.kind + t.currency} {...state} empty={none("No transfer charges", "None were on the bills for this time.")} />
      </Section>
      <Section title="Per connection" description="Only where the bill tells it: by the tag, or because no other connection uses the resource.">
        <DataTable caption="Transfer cost per connection" data={query.data?.connections} columns={columns} rowKey={(r) => `${r.connection_id}${r.basis}${r.currency}`} {...state} empty={none("Nothing can be told per connection", "Put the tag of the bill on your cloud resources.")} />
      </Section>
      <Section title="Not told by the bill" description="The largest charges without a connection. Many have nothing to do with this product.">
        <DataTable caption="Transfer cost without a connection" data={query.data?.others} columns={columns} rowKey={(r) => `${r.resource}${r.service}${r.currency}`} {...state} empty={none("Nothing here", "Every charge belongs to a connection, or there is none.")} />
      </Section>
    </div>
  );
}
