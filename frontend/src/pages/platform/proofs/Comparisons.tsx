import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { CalendarClock, GitCompare, Scale, Trash2 } from "lucide-react";
import { Link } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { StatusBadge } from "@/components/ui/status-badge";
import { Switch } from "@/components/ui/switch";
import { useCan } from "../api";
import { JobBadge } from "../components/badges";
import { CompareDialog } from "./CompareDialog";
import { PROOFS_KEY, VERDICT, useComparable, useRuns, useSchedules, type ComparableTable, type Run, type Schedule, type VerdictName } from "./api";
import { hours, kindName, what } from "./words";

export function VerdictBadge({ verdict, status }: { verdict: VerdictName | null; status?: string }) {
  if (!verdict) return <JobBadge status={status ?? "queued"} />;
  return <StatusBadge {...VERDICT[verdict]} size="sm" />;
}

/** The table and where its copy is. */
function Where({ row, note }: { row: Pick<Run, "table_ref" | "copy_kind" | "copy_name" | "connection_name">; note?: string | null }) {
  return (
    <div className="space-y-0.5">
      <span className="block break-all font-mono text-xs font-medium">{row.table_ref}</span>
      <span className="block text-xs text-muted-foreground">
        {row.copy_name ? `${kindName(row.copy_kind)}, ${row.copy_name}` : "The connection was removed"}
      </span>
      {note && <span className="block whitespace-normal text-xs text-muted-foreground">{note}</span>}
    </div>
  );
}

const runColumns: DataTableColumn<Run>[] = [
  { id: "table", header: "Table", mobile: "primary", cell: (r) => <Where row={r} note={r.reason} /> },
  { id: "verdict", header: "Result", width: "145px", mobile: "status", cell: (r) => <VerdictBadge verdict={r.verdict} status={r.status} /> },
  { id: "what", header: "Compared", width: "150px", hideBelow: "lg", cell: (r) => <span className="whitespace-normal text-xs">{what(r.options)}</span> },
  { id: "source", header: "Rows in source", numeric: true, width: "115px", hideBelow: "xl", cell: (r) => formatNumber(r.counts.source_rows) },
  { id: "copy", header: "Rows in copy", numeric: true, width: "115px", hideBelow: "xl", cell: (r) => formatNumber(r.counts.lake_rows) },
  { id: "when", header: "Finished", width: "110px", cell: (r) => <RelativeTime date={r.finished_at} fallback="Not yet" className="text-muted-foreground" /> },
];

/** Tables, schedules and history of comparisons. */
export function Comparisons() {
  const canRequest = useCan("privacy:request");
  const tables = useComparable();
  const runs = useRuns();
  const schedules = useSchedules();
  const [open, setOpen] = useState<{ table: ComparableTable; mode: "once" | "schedule" | "beside" } | null>(null);

  const tableColumns: DataTableColumn<ComparableTable>[] = [
    { id: "table", header: "Table", mobile: "primary", cell: (t) => <Where row={t} note={t.why_not} /> },
    { id: "connection", header: "Connection", hideBelow: "lg", cell: (t) => t.connection_name },
    {
      id: "actions", header: <span className="sr-only">Actions</span>, width: "330px", align: "right", mobile: "secondary", mobileLabel: "Actions",
      cell: (t) => t.why_not ? <StatusBadge kind="neutral" label="Cannot be compared" size="sm" /> : canRequest && (
        <span className="inline-flex flex-wrap justify-end gap-1.5">
          <Button size="sm" variant="outline" onClick={() => setOpen({ table: t, mode: "once" })}><Scale />Compare</Button>
          <Button size="sm" variant="ghost" onClick={() => setOpen({ table: t, mode: "schedule" })}><CalendarClock />Schedule</Button>
          <Button size="sm" variant="ghost" onClick={() => setOpen({ table: t, mode: "beside" })}><GitCompare />Other tool</Button>
        </span>
      ),
    },
  ];

  return (
    <div className="space-y-8">
      <StaleNotice queries={[tables, runs, schedules]} />
      <Section title="History" description="What came out of every comparison. A result says “The same” only when every row and every column was compared.">
        <DataTable
          caption="Finished and running comparisons" data={runs.data} columns={runColumns} rowKey={(r) => r.proof_run_id} rowHref={(r) => `/comparisons/${r.proof_run_id}`}
          loading={runs.isLoading} error={loadFailed(runs) ? runs.error ?? true : undefined} onRetry={() => runs.refetch()} maxHeight="32rem"
          empty={<EmptyState variant="plain" icon={<Scale />} title="No table was compared yet" description="Choose a table below to find rows that are missing, too many or different in its copy." />}
        />
      </Section>
      <Section title="Schedules" description="A schedule waits while its connection is paused.">
        <Schedules query={schedules} canRequest={canRequest} />
      </Section>
      <Section title="Tables" description="Every table that a connection copies.">
        <DataTable
          caption="Tables that can be compared" data={tables.data} columns={tableColumns} rowKey={(t) => `${t.connection_id}:${t.table_ref}`}
          loading={tables.isLoading} error={loadFailed(tables) ? tables.error ?? true : undefined} onRetry={() => tables.refetch()}
          empty={<EmptyState variant="plain" icon={<Scale />} title="No connection copies a table yet" />}
        />
      </Section>
      {open && <CompareDialog table={open.table} mode={open.mode} onClose={() => setOpen(null)} />}
    </div>
  );
}

