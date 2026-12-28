import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { BookOpen, Download, Plus } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { Input } from "@/components/ui/input";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { StatusBadge } from "@/components/ui/status-badge";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan, useMyId } from "../api";
import { FormDialog } from "./FormDialog";
import { useSend } from "./api-more";

interface Reader {
  key_reader_id: string;
  name: string;
  created_by: string;
  approved_by: string | null;
  used_at: string | null;
  ended_at: string | null;
}

const DUCKDB = `import duckdb, dcraft_reader

con = duckdb.connect()
dcraft_reader.add_to(con, "${window.location.origin}", token)
con.sql("SELECT dcraft_open(email) FROM people WHERE email_hash = dcraft_hash('ann@example.com')")`;

function AddReader({ onClose, onMade }: { onClose: () => void; onMade: (token: string) => void }) {
  const [name, setName] = useState("");
  const send = useSend<{ token: string }>("");
  return (
    <FormDialog
      title="Let somebody read encrypted columns"
      description="A person or a program gets a token. It opens nothing until a second person agrees."
      submit="Create a token"
      busy={send.isPending}
      valid={!!name.trim()}
      onClose={onClose}
      onSubmit={() => send.mutate({ path: "/privacy/key-readers", body: { name: name.trim() } }, { onSuccess: (r) => onMade(r.token) })}
    >
      <FormField label="Name" required hint="For example the team or the report that reads with it.">
        {(control) => <Input {...control} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} />}
      </FormField>
    </FormDialog>
  );
}

async function downloadFile() {
  try {
    const { data } = await api.get<string>("/privacy/key-readers/duckdb", { responseType: "text" });
    const url = URL.createObjectURL(new Blob([data], { type: "text/x-python" }));
    const link = document.createElement("a");
    link.href = url;
    link.download = "dcraft_reader.py";
    link.click();
    URL.revokeObjectURL(url);
  } catch (err) {
    notify.error("That did not work", { description: formatApiDetail(err) });
  }
}

export function KeyReaders() {
  const canApprove = useCan("privacy:approve");
  const me = useMyId();
  const query = useQuery({ queryKey: ["platform", "privacy", "key-readers"], queryFn: () => get<Reader[]>("/privacy/key-readers") });
  const [adding, setAdding] = useState(false);
  const [token, setToken] = useState<string | null>(null);
  const [asking, setAsking] = useState<{ what: "approve" | "end"; reader: Reader } | null>(null);
  const send = useSend("");
  const columns: DataTableColumn<Reader>[] = [
    { id: "name", header: "Reader", mobile: "primary", cell: (r) => <span className="font-medium">{r.name}</span> },
    {
      id: "state",
      header: "Status",
      width: "190px",
      mobile: "status",
      cell: (r) => (r.ended_at ? <StatusBadge kind="paused" label="Ended" size="sm" /> : r.approved_by ? <StatusBadge kind="healthy" label="Can read" size="sm" /> : <StatusBadge kind="lagging" label="Needs a second person" size="sm" />),
    },
    { id: "used", header: "Last read", width: "140px", cell: (r) => <RelativeTime date={r.used_at} fallback="Never" className="text-muted-foreground" /> },
  ];
  return (
    <Section
      title="Who may read encrypted columns"
      description="In Trino through our gateway, and in DuckDB from Python. Any other tool sees the encrypted text and the hash column."
      actions={
        <>
          <Button size="sm" variant="outline" onClick={downloadFile}><Download />File for DuckDB</Button>
          {canApprove && <Button size="sm" variant="outline" onClick={() => setAdding(true)}><Plus />Add a reader</Button>}
        </>
      }
    >
      <DataTable
        caption="Readers of encrypted columns"
        data={query.data}
        columns={columns}
        rowKey={(r) => r.key_reader_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(r) => canApprove && !r.ended_at && (
          <div className="flex gap-2">
            {!r.approved_by && r.created_by !== me && <Button size="xs" onClick={() => setAsking({ what: "approve", reader: r })}>Agree</Button>}
            <Button size="xs" variant="outline" onClick={() => setAsking({ what: "end", reader: r })}>End</Button>
          </div>
        )}
        empty={<EmptyState variant="plain" size="sm" icon={<BookOpen />} title="Nobody can read encrypted columns in clear" />}
      />
      {adding && <AddReader onClose={() => setAdding(false)} onMade={(t) => { setAdding(false); setToken(t); }} />}
      <ConfirmDialog
        open={!!asking}
        onOpenChange={(open) => !open && setAsking(null)}
        title={asking?.what === "approve" ? `Let ${asking.reader.name} read encrypted columns?` : `End the access of ${asking?.reader.name}?`}
        description={asking?.what === "approve" ? "Whoever has the token then sees these columns in clear, for every person whose key still exists." : "The token stops working at once. What was read before stays with the reader."}
        confirmLabel={asking?.what === "approve" ? "Agree" : "End access"}
        loading={send.isPending}
        onConfirm={() => (asking ? send.mutateAsync(asking.what === "approve" ? { path: `/privacy/key-readers/${asking.reader.key_reader_id}/approve` } : { method: "delete", path: `/privacy/key-readers/${asking.reader.key_reader_id}` }) : undefined)}
      />
      {token && (
        <Dialog open onOpenChange={(open) => !open && setToken(null)}>
          <DialogContent className="max-w-xl">
            <DialogHeader>
              <DialogTitle>Copy the token now</DialogTitle>
              <DialogDescription>It is shown only once, and works after a second person agrees.</DialogDescription>
            </DialogHeader>
            <DialogBody className="space-y-4">
              <CodeBlock title="Token" code={token} />
              <CodeBlock title="Trino, through the gateway: extra credential" code={"trino --extra-credential dcraft.reader=<token> ...\nSELECT email FROM people WHERE email_hash = dcraft_hash('ann@example.com')"} />
              <CodeBlock title="DuckDB in Python" code={DUCKDB} />
              <p className="text-ui text-muted-foreground">Only whole values are opened. To search or join, use the hash column: a comparison with the clear text inside SQL finds nothing.</p>
            </DialogBody>
            <DialogFooter><Button onClick={() => setToken(null)}>I have copied it</Button></DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </Section>
  );
}
