import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { get } from "../api";
import { count } from "../labels";
import { useSend } from "./api-more";

interface HoldsOfRequest {
  holds: { legal_hold_id: string; table_ref: string | null; reason: string }[];
  tables: string[];
  left_out: string[];
  blocks_everything: boolean;
}

/** Holds in the way of a request. The approver can leave their tables out and erase from the others. */
export function LeaveOut({ requestId, mayDecide }: { requestId: string; mayDecide: boolean }) {
  const holds = useQuery({ queryKey: ["platform", "privacy", "holds-of", requestId], queryFn: () => get<HoldsOfRequest>(`/privacy/erasures/${requestId}/holds`) }).data;
  const [asking, setAsking] = useState(false);
  const send = useSend("Left out. The certificate will name these tables and the reason");
  if (!holds?.holds.length) return null;
  const open = holds.tables.filter((t) => !holds.left_out.includes(t));
  const names = holds.tables.join(", ");
  return (
    <>
      <InlineAlert
        tone="warning"
        title={open.length || holds.blocks_everything ? `${count(holds.holds.length, "legal hold")} in the way` : "Tables under a legal hold are left out"}
        action={mayDecide && !holds.blocks_everything && open.length > 0 && <Button size="sm" variant="outline" onClick={() => setAsking(true)}>Leave these tables out</Button>}
      >
        {holds.blocks_everything
          ? "A hold covers every table, so nothing can be erased until it is released."
          : open.length
            ? `It covers ${names}. Nothing is erased while it applies, unless the approver leaves ${holds.tables.length === 1 ? "this table" : "these tables"} out.`
            : `Not erased: ${names}. Request a new erasure when the hold is released.`}
      </InlineAlert>
      <ConfirmDialog
        open={asking}
        onOpenChange={setAsking}
        title={`Erase from all tables except ${count(holds.tables.length, "table")}?`}
        description={`The person stays in ${names}, and new data about them goes on arriving there. When the hold is released, a new request is needed for ${holds.tables.length === 1 ? "it" : "them"}.`}
        confirmLabel="Leave them out"
        loading={send.isPending}
        onConfirm={() => send.mutateAsync({ path: `/privacy/erasures/${requestId}/leave-out`, body: { table_refs: holds.tables } })}
      />
    </>
  );
}
