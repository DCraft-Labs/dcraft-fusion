import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { FileCheck } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { StatusBadge } from "@/components/ui/status-badge";
import { get, useCan } from "../api";
import { downloadFile } from "../components/download";
import { count, placeName } from "../labels";
import { AssessmentDialog } from "./AssessmentDialog";
import { ASSESSMENTS, type Assessed } from "./assessments";

const STATE: Record<Assessed["state"], { kind: StatusKind; label: string }> = {
  none: { kind: "lagging", label: "None yet" },
  changed: { kind: "failed", label: "Something changed since" },
  overdue: { kind: "failed", label: "Review date passed" },
  soon: { kind: "lagging", label: "Review soon" },
  approved: { kind: "healthy", label: "Approved" },
};
const country = (codes: string[]) => codes.map((c) => (c === "?" ? "not known" : c.toUpperCase())).join(" and ") || "not known";

const columns: DataTableColumn<Assessed>[] = [
  { id: "connection", header: "Connection", mobile: "primary", sortable: true, sortValue: (t) => t.connection, cell: (t) => <span className="font-medium">{t.connection}</span> },
  {
    id: "way",
    header: "From and to",
    cell: (t) => (
      <div className="whitespace-normal">
        {placeName(t.from)} to {placeName(t.to)}
        <div className="text-xs text-muted-foreground">Countries: {country(t.from_countries)} to {country(t.to_countries)}</div>
      </div>
    ),
  },
  {
    id: "data",
    header: "Personal data",
    cell: (t) => (
      <span className="whitespace-normal" title={t.personal_columns.slice(0, 40).join("\n")}>
        {t.personal_columns.length > 0 ? count(t.personal_columns.length, "column") : t.unchecked === 0 ? "None" : "Not checked yet"}
      </span>
    ),
  },
  {
    id: "state",
    header: "Assessment",
    mobile: "status",
    cell: (t) => (
      <div className="space-y-1">
        {t.needed || t.state !== "none" ? <StatusBadge size="sm" kind={STATE[t.state].kind} label={STATE[t.state].label} /> : <span className="text-muted-foreground">Not needed</span>}
        {t.open && <div className="text-xs text-muted-foreground">{t.open === "asked" ? "One waits for approval" : "A draft is open"}</div>}
      </div>
    ),
  },
  { id: "review", header: "Review on", sortable: true, sortValue: (t) => t.review_on ?? "", cell: (t) => t.review_on ?? <span className="text-faint">No date</span> },
];

/** Why personal data may leave a country: written by one person, approved by another. */
export function AssessmentsTable() {
  const canWrite = useCan("platform:write");
  const queryClient = useQueryClient();
  const query = useQuery({ queryKey: ASSESSMENTS, queryFn: () => get<{ alert_when_missing: boolean; transfers: Assessed[] }>("/residency/assessments") });
  const [open, setOpen] = useState<Assessed | null>(null);
  const needed = useMutation({
    mutationFn: (on: boolean) => api.put("/residency/assessments/needed", { needed: on }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ASSESSMENTS }),
    onError: (error) => notify.error(formatApiDetail(error)),
  });
  const on = query.data?.alert_when_missing;
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="max-w-3xl text-ui text-muted-foreground">
          Transfers of personal data that leave a country, or may. The questions are a template and not legal advice: a lawyer must check them and your answers. A missing assessment never stops a connection.
        </p>
        {canWrite && query.data && (
          <Button size="sm" variant="outline" loading={needed.isPending} onClick={() => needed.mutate(!on)}>{on ? "Stop alerts for missing ones" : "Alert when one is missing"}</Button>
        )}
      </div>
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Assessments of transfers"
        data={query.data?.transfers}
        columns={columns}
        rowKey={(t) => `${t.connection_id}:${t.place}`}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canWrite ? (t) => (
          <div className="flex gap-1">
            {t.approved_id && <Button size="xs" variant="outline" aria-label={`Export the assessment of ${t.connection}`} onClick={() => downloadFile(`/residency/assessments/${t.approved_id}/export`, "transfer-assessment.html")}>Export</Button>}
            <Button size="xs" variant="outline" aria-label={`Open the assessment of ${t.connection} to ${t.to}`} onClick={() => setOpen(t)}>{t.open === "asked" ? "Look" : t.open || t.state !== "none" ? "Edit" : "Write"}</Button>
          </div>
        ) : undefined}
        empty={<EmptyState variant="plain" icon={<FileCheck />} title="No personal data leaves a country" description="A transfer appears here when personal data, or columns nobody checked, go to another country or to a place nobody knows." />}
      />
      {open && <AssessmentDialog transfer={open} onClose={() => setOpen(null)} />}
    </div>
  );
}
