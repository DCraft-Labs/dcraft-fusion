import { useState } from "react";
import { Table2 } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { useCan, useLakeTables, useTableRules } from "../api";
import { TableRuleDialog } from "../components/TableRuleDialog";
import { useReadiness, type NotCovered } from "./api";
import { ENGINE, useSend } from "./api-more";
import { FormDialog } from "./FormDialog";

interface Row {
  tableRef: string;
  personKey: string | null;
  problems: NotCovered[];
}

function CopyIsGone({ copy, onClose }: { copy: NotCovered; onClose: () => void }) {
  const [note, setNote] = useState("");
  const send = useSend("Noted");
  return (
    <FormDialog
      title={`The old copy of ${copy.table_ref} is gone`}
      description="From now on no erasure looks for it or warns about it. Certificates name it, with your name and this note."
      submit="It is gone"
      busy={send.isPending}
      valid={note.trim().length >= 3}
      onClose={onClose}
      onSubmit={() => send.mutate({ path: `/privacy/copies/${copy.known_copy_id}/gone`, body: { note: note.trim() } }, { onSuccess: onClose })}
    >
      <p className="text-ui text-muted-foreground">{copy.reason}.</p>
      <FormField label="How do you know" required hint="Do not write anybody's name or number here.">
        {(control) => <Textarea {...control} value={note} onChange={(e) => setNote(e.target.value)} maxLength={500} rows={2} />}
      </FormField>
    </FormDialog>
  );
}

/** Which tables an erasure reaches, and why not the others. */
export function PersonTables() {
  const canWrite = useCan("platform:write");
  const readiness = useReadiness();
  const rules = useTableRules();
  const tables = useLakeTables();
  const [editing, setEditing] = useState<string | null>(null);

  const canApprove = useCan("privacy:approve");
  const [gone, setGone] = useState<NotCovered | null>(null);
  const missed = readiness.data?.not_covered ?? [];
  const keys = new Map(rules.data?.map((r) => [r.table_ref, r.person_key]));
  const refs = new Set([...(tables.data ?? []).map((t) => t.table_ref), ...missed.map((t) => t.table_ref), ...Object.keys(readiness.data?.stored_in ?? {})]);
  const rows: Row[] = [...refs].map((ref) => ({ tableRef: ref, personKey: keys.get(ref) ?? null, problems: missed.filter((t) => t.table_ref === ref) }));
  const queries = [readiness, rules, tables];
  const failed = queries.find(loadFailed);

  const columns: DataTableColumn<Row>[] = [
    {
      id: "table",
      header: "Table",
      mobile: "primary",
      sortable: true,
      sortValue: (r) => r.tableRef,
      cell: (r) => (
        <div className="space-y-0.5">
          <span className="block break-all font-mono text-xs font-medium">{r.tableRef}</span>
          {r.problems.map((p) => (
            <span key={p.known_copy_id ?? p.reason} className="block whitespace-normal text-xs text-muted-foreground">
              {p.reason}
              {p.known_copy_id && canApprove && <Button size="xs" variant="link" onClick={() => setGone(p)}>This copy is gone</Button>}
            </span>
          ))}
        </div>
      ),
    },
    {
      id: "in",
      header: "Stored in",
      cell: (r) => readiness.data?.stored_in[r.tableRef]?.map((e) => ENGINE[e] ?? e).join(", ") || <span className="text-faint">Not known</span>,
    },
    { id: "key", header: "Person key", mono: true, cell: (r) => r.personKey ?? <span className="font-sans text-faint">Not set</span> },
    {
      id: "covered",
      header: "Erasure",
      width: "150px",
      mobile: "status",
      sortable: true,
      sortValue: (r) => (r.problems.length ? 0 : 1),
      cell: (r) => <StatusBadge kind={r.problems.length ? "lagging" : "healthy"} label={!r.problems.length ? "Covered" : r.problems.every((p) => p.known_copy_id) && r.personKey ? "Partly covered" : "Not covered"} size="sm" />,
    },
  ];

  return (
    <div className="space-y-3">
      <StaleNotice queries={queries} />
      <DataTable
        caption="Tables and their person keys"
        data={failed ? [] : rows}
        columns={columns}
        rowKey={(r) => r.tableRef}
        defaultSort={{ id: "covered" }}
        loading={!failed && queries.some((q) => q.data === undefined)}
        error={failed ? failed.error ?? true : undefined}
        onRetry={() => queries.filter(loadFailed).forEach((q) => q.refetch())}
        rowActions={canWrite ? (r) => (
          <Button size="xs" variant="outline" aria-label={`Set the person key of ${r.tableRef}`} onClick={() => setEditing(r.tableRef)}>
            {r.personKey ? "Change key" : "Set person key"}
          </Button>
        ) : undefined}
        empty={
          <EmptyState
            variant="plain"
            icon={<Table2 />}
            title="No tables yet"
            description="Tables appear here once a connection copies them into a destination."
          />
        }
      />
      {gone && <CopyIsGone copy={gone} onClose={() => setGone(null)} />}
      {editing && <TableRuleDialog tableRef={editing} field="person_key" onClose={() => setEditing(null)} />}
    </div>
  );
}
