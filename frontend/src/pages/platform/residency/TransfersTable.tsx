import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowRightLeft, Download } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import { downloadFile } from "../components/download";
import { count, placeName } from "../labels";

interface Notes {
  purpose: string | null;
  legal_basis: string | null;
  safeguard: string | null;
  recipient: string | null;
}
interface Transfer extends Notes {
  connection_id: string;
  connection: string;
  place: string;
  tables: string[];
  personal_columns: string[];
  kinds: string[];
  /** Null: the columns are not known. */
  unchecked: number | null;
  from: string;
  from_regions: string[];
  from_countries: string[];
  to: string;
  to_regions: string[];
  to_countries: string[];
  /** Null: nobody can tell. */
  crosses_border: boolean | null;
  allowed: boolean;
  enforced: boolean;
  reason: string;
}

function NotesDialog({ transfer: t, onClose }: { transfer: Transfer; onClose: () => void }) {
  const queryClient = useQueryClient();
  const [notes, setNotes] = useState({ purpose: t.purpose ?? "", legal_basis: t.legal_basis ?? "", safeguard: t.safeguard ?? "", recipient: t.recipient ?? "" });
  const set = (key: keyof Notes) => (e: { target: { value: string } }) => setNotes({ ...notes, [key]: e.target.value });
  const save = useMutation({
    mutationFn: () => api.put("/residency/transfers", { connection_id: t.connection_id, place: t.place, ...notes }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform", "residency", "transfers"] });
      notify.success("Saved in the register");
      onClose();
    },
  });
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Why does this data leave?</DialogTitle>
          <DialogDescription>{t.connection}: from {t.from} to {t.to}. What you write goes into the register and the evidence ledger.</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); save.mutate(); }}>
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
            <FormField label="Purpose" optional hint="What the copy is for.">{(c) => <Textarea {...c} value={notes.purpose} onChange={set("purpose")} maxLength={2000} rows={3} />}</FormField>
            <FormField label="Legal basis" optional hint="For example contract or consent.">{(c) => <Input {...c} value={notes.legal_basis} onChange={set("legal_basis")} maxLength={200} />}</FormField>
            <FormField label="Safeguard" optional hint="For example adequacy decision or standard contractual clauses.">{(c) => <Input {...c} value={notes.safeguard} onChange={set("safeguard")} maxLength={200} />}</FormField>
            <FormField label="Recipient" optional hint="The company that runs the destination.">{(c) => <Input {...c} value={notes.recipient} onChange={set("recipient")} maxLength={300} />}</FormField>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function Where({ label, regions, countries }: { label: string; regions: string[]; countries: string[] }) {
  const known = countries.filter((c) => c !== "?").map((c) => c.toUpperCase());
  return (
    <div className="whitespace-normal">
      {placeName(label)}
      <div className="text-xs text-muted-foreground">{regions.length ? `${regions.join(" and ")}${known.length ? `, ${known.join(" and ")}` : ""}` : "Region not known"}</div>
    </div>
  );
}

function Data({ t }: { t: Transfer }) {
  const parts = [
    t.personal_columns.length > 0 && `${count(t.personal_columns.length, "personal column")} (${t.kinds.slice(0, 5).join(", ")})`,
    t.unchecked === null ? "columns not known" : t.unchecked > 0 && `${count(t.unchecked, "column")} not checked`,
  ].filter(Boolean);
  return (
    <div className="whitespace-normal" title={[...t.tables, ...t.personal_columns].slice(0, 40).join("\n")}>
      {count(t.tables.length, "table")}
      <div className="text-xs text-muted-foreground">{parts.join(", ") || "nothing personal"}</div>
    </div>
  );
}

const columns: DataTableColumn<Transfer>[] = [
  { id: "connection", header: "Connection", mobile: "primary", sortable: true, sortValue: (t) => t.connection, cell: (t) => <span className="font-medium">{t.connection}</span> },
  { id: "data", header: "What", cell: (t) => <Data t={t} /> },
  { id: "from", header: "From", cell: (t) => <Where label={t.from} regions={t.from_regions} countries={t.from_countries} /> },
  { id: "to", header: "To", cell: (t) => <Where label={t.to} regions={t.to_regions} countries={t.to_countries} /> },
  {
    id: "border",
    header: "Leaves the country",
    width: "210px",
    cell: (t) => (
      <div className="space-y-1">
        {t.crosses_border === null ? <StatusBadge kind="lagging" label="Not known" size="sm" variant="plain" /> : t.crosses_border ? <StatusBadge kind="initial" label="Yes" size="sm" variant="plain" /> : <StatusBadge kind="neutral" label="No" size="sm" variant="plain" />}
        {!t.allowed && <div title={t.reason}><StatusBadge kind="failed" size="sm" label={t.enforced ? "Against an enforced rule" : "Against a rule that watches"} /></div>}
      </div>
    ),
  },
  { id: "why", header: "Why", cell: (t) => (t.purpose || t.safeguard ? <span className="whitespace-normal">{[t.purpose, t.safeguard].filter(Boolean).join(". ")}</span> : <span className="text-faint">Nothing written</span>) },
];

/** The register of transfers. Everything but the last column is worked out from the connections. */
export function TransfersTable() {
  const canWrite = useCan("platform:write");
  const query = useQuery({ queryKey: ["platform", "residency", "transfers"], queryFn: () => get<Transfer[]>("/residency/transfers") });
  const [editing, setEditing] = useState<Transfer | null>(null);
  const [saving, setSaving] = useState(false);
  const save = async () => {
    setSaving(true);
    await downloadFile("/residency/transfers/export", "transfers.csv");
    setSaving(false);
  };
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-ui text-muted-foreground">What your connections copy, from where to where. Which engines read a table is on the map.</p>
        <Button size="sm" variant="outline" loading={saving} disabled={!query.data?.length} onClick={save}><Download />Export</Button>
      </div>
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Register of transfers"
        data={query.data}
        columns={columns}
        rowKey={(t) => `${t.connection_id}:${t.place}`}
        mobileFacts={5}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canWrite ? (t) => <Button size="xs" variant="outline" aria-label={`Write why ${t.connection} sends data to ${t.to}`} onClick={() => setEditing(t)}>{t.purpose ? "Edit" : "Write why"}</Button> : undefined}
        empty={<EmptyState variant="plain" icon={<ArrowRightLeft />} title="Nothing is copied yet" description="Each connection appears here with the data it sends and where it goes." />}
      />
      {editing && <NotesDialog transfer={editing} onClose={() => setEditing(null)} />}
    </div>
  );
}