function Schedules({ query, canRequest }: { query: ReturnType<typeof useSchedules>; canRequest: boolean }) {
  const queryClient = useQueryClient();
  const [removing, setRemoving] = useState<Schedule | null>(null);
  const done = () => queryClient.invalidateQueries({ queryKey: PROOFS_KEY });
  const change = useMutation({
    mutationFn: (s: Schedule) => api.patch(`/proofs/schedules/${s.proof_schedule_id}`, { enabled: !s.enabled }),
    onSuccess: done,
    onError: (err) => notify.error("The schedule was not changed", { description: formatApiDetail(err) }),
  });
  const remove = useMutation({
    mutationFn: (s: Schedule) => api.delete(`/proofs/schedules/${s.proof_schedule_id}`),
    onSuccess: () => { setRemoving(null); return done(); },
    onError: (err) => notify.error("The schedule was not removed", { description: formatApiDetail(err) }),
  });
  const columns: DataTableColumn<Schedule>[] = [
    { id: "table", header: "Table", mobile: "primary", cell: (s) => <Where row={s} note={what(s.options)} /> },
    { id: "every", header: "Every", width: "110px", cell: (s) => hours(s.every_hours) },
    { id: "next", header: "Next", width: "120px", cell: (s) => (s.enabled ? <RelativeTime date={s.next_at} /> : "Switched off") },
    {
      id: "last", header: "Last result", width: "160px", mobile: "status",
      cell: (s) => s.last ? <Link to={`/comparisons/${s.last.proof_run_id}`}><VerdictBadge verdict={s.last.verdict} status="running" /></Link> : <span className="text-xs text-muted-foreground">None yet</span>,
    },
    {
      id: "on", header: "On", width: "70px",
      cell: (s) => <Switch checked={s.enabled} disabled={!canRequest || change.isPending} onCheckedChange={() => change.mutate(s)} aria-label={`Schedule of ${s.table_ref}`} />,
    },
  ];
  return (
    <>
      <DataTable
        caption="Schedules" data={query.data} columns={columns} rowKey={(s) => s.proof_schedule_id} loading={query.isLoading} skeletonRows={2}
        error={loadFailed(query) ? query.error ?? true : undefined} onRetry={() => query.refetch()}
        rowActions={canRequest ? (s) => <Button size="icon" variant="ghost" aria-label={`Remove the schedule of ${s.table_ref}`} onClick={() => setRemoving(s)}><Trash2 /></Button> : undefined}
        empty={<EmptyState variant="plain" icon={<CalendarClock />} title="Nothing is compared by schedule" description="With a schedule you hear about a wrong copy before somebody uses it." />}
      />
      <ConfirmDialog
        open={!!removing} onOpenChange={(o) => !o && setRemoving(null)} title="Remove this schedule?" confirmLabel="Remove" loading={remove.isPending}
        description={`${removing?.table_ref ?? ""} is no longer compared by itself. The history stays.`} onConfirm={() => (removing ? remove.mutateAsync(removing) : undefined)}
      />
    </>
  );
}
