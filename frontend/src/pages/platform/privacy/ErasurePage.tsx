import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useParams } from "react-router-dom";
import { Table2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import type { StatusKind } from "@/lib/status";
import { useCan, useModules, useMyId } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { ModuleScreen } from "../components/ModuleScreen";
import { Subject } from "../components/Subject";
import { count, sentence } from "../labels";
import { Certificate } from "./Certificate";
import { Deadline } from "./ErasuresTable";
import { LeaveOut } from "./LeaveOut";
import { Confirmations } from "./PlacesTab";
import { ENGINE, useLaws } from "./api-more";
import { PRIVACY_TEXT, ERASURE_STATUS, isClosed, tablesIn, useErasure, useReadiness, type Erasure } from "./api";

type TableRow = Erasure["tables"][number];

const TABLE_STATUS: Record<string, { kind: StatusKind; label: string }> = {
  waiting: { kind: "neutral", label: "Waiting" },
  erasing: { kind: "initial", label: "Erasing" },
  verifying: { kind: "initial", label: "Checking" },
  verified: { kind: "healthy", label: "Erased and checked" },
  failed: { kind: "failed", label: "Failed" },
};

const tableColumns: DataTableColumn<TableRow>[] = [
  {
    id: "table",
    header: "Table",
    mobile: "primary",
    cell: (t) => (
      <div className="space-y-0.5">
        <span className="block break-all font-mono text-xs font-medium">{t.table_ref}</span>
        {t.error && <span className="block whitespace-normal text-xs text-destructive">{t.error}</span>}
      </div>
    ),
  },
  { id: "in", header: "Stored in", cell: (t) => `${ENGINE[t.engine] ?? t.engine}${t.destination ? `, ${t.destination}` : ""}` },
  { id: "status", header: "Status", width: "180px", mobile: "status", cell: (t) => <StatusBadge {...(TABLE_STATUS[t.status] ?? { kind: "neutral", label: sentence(t.status) })} size="sm" /> },
  { id: "rows", header: "Rows erased", numeric: true, width: "120px", cell: (t) => formatNumber(t.rows) },
  { id: "verified", header: "Checked", width: "120px", cell: (t) => <RelativeTime date={t.verified_at} fallback="Not yet" className="text-muted-foreground" /> },
];

function progress(e: Erasure, mayDecide: boolean): AnswerText {
  const rows = e.tables.reduce((n, t) => n + (t.rows ?? 0), 0);
  const refs = new Set(e.tables.map((t) => t.table_ref)).size;
  const missed = [
    e.not_covered.length > 0 && `${count(tablesIn(e.not_covered), "table")} ${tablesIn(e.not_covered) === 1 ? "was" : "were"} not fully covered. See below.`,
    e.left_out.length > 0 && `Left out because of a legal hold: ${e.left_out.join(", ")}.`,
    e.places_open > 0 && `${count(e.places_open, "other place")} ${e.places_open === 1 ? "is" : "are"} not confirmed yet.`,
  ].filter(Boolean).join(" ") || undefined;
  switch (e.status) {
    case "requested":
      return { tone: "warning", title: mayDecide ? "Nothing is erased yet. It waits for your decision" : "Nothing is erased yet. Another person must approve this" };
    case "blocked_by_hold":
      return { tone: "warning", title: "A legal hold stops this erasure", body: "It continues when the hold is released or ends, or when the approver leaves its tables out." };
    case "completed":
      return { tone: missed ? "warning" : "success", title: `The person was erased from ${count(refs, "table")}${e.tables.length > refs ? ` in ${e.tables.length} copies` : ""}, ${count(rows, "row")} in all`, body: missed };
    case "failed":
      return { tone: "error", title: "The erasure did not finish", body: `${e.failed_because ?? "No reason was recorded."} The person may still be in some tables. Approve it again to continue.` };
    case "rejected":
      return { tone: "neutral", title: e.tables.length ? "Rejected after it had started. What was erased by then stays erased" : "Rejected. Nothing was erased" };
    default:
      return {
        tone: "info",
        title: "The erasure is running",
        body: e.waiting_because
          ? `Waiting: ${e.waiting_because}.`
          : e.waiting_for_connections.length > 0
            ? `Waiting until ${count(e.waiting_for_connections.length, "connection")} ${e.waiting_for_connections.length === 1 ? "confirms that it keeps" : "confirm that they keep"} the person out.`
            : undefined,
      };
  }
}

function ErasureContent({ id }: { id: string }) {
  const queryClient = useQueryClient();
  const me = useMyId();
  const canApprove = useCan("privacy:approve");
  const query = useErasure(id);
  const readiness = useReadiness();
  const modules = useModules();
  const laws = useLaws();
  const [asking, setAsking] = useState<"approve" | "reject" | null>(null);
  const e = query.data;

  const decide = useMutation({
    mutationFn: (step: "approve" | "reject") => api.post(`/privacy/erasures/${id}/${step}`),
    onSuccess: (_, step) => {
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      notify.success(step === "approve" ? "Approved. The erasure starts now" : "Request rejected");
    },
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });

  if (loadFailed(query))
    return <DetailLoadError error={query.error} what="Request" backTo="/privacy" backLabel="Back to privacy" onRetry={() => query.refetch()} />;
  if (!e) return <Skeleton className="h-64 w-full" />;

  const mine = e.requested_by === me;
  const canStart = e.status === "requested" || e.status === "failed";
  const mayDecide = canApprove && !mine;
  const canStop = canStart || e.status === "blocked_by_hold";
  const removesRefs = modules.data?.find((m) => m.module === "privacy")?.options.erase_may_remove_refs === true;
  const leftOut = e.left_out.filter((ref) => !readiness.data?.not_covered.some((t) => t.table_ref === ref));
  const covered = readiness.data ? readiness.data.tables - tablesIn(readiness.data.not_covered) - leftOut.length : null;

  return (
    <>
      <StaleNotice queries={[query]} />
      <Answer
        answer={progress(e, mayDecide)}
        action={
          canStop && mayDecide && (
            <div className="flex flex-wrap gap-2">
              {canStart && <Button size="sm" onClick={() => setAsking("approve")}>{e.status === "failed" ? "Approve again" : "Approve"}</Button>}
              <Button size="sm" variant="outline" onClick={() => setAsking("reject")}>Reject</Button>
            </div>
          )
        }
      />
      {canStop && mine && <p className="text-ui text-muted-foreground">You requested this, so someone else has to decide on it.</p>}
      {canStop && !mine && !canApprove && <p className="text-ui text-muted-foreground">You may not approve erasures. Ask someone who may.</p>}
      {!isClosed(e) && <LeaveOut requestId={id} mayDecide={mayDecide && (canStart || canStop)} />}
      <Section variant="panel" title="Request">
        <KeyValue
          items={[
            { label: "Status", value: <StatusBadge {...ERASURE_STATUS[e.status]} size="sm" /> },
            { label: "Requested by", value: <Subject value={`user:${e.requested_by}`} /> },
            { label: "Approved by", value: e.approved_by && <Subject value={`user:${e.approved_by}`} /> },
            { label: "Requested", value: <RelativeTime date={e.created_at} /> },
            { label: "Due", value: <Deadline erasure={e} /> },
            { label: "Law", value: laws.data?.laws.find((l) => l.law === e.law)?.name ?? "Not recorded" },
            { label: "Closed", value: <RelativeTime date={e.closed_at} fallback="Not yet" /> },
            { label: "Came from", value: { console: "This console", file: "An uploaded list", intake: "A connected system" }[e.origin] },
            { label: "Reference", value: e.reference ?? "None" },
            { label: "Reason", value: e.reason, span: "full" },
          ]}
          emptyText="Nobody yet"
        />
      </Section>
      <Section title="Tables">
        <DataTable
          caption="Tables in this erasure"
          data={e.tables}
          columns={tableColumns}
          rowKey={(t) => `${t.destination_id}:${t.table_ref}`}
          empty={
            <EmptyState
              variant="plain"
              size="sm"
              icon={<Table2 />}
              title="No table was touched"
              description={canStart ? "The tables are listed once the erasure is approved." : undefined}
            />
          }
        />
      </Section>
      {!!e.dead_letters?.reload.length && (
        <InlineAlert tone="warning" title={`Load ${count(e.dead_letters.reload.length, "table")} again`}>
          Changes that a writer had set aside could not be told apart by person, so changes of other people were removed with them. Load again: {e.dead_letters.reload.join(", ")}.
        </InlineAlert>
      )}
      {e.not_covered.length > 0 && (
        <Section variant="panel" title="Not covered" description="The erasure left these tables as they are. The person may still be in them.">
          <KeyValue layout="rows" columns={1} items={e.not_covered.map((t) => ({ label: t.table_ref, value: t.reason }))} />
        </Section>
      )}
      {e.places > 0 && (
        <Section title="Other places" description="Systems outside this product. Where a login is set up, we erase and look again. Elsewhere the person responsible says what was done."><Confirmations requestId={id} /></Section>
      )}
      {e.answer_error && <InlineAlert tone="warning" title="The system that sent this was not told the latest status">{e.answer_error}</InlineAlert>}
      {e.status === "completed" && <Certificate requestId={id} />}
      <ConfirmDialog
        open={asking === "approve"}
        onOpenChange={(open) => !open && setAsking(null)}
        title="Erase this person for good?"
        description={`Their rows are deleted from ${covered === null ? "every covered table" : count(covered, "covered table")}, together with every older version that still holds them. Queries can no longer go back to those versions. This cannot be undone.${
          readiness.data?.not_covered.length ? ` ${count(tablesIn(readiness.data.not_covered), "table")} ${tablesIn(readiness.data.not_covered) === 1 ? "is" : "are"} not reached, or not in every place. See why under Tables.` : ""
        }${leftOut.length ? ` The person stays in ${leftOut.join(", ")} because of a legal hold.` : ""
        }${removesRefs ? " Branches and tags of a table that still hold the person are deleted too, with everything else on them." : ""}`}
        confirmLabel="Erase for good"
        confirmText="erase"
        loading={decide.isPending}
        onConfirm={() => decide.mutateAsync("approve")}
      />
      <ConfirmDialog
        open={asking === "reject"}
        onOpenChange={(open) => !open && setAsking(null)}
        title="Reject this request?"
        description={
          e.tables.length
            ? "It has already started. Rows erased so far stay erased, and the person's value is dropped, so a new request is needed to continue."
            : "Nothing is erased, and the person's value is dropped. A new request is needed to try again."
        }
        confirmLabel="Reject"
        loading={decide.isPending}
        onConfirm={() => decide.mutateAsync("reject")}
      />
    </>
  );
}

export function ErasurePage() {
  const { id = "" } = useParams<{ id: string }>();
  return (
    <ModuleScreen {...PRIVACY_TEXT} title="Erasure request" back={{ to: "/privacy", label: "Privacy" }}>
      <ErasureContent id={id} />
    </ModuleScreen>
  );
}
