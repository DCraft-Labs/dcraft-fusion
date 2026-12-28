import { useState } from "react";
import { ShieldCheck } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { Skeleton } from "@/components/ui/skeleton";
import { formatApiDetail } from "@/lib/api-errors";
import { post, useHeld, useHeldText, useSend, type HeldDocument } from "./api";

const urlOf = (h: HeldDocument) => `/search/held/${h.connection_id}/${h.letter}`;

const columns: DataTableColumn<HeldDocument>[] = [
  { id: "table", header: "Table", mobile: "primary", cell: (h) => <span className="break-all font-mono text-xs">{h.table_ref}</span> },
  { id: "store", header: "Store", cell: (h) => h.destination_name },
  { id: "connection", header: "Connection", cell: (h) => h.connection_name },
  { id: "why", header: "Why", cell: (h) => <span className="whitespace-normal">{h.why}</span> },
  { id: "at", header: "Waiting since", mobile: "status", cell: (h) => (h.let_through ? <Badge>Let through, stored in a few minutes</Badge> : <RelativeTime date={h.at} />) },
];

/** Documents whose text may give orders to a language model. Nobody finds them until a person decides. */
export function HeldTable() {
  const query = useHeld();
  const [shown, setShown] = useState<HeldDocument | null>(null);
  const checked = query.data?.checked ?? [];
  const unchecked = query.data?.unchecked ?? [];
  return (
    <div className="space-y-4">
      <p className="max-w-3xl text-ui text-muted-foreground">
        A document can hold text that is meant for a language model and not for people, such as an order to ignore its rules. Stores with this check hold such a document back until you decide. It finds known ways of writing hidden orders; a text without a finding is not proven safe.
      </p>
      {unchecked.length > 0 && <InlineAlert tone="info">Not checked: {unchecked.join(", ")}. Switch on "Hold back documents with hidden instructions" in the settings of the destination.</InlineAlert>}
      <DataTable
        caption="Held documents"
        data={query.data?.documents}
        columns={columns}
        rowKey={(h) => `${h.connection_id}/${h.letter}`}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(h) => !h.let_through && <Button size="xs" variant="outline" onClick={() => setShown(h)}>Look</Button>}
        empty={<EmptyState variant="plain" icon={<ShieldCheck />} title={checked.length > 0 ? "No document waits" : "No store is checked"} description={checked.length > 0 ? `Checked: ${checked.join(", ")}.` : "Switch the check on in the settings of a vector store."} />}
      />
      {shown && <HeldDialog held={shown} onClose={() => setShown(null)} />}
    </div>
  );
}

function HeldDialog({ held, onClose }: { held: HeldDocument; onClose: () => void }) {
  const text = useHeldText(held);
  const [refusing, setRefusing] = useState(false);
  const release = useSend(async () => { await post(`${urlOf(held)}/release`); onClose(); }, "The document is stored in a few minutes", "The document was not let through");
  const keepOut = useSend(async () => { await post(`${urlOf(held)}/keep-out`); onClose(); }, "The document stays out", "Nothing was changed");
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{text.data ? `Document ${text.data.document}` : "Held document"}</DialogTitle>
          <DialogDescription>{held.table_ref}: {held.why}. That you looked at it is written to the audit log.</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-3">
          {text.isLoading && <Skeleton className="h-32 w-full" />}
          {text.error && <InlineAlert tone="error" title="The passages cannot be shown">{formatApiDetail(text.error)}</InlineAlert>}
          {text.data?.passages.map((p, i) => (
            <figure key={i} className="space-y-1">
              <blockquote className="whitespace-pre-wrap break-words rounded-md border bg-muted/40 p-3 text-ui">{p.text}</blockquote>
              <figcaption className="text-xs text-muted-foreground">{p.held ? "Held back because of this" : "Weaker sign"}: {p.rules.map((r) => r.replace(/_/g, " ")).join(", ")}</figcaption>
            </figure>
          ))}
        </DialogBody>
        <DialogFooter>
          <Button variant="outline" onClick={() => setRefusing(true)}>Keep it out</Button>
          <Button disabled={!text.data} loading={release.isPending} onClick={() => release.mutate(undefined)}>Let it through</Button>
        </DialogFooter>
      </DialogContent>
      <ConfirmDialog
        open={refusing}
        onOpenChange={setRefusing}
        title="Keep this document out?"
        description="This version is thrown away here and is not stored. The source keeps it. When the document changes or its table is loaded again, it is checked again."
        confirmLabel="Keep it out"
        destructive
        loading={keepOut.isPending}
        onConfirm={() => keepOut.mutateAsync(undefined)}
      />
    </Dialog>
  );
}
