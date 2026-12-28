import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Plus, Scale } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { useCan, useMyId } from "../api";
import { HoldDialog } from "./HoldDialog";
import { useHolds, type Hold } from "./api";

const covers = (h: Hold) => `${h.one_person ? "One person" : "Every person"}, ${h.table_ref ?? "every table"}`;

function HoldStatus({ hold }: { hold: Hold }) {
  if (hold.released_at) return <StatusBadge kind="neutral" label="Released" size="sm" />;
  if (!hold.active)
    return <StatusBadge kind="neutral" label={new Date(hold.starts_at) > new Date() ? "Not started" : "Ended"} size="sm" />;
  if (hold.release_requested_by) return <StatusBadge kind="lagging" label="Release requested" size="sm" />;
  return <StatusBadge kind="healthy" label="Applies" size="sm" />;
}

const columns: DataTableColumn<Hold>[] = [
  { id: "reason", header: "Reason", mobile: "primary", cell: (h) => <span className="line-clamp-2 whitespace-normal font-medium">{h.reason}</span> },
  { id: "covers", header: "Covers", cell: (h) => <span className="break-words">{covers(h)}</span> },
  { id: "status", header: "Status", width: "160px", mobile: "status", cell: (h) => <HoldStatus hold={h} /> },
  { id: "ends", header: "Ends", width: "120px", cell: (h) => <RelativeTime date={h.released_at ?? h.ends_at} fallback="When released" className="text-muted-foreground" /> },
];

export function HoldsTable() {
  const queryClient = useQueryClient();
  const me = useMyId();
  const canRequest = useCan("privacy:request");
  const canApprove = useCan("privacy:approve");
  const query = useHolds();
  const [adding, setAdding] = useState(false);
  const [asking, setAsking] = useState<{ hold: Hold; step: "request-release" | "release" } | null>(null);

  const move = useMutation({
    mutationFn: ({ hold, step }: NonNullable<typeof asking>) => api.post<Hold>(`/privacy/holds/${hold.legal_hold_id}/${step}`),
    onSuccess: ({ data }, { step }) => {
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      if (data.left_out_of?.length)
        notify.warning(`${data.left_out_of.length} erasure(s) had left tables out because of this hold`, {
          description: "Those people may still be in the tables. Request new erasures for them.",
        });
      else notify.success(step === "release" ? "Legal hold released" : "Release requested. Another person must confirm it");
    },
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });

  const actionsOf = (h: Hold) => {
    if (h.released_at) return null;
    if (!h.release_requested_by)
      return canRequest && <Button size="xs" variant="outline" onClick={() => setAsking({ hold: h, step: "request-release" })}>Ask to release</Button>;
    if (h.release_requested_by === me) return <span className="text-xs text-muted-foreground">Someone else must release it</span>;
    return canApprove && <Button size="xs" variant="outline" onClick={() => setAsking({ hold: h, step: "release" })}>Release</Button>;
  };
  const add = canRequest && <Button size="sm" variant="outline" onClick={() => setAdding(true)}><Plus />Set a legal hold</Button>;

  return (
    <div className="space-y-3">
      {query.data && query.data.length > 0 && <div className="flex justify-end">{add}</div>}
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Legal holds"
        data={query.data}
        columns={columns}
        rowKey={(h) => h.legal_hold_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={actionsOf}
        empty={
          <EmptyState
            variant="plain"
            icon={<Scale />}
            title="No legal holds"
            description="Set one when data must be kept, for example during a court case. Erasures it covers then wait."
            action={add}
          />
        }
      />
      {adding && <HoldDialog onClose={() => setAdding(false)} />}
      <ConfirmDialog
        open={!!asking}
        onOpenChange={(open) => !open && setAsking(null)}
        title={asking?.step === "release" ? "Release this legal hold?" : "Ask to release this legal hold?"}
        description={
          asking?.step === "release"
            ? `Approved erasures that were waiting for it continue at once. It covers: ${covers(asking.hold)}.`
            : "The hold still applies until another person releases it."
        }
        confirmLabel={asking?.step === "release" ? "Release it" : "Ask"}
        destructive={asking?.step === "release"}
        loading={move.isPending}
        onConfirm={() => (asking ? move.mutateAsync(asking) : undefined)}
      />
    </div>
  );
}
