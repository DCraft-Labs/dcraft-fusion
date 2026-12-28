import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, RotateCcw, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { notify } from "@/lib/toast";
import type { DlqDetail, FailedLoad } from "./api";

const COLUMNS: DataTableColumn<FailedLoad>[] = [
  {
    id: "table",
    header: "Table",
    mobile: "primary",
    sortable: true,
    sortValue: (l) => l.table,
    cell: (l) => <span className="font-medium">{l.table ?? "Unknown table"}</span>,
  },
  {
    id: "reason",
    header: "Reason",
    mobile: "secondary",
    cell: (l) => <span className="block whitespace-normal break-words text-muted-foreground">{l.reason}</span>,
  },
  {
    id: "at",
    header: "Gave up",
    width: "110px",
    mobile: "secondary",
    cell: (l) => <RelativeTime date={l.at} className="text-muted-foreground" />,
  },
];

export function FailedLoads({ detail }: { detail: DlqDetail }) {
  const queryClient = useQueryClient();
  const [dropping, setDropping] = useState<FailedLoad | null>(null);
  const path = (load: FailedLoad) => `/dlq/${detail.connection_id}/loads/${encodeURIComponent(load.task_id)}`;
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["dlq"] });

  const retry = useMutation({
    mutationFn: (load: FailedLoad) => api.post(`${path(load)}/retry`),
    onSuccess: () => {
      refresh();
      notify.success("Back in the load queue");
    },
    onError: (err) => notify.error("Could not try it again", { description: formatApiDetail(err) }),
  });
  const drop = useMutation({
    mutationFn: (load: FailedLoad) => api.delete(path(load)),
    onSuccess: () => {
      refresh();
      setDropping(null);
      notify.success("Removed from the list");
    },
    onError: (err) => notify.error("Could not remove it", { description: formatApiDetail(err) }),
  });

  return (
    <>
      <DataTable
        caption="Failed parts of a first load"
        data={detail.loads}
        columns={COLUMNS}
        rowKey={(l) => l.task_id}
        rowActions={(l) => (
          <div className="flex flex-wrap justify-end gap-2">
            {l.can_retry && (
              <Button
                size="xs"
                variant="outline"
                aria-label={`Load ${l.table ?? "this part"} again`}
                disabled={retry.isPending}
                onClick={() => retry.mutate(l)}
              >
                <RotateCcw />
                Try again
              </Button>
            )}
            <Button
              size="xs"
              variant="ghost"
              aria-label={`Drop ${l.table ?? "this part"}`}
              disabled={drop.isPending}
              onClick={() => setDropping(l)}
            >
              <Trash2 />
              Drop
            </Button>
          </div>
        )}
        empty={
          <EmptyState
            variant="plain"
            size="sm"
            icon={<CheckCircle2 />}
            title="No failed loads"
            description="No part of a first load has run out of retries for this connection."
          />
        }
      />
      <ConfirmDialog
        open={!!dropping}
        onOpenChange={(open) => !open && setDropping(null)}
        title="Drop this part of the load?"
        description={`Its rows of ${dropping?.table ?? "the table"} stay missing at the destination until the table is loaded again. This cannot be undone.`}
        confirmLabel="Drop it"
        loading={drop.isPending}
        onConfirm={() => (dropping ? drop.mutateAsync(dropping) : undefined)}
      />
    </>
  );
}
