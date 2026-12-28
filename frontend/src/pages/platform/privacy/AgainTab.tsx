import { useState } from "react";
import { History, Plus } from "lucide-react";
import { useAllConnections } from "@/hooks/use-connections";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { useCan, useMyId } from "../api";
import { TABLE_REF, TableInput } from "../components/TableInput";
import { count, sentence } from "../labels";
import { FormDialog, Pick } from "./FormDialog";
import { ENGINE, useRuns, useSend, type AgainRun } from "./api-more";

const STATUS: Record<string, { kind: StatusKind; label: string }> = {
  requested: { kind: "lagging", label: "Waiting for approval" },
  approved: { kind: "initial", label: "Approved" },
  running: { kind: "initial", label: "Erasing" },
  verifying: { kind: "initial", label: "Checking" },
  completed: { kind: "healthy", label: "Done" },
  failed: { kind: "failed", label: "Failed" },
  rejected: { kind: "paused", label: "Rejected" },
};

const useConnectionNames = () => useAllConnections<{ connection_id: string; connection_name: string }>();

function details(r: AgainRun): string {
  if (r.failed_because) {
    const because = r.tables.filter((t) => t.error).map((t) => `${t.table_ref} in ${ENGINE[t.engine] ?? t.engine}: ${t.error}`);
    return [r.failed_because, ...because, ...r.not_covered.map((t) => `${t.table_ref}: ${t.reason}`)].join(" ");
  }
  if (r.waiting_for_connections.length) return `Waiting until ${count(r.waiting_for_connections.length, "connection")} loaded the do-not-load list.`;
  const kept = Math.max(0, ...r.tables.map((t) => t.protected));
  return kept ? `Legal holds protect up to ${count(kept, "person", "people")} in a table. They were left as they are.` : "";
}

function AgainDialog({ onClose }: { onClose: () => void }) {
  const connections = useConnectionNames();
  const [where, setWhere] = useState("connection");
  const [connection, setConnection] = useState("");
  const [table, setTable] = useState("");
  const [reason, setReason] = useState("");
  const send = useSend("Requested. Another person must approve it");
  const valid = !!reason.trim() && (where === "connection" ? !!connection : TABLE_REF.test(table.trim()));
  return (
    <FormDialog
      title="Erase everyone again"
      description="After a restore, people who were erased before can be back. This finds and erases them again. Their names are not stored: they are recognised by a keyed hash."
      submit="Request"
      busy={send.isPending}
      valid={valid}
      onClose={onClose}
      onSubmit={() =>
        send.mutate({ path: "/privacy/erase-again", body: { reason: reason.trim(), ...(where === "connection" ? { connection_id: connection } : { table_ref: table.trim() }) } }, { onSuccess: onClose })
      }
    >
      <FormField label="What was restored">
        {(control) => <Pick {...control} value={where} onChange={setWhere} options={[["connection", "Every table of a connection"], ["table", "One table"]]} />}
      </FormField>
      {where === "connection" ? (
        <FormField label="Connection" required>
          {(control) => <Pick {...control} value={connection} onChange={setConnection} placeholder="Choose a connection" options={(connections.data ?? []).map((c) => [c.connection_id, c.connection_name])} />}
        </FormField>
      ) : (
        <FormField label="Table" required error={!table || TABLE_REF.test(table.trim()) ? undefined : "Write it as schema.table"}>
          {(control) => <TableInput {...control} value={table} onChange={setTable} />}
        </FormField>
      )}
      <FormField label="Reason" required>{(control) => <Textarea {...control} value={reason} onChange={(e) => setReason(e.target.value)} maxLength={2000} rows={2} />}</FormField>
    </FormDialog>
  );
}

export function AgainTab() {
  const me = useMyId();
  const canRequest = useCan("privacy:request");
  const canApprove = useCan("privacy:approve");
  const names = useConnectionNames();
  const query = useRuns();
  const [adding, setAdding] = useState(false);
  const [asking, setAsking] = useState<{ run: AgainRun; step: "approve" | "reject" } | null>(null);
  const decide = useSend("");
  const add = canRequest && <Button size="sm" variant="outline" onClick={() => setAdding(true)}><Plus />Erase everyone again</Button>;
  const place = (r: AgainRun) => r.table_ref ?? names.data?.find((c) => c.connection_id === r.connection_id)?.connection_name ?? "A connection";
  const columns: DataTableColumn<AgainRun>[] = [
    {
      id: "where",
      header: "Where",
      mobile: "primary",
      cell: (r) => (
        <div className="space-y-0.5">
          <span className="block font-medium">{place(r)}</span>
          <span className="block whitespace-normal text-xs text-muted-foreground">{r.reason}</span>
          {details(r) && <span className={`block whitespace-normal text-xs ${r.failed_because ? "text-destructive" : "text-muted-foreground"}`}>{details(r)}</span>}
        </div>
      ),
    },
    { id: "status", header: "Status", width: "180px", mobile: "status", cell: (r) => <StatusBadge {...(STATUS[r.status] ?? { kind: "neutral", label: sentence(r.status) })} size="sm" /> },
    { id: "rows", header: "Rows erased", numeric: true, width: "110px", cell: (r) => (r.tables.length ? formatNumber(r.tables.reduce((n, t) => n + t.rows, 0)) : "—") },
    { id: "at", header: "Requested", width: "120px", cell: (r) => <RelativeTime date={r.created_at} className="text-muted-foreground" /> },
  ];
  return (
    <div className="space-y-3">
      {!!query.data?.length && <div className="flex justify-end">{add}</div>}
      <DataTable
        caption="Runs that erase everyone again"
        data={query.data}
        columns={columns}
        rowKey={(r) => r.erase_again_run_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(r) => {
          if (r.status !== "requested") return null;
          if (r.requested_by === me) return <span className="text-xs text-muted-foreground">Someone else must approve it</span>;
          return canApprove && (
            <div className="flex gap-2">
              <Button size="xs" onClick={() => setAsking({ run: r, step: "approve" })}>Approve</Button>
              <Button size="xs" variant="outline" onClick={() => setAsking({ run: r, step: "reject" })}>Reject</Button>
            </div>
          );
        }}
        empty={<EmptyState variant="plain" icon={<History />} title="Nobody had to be erased again" description="Use this after you restored a table or a destination from a backup." action={add} />}
      />
      {adding && <AgainDialog onClose={() => setAdding(false)} />}
      <ConfirmDialog
        open={!!asking}
        onOpenChange={(open) => !open && setAsking(null)}
        title={asking?.step === "approve" ? "Erase everyone again?" : "Reject this?"}
        description={
          asking?.step === "approve"
            ? `Everybody who was erased from ${place(asking.run)} before is erased from it again, with every older version that holds them. This cannot be undone.`
            : "Nothing is erased. People who came back with the restore stay there."
        }
        confirmLabel={asking?.step === "approve" ? "Erase for good" : "Reject"}
        confirmText={asking?.step === "approve" ? "erase" : undefined}
        loading={decide.isPending}
        onConfirm={() => (asking ? decide.mutateAsync({ path: `/privacy/erase-again/${asking.run.erase_again_run_id}/${asking.step}` }) : undefined)}
      />
    </div>
  );
}
