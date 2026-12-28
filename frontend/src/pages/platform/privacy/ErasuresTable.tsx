import { useState } from "react";
import { UserX } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { useCan, useMyId } from "../api";
import { Subject } from "../components/Subject";
import { ERASURE_STATUS, isClosed, useErasures, type Erasure } from "./api";
import { useSend } from "./api-more";

export function Deadline({ erasure }: { erasure: Erasure }) {
  if (isClosed(erasure)) return <span className="text-faint">Closed</span>;
  const late = new Date(erasure.deadline) < new Date();
  return (
    <span className={late ? "font-medium text-destructive" : "text-muted-foreground"}>
      {late && "Overdue, "}
      <RelativeTime date={erasure.deadline} />
    </span>
  );
}

const columns: DataTableColumn<Erasure>[] = [
  {
    id: "reason",
    header: "Request",
    mobile: "primary",
    cell: (e) => <span className="line-clamp-2 whitespace-normal font-medium">{e.reason || "No reason given"}</span>,
  },
  { id: "status", header: "Status", width: "190px", mobile: "status", cell: (e) => <StatusBadge {...ERASURE_STATUS[e.status]} size="sm" /> },
  { id: "by", header: "Requested by", hideBelow: "lg", cell: (e) => <Subject value={`user:${e.requested_by}`} /> },
  {
    id: "rows",
    header: "Rows erased",
    numeric: true,
    width: "110px",
    cell: (e) => (e.tables.length ? formatNumber(e.tables.reduce((n, t) => n + (t.rows ?? 0), 0)) : "—"),
  },
  { id: "created", header: "Requested", width: "110px", sortable: true, sortValue: (e) => e.created_at, cell: (e) => <RelativeTime date={e.created_at} className="text-muted-foreground" /> },
  { id: "deadline", header: "Due", width: "140px", sortable: true, sortValue: (e) => (isClosed(e) ? null : e.deadline), cell: (e) => <Deadline erasure={e} /> },
];

export function ErasuresTable() {
  const query = useErasures();
  const me = useMyId();
  const canApprove = useCan("privacy:approve");
  const [asking, setAsking] = useState(false);
  const approve = useSend<{ approved: string[]; refused: { reason: string }[] }>("");
  const waiting = (canApprove ? query.data ?? [] : []).filter((e) => e.status === "requested" && e.requested_by !== me);
  return (
    <div className="space-y-3">
      {waiting.length > 1 && (
        <div className="flex justify-end"><Button size="sm" variant="outline" onClick={() => setAsking(true)}>Approve all {waiting.length} that wait for you</Button></div>
      )}
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Erasure requests"
        data={query.data}
        columns={columns}
        rowKey={(e) => e.erasure_request_id}
        rowHref={(e) => `/privacy/${e.erasure_request_id}`}
        defaultSort={{ id: "created", desc: true }}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<UserX />}
            title="No erasure was requested yet"
            description="When a person asks to be forgotten, request an erasure. Someone else approves it, and you get a certificate of what was removed and checked."
          />
        }
      />
      <ConfirmDialog
        open={asking}
        onOpenChange={setAsking}
        title={`Erase ${waiting.length} people for good?`}
        description="Every one of them is deleted from every covered table, together with older versions that still hold them. This cannot be undone."
        confirmLabel="Erase for good"
        confirmText="erase"
        loading={approve.isPending}
        onConfirm={async () => {
          const done = await approve.mutateAsync({ path: "/privacy/erasures/approve-many", body: { erasure_request_ids: waiting.map((e) => e.erasure_request_id) } });
          if (done.refused.length) notify.warning(`${done.approved.length} approved, ${done.refused.length} not`, { description: done.refused[0].reason });
          else notify.success(`${done.approved.length} approved. They start within a minute`);
        }}
      />
    </div>
  );
}
