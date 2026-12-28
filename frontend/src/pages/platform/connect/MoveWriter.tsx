import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { useWriterState } from "./api";

/** PostgreSQL destinations of older versions get nothing until they are handed to the present writer. */
export function MoveWriter({ destinationId, name }: { destinationId: string; name: string }) {
  const queryClient = useQueryClient();
  const [asking, setAsking] = useState(false);
  const { data } = useWriterState(destinationId, true);

  const move = useMutation({
    mutationFn: () => api.post<{ loading_again: string[]; message: string }>(`/connect/destinations/${destinationId}/move`).then((r) => r.data),
    onSuccess: (done) => {
      for (const key of ["connect", "destinations", "connections", "alerts"]) queryClient.invalidateQueries({ queryKey: [key] });
      notify.success("Destination moved", { description: done.message });
    },
  });

  if (!data?.needs_move) return null;
  return (
    <>
      <InlineAlert
        tone="error"
        title="This destination needs to be moved: nothing is written to it"
        action={
          <Button size="sm" onClick={() => setAsking(true)}>
            Move to the present writer
          </Button>
        }
      >
        <p>It was set up for the older PostgreSQL writer, which does not run any more. Until it is moved, the other connections of the same sources get no changes either.</p>
        {data.connections.length > 0 && <p className="mt-1">Waiting: {data.connections.join(", ")}</p>}
      </InlineAlert>
      <ConfirmDialog
        open={asking}
        onOpenChange={(open) => {
          setAsking(open);
          if (!open) move.reset();
        }}
        title={`Move ${name} to the present writer?`}
        description="The tables of its active connections are loaded again, and later changes follow. You cannot move it back."
        confirmLabel="Move and load again"
        destructive={false}
        loading={move.isPending}
        onConfirm={() => move.mutateAsync()}
      >
        <ul className="list-disc space-y-1.5 pl-5 text-ui text-muted-foreground">
          <li>Rows that the source does not have are removed from these tables. That includes rows another program wrote there.</li>
          <li>The columns _cdc_op, _cdc_ts and _cdc_loaded_at stay, but they are not updated any more.</li>
        </ul>
        {move.isError && (
          <InlineAlert tone="error" title="It was not moved">
            {formatApiDetail(move.error)}
          </InlineAlert>
        )}
      </ConfirmDialog>
    </>
  );
}
