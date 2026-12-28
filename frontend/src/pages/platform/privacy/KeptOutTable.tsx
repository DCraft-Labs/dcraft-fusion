import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { ShieldCheck } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { CopyableId } from "@/components/ui/copyable-id";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { useCan, useMyId } from "../api";
import { count } from "../labels";
import { useKeptOut, type KeptOut } from "./api";

const columns: DataTableColumn<KeptOut>[] = [
  { id: "person", header: "Person (hash)", mobile: "primary", cell: (p) => <CopyableId value={p.person_hash} label="hash" /> },
  { id: "table", header: "Table", mono: true, sortable: true, sortValue: (p) => p.table_ref, cell: (p) => (
    <div className="space-y-0.5">
      <span className="block break-all">{p.table_ref}</span>
      {p.carried_from && <span className="block whitespace-normal font-sans text-xs text-muted-foreground">Erased from {p.carried_from}, which has the same source</span>}
    </div>
  ) },
  {
    id: "held",
    header: "Changes kept out",
    numeric: true,
    width: "150px",
    sortable: true,
    sortValue: (p) => p.held_changes,
    cell: (p) => formatNumber(p.held_changes),
  },
  { id: "last", header: "Last one", width: "110px", cell: (p) => <RelativeTime date={p.last_held_at} className="text-muted-foreground" /> },
  { id: "since", header: "Since", width: "110px", sortable: true, sortValue: (p) => p.since, cell: (p) => <RelativeTime date={p.since} className="text-muted-foreground" /> },
];

export function KeptOutTable() {
  const queryClient = useQueryClient();
  const me = useMyId();
  const canRequest = useCan("privacy:request");
  const canApprove = useCan("privacy:approve");
  const query = useKeptOut();
  const [releasing, setReleasing] = useState<KeptOut | null>(null);
  const [reload, setReload] = useState<{ connectionId: string; tableRef: string; held: number } | null>(null);

  const ask = useMutation({
    mutationFn: (p: KeptOut) => api.post<KeptOut>(`/privacy/suppressed/${p.suppressed_person_id}/request-release`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      notify.success("Asked. Another person must confirm it");
    },
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });
  const actionsOf = (p: KeptOut) => {
    if (!p.release_requested_by) return canRequest && <Button size="xs" variant="outline" onClick={() => setReleasing(p)}>Ask to let in again</Button>;
    if (p.release_requested_by === me) return <span className="text-xs text-muted-foreground">Someone else must confirm it</span>;
    return canApprove && <Button size="xs" variant="outline" onClick={() => setReleasing(p)}>Let in again</Button>;
  };
  const asking = !releasing?.release_requested_by;

  const release = useMutation({
    mutationFn: (p: KeptOut) =>
      api.post<KeptOut & { reload_needed: boolean }>(`/privacy/suppressed/${p.suppressed_person_id}/release`).then((r) => r.data),
    onSuccess: (r) => {
      queryClient.invalidateQueries({ queryKey: ["platform", "privacy"] });
      notify.success(`New changes of this person reach ${r.table_ref} again`);
      setReload(r.reload_needed ? { connectionId: r.connection_id, tableRef: r.table_ref, held: r.held_changes } : null);
    },
    onError: (err) => notify.error("Couldn't let this person in", { description: formatApiDetail(err) }),
  });

  return (
    <div className="space-y-3">
      <StaleNotice queries={[query]} />
      {reload && (
        <InlineAlert
          tone="warning"
          title={`Load ${reload.tableRef} again to complete it`}
          onDismiss={() => setReload(null)}
          action={<Button asChild size="sm" variant="outline"><Link to={`/connections/${reload.connectionId}`}>Open the connection</Link></Button>}
        >
          {count(reload.held, "change")} of this person {reload.held === 1 ? "was" : "were"} counted but not stored, so only a new load brings {reload.held === 1 ? "it" : "them"} in.
        </InlineAlert>
      )}
      <DataTable
        caption="People kept out of the lake"
        data={query.data}
        columns={columns}
        rowKey={(p) => p.suppressed_person_id}
        defaultSort={{ id: "since", desc: true }}
        mobileFacts={4}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={actionsOf}
        empty={
          <EmptyState
            variant="plain"
            icon={<ShieldCheck />}
            title="Nobody is kept out"
            description="After an erasure the source may still send changes about that person. They are stopped before the lake, and counted here."
          />
        }
      />
      <ConfirmDialog
        open={!!releasing}
        onOpenChange={(open) => !open && setReleasing(null)}
        title={asking ? "Ask to let this erased person in again?" : "Let this erased person in again?"}
        description={
          asking
            ? "They stay out until another person confirms it. Ask only if they want to come back or the erasure was a mistake."
            : `New changes about them are written to ${releasing?.table_ref} from now on. Do this only if they asked to come back or the erasure was a mistake.`
        }
        confirmLabel={asking ? "Ask" : "Let in again"}
        loading={release.isPending || ask.isPending}
        onConfirm={() => (releasing ? (asking ? ask : release).mutateAsync(releasing) : undefined)}
      />
    </div>
  );
}
