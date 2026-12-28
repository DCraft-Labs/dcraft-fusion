import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Lock, Plus } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Section } from "@/components/ui/section";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan, useTableRules } from "../api";
import { FormDialog, Pick } from "./FormDialog";
import { useSend } from "./api-more";

interface Encrypted {
  table_ref: string;
  person_key: string;
  columns: string[];
  hashed: string[];
}

const list = (text: string) => [...new Set(text.split(/[,\n]/).map((c) => c.trim()).filter(Boolean))];

function EncryptDialog({ now, onClose }: { now: Encrypted | null; onClose: () => void }) {
  const rules = useTableRules().data ?? [];
  const [table, setTable] = useState(now?.table_ref ?? "");
  const [columns, setColumns] = useState(now?.columns.join(", ") ?? "");
  const [hashed, setHashed] = useState(now?.hashed.join(", ") ?? "");
  const [notes, setNotes] = useState<string[] | null>(null);
  const attempt = useSend<{ notes: string[] }>("");
  const save = useSend("Saved. Writers follow within three minutes");
  const body = { table_ref: table, columns: list(columns), hashed: list(hashed) };
  const edit = (set: (v: string) => void) => (v: string) => { set(v); setNotes(null); };
  return (
    <FormDialog
      title={now ? `Encrypted columns of ${now.table_ref}` : "Encrypt columns of a table"}
      description="Each value is encrypted with a key of its person. An erasure destroys the key, so the value is unreadable in every backup and copy too."
      submit={notes ? "Save" : "Try it"}
      busy={attempt.isPending || save.isPending}
      valid={!!table && (!!now || body.columns.length > 0)}
      onClose={onClose}
      onSubmit={() =>
        notes
          ? save.mutate({ method: "put", path: "/privacy/encrypted-tables", body }, { onSuccess: onClose })
          : attempt.mutate({ method: "put", path: "/privacy/encrypted-tables", body: { ...body, try_only: true } }, { onSuccess: (r) => setNotes(r.notes) })
      }
    >
      {!now && (
        <FormField label="Table" required hint="Only tables with a person key. Set it under Tables.">
          {(control) => <Pick {...control} value={table} onChange={edit(setTable)} placeholder="Choose a table" options={rules.filter((r) => r.person_key).map((r) => [r.table_ref, r.table_ref])} />}
        </FormField>
      )}
      <FormField label="Columns to encrypt" hint="Separate them with commas. Empty: new rows are stored in clear again.">
        {(control) => <Input {...control} value={columns} onChange={(e) => edit(setColumns)(e.target.value)} />}
      </FormField>
      <FormField label="With a hash column beside them" optional hint="Of the columns above. Joins and filters for equal values then go on working with <name>_hash.">
        {(control) => <Input {...control} value={hashed} onChange={(e) => edit(setHashed)(e.target.value)} />}
      </FormField>
      <InlineAlert tone="info">Only new and changed rows are encrypted. Load the table again to encrypt what is there already. Older versions and backups stay in clear until they expire.</InlineAlert>
      {notes?.map((text) => <InlineAlert key={text} tone="warning">{text}</InlineAlert>)}
      {notes && !notes.length && <InlineAlert tone="success">This works for every destination of the table. Save it to switch it on.</InlineAlert>}
    </FormDialog>
  );
}

export function EncryptedTables() {
  const canApprove = useCan("privacy:approve");
  const query = useQuery({ queryKey: ["platform", "privacy", "encrypted-tables"], queryFn: () => get<Encrypted[]>("/privacy/encrypted-tables") });
  const [open, setOpen] = useState<Encrypted | "new" | null>(null);
  const columns: DataTableColumn<Encrypted>[] = [
    { id: "table", header: "Table", mobile: "primary", cell: (t) => <span className="break-all font-mono text-xs font-medium">{t.table_ref}</span> },
    { id: "key", header: "Person key", mono: true, cell: (t) => t.person_key },
    { id: "columns", header: "Encrypted", cell: (t) => <span className="whitespace-normal">{t.columns.join(", ") || "None now"}</span> },
    { id: "hashed", header: "With a hash", cell: (t) => <span className="whitespace-normal">{t.hashed.join(", ") || "None"}</span> },
  ];
  const add = canApprove && <Button size="sm" variant="outline" onClick={() => setOpen("new")}><Plus />Encrypt columns</Button>;
  return (
    <Section title="One key per person" description="Columns that are stored encrypted, table by table. Off unless you choose it." actions={add}>
      <DataTable
        caption="Tables with encrypted columns"
        data={query.data}
        columns={columns}
        rowKey={(t) => t.table_ref}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canApprove ? (t) => <Button size="xs" variant="outline" onClick={() => setOpen(t)}>Change</Button> : undefined}
        empty={<EmptyState variant="plain" size="sm" icon={<Lock />} title="No column is encrypted" description="Without it, an erasure cannot reach backups. They have to expire." />}
      />
      {open && <EncryptDialog now={open === "new" ? null : open} onClose={() => setOpen(null)} />}
    </Section>
  );
}
