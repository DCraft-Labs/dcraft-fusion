import { useState } from "react";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { useCan } from "../api";
import { useDecide, type Hold } from "./api";

/** Changes of tables that hold the source until a person decides. */
export function WaitingChanges({ connectionId, holds }: { connectionId: string; holds: Hold[] }) {
  const canDecide = useCan("connections:update");
  const decide = useDecide(connectionId);
  const [reload, setReload] = useState<Hold | null>(null);
  return (
    <>
      {holds.map((hold) => (
        <InlineAlert
          key={hold.hold_id}
          tone="warning"
          title={`${hold.table} changed. Nothing is copied until you decide.`}
          className="shrink-0"
          action={
            canDecide && (
              <span className="flex flex-wrap gap-2">
                <Button size="sm" variant="outline" disabled={decide.isPending} onClick={() => setReload(hold)}>Load again</Button>
                <Button size="sm" loading={decide.isPending && decide.variables?.hold.hold_id === hold.hold_id && decide.variables.decision === "continue"} disabled={decide.isPending} onClick={() => decide.mutate({ hold, decision: "continue" })}>Continue</Button>
              </span>
            )
          }
        >
          <ul className="list-inside list-disc">{hold.changes.map((c) => <li key={c.text}>{c.text}</li>)}</ul>
          <p className="mt-1 text-xs text-muted-foreground">
            Waiting since <RelativeTime date={hold.opened_at} />. {hold.time_left}
          </p>
        </InlineAlert>
      ))}
      <ConfirmDialog
        open={!!reload}
        onOpenChange={(open) => !open && setReload(null)}
        title={`Load ${reload?.table} again?`}
        description="The change is accepted and every row of this table is copied again. Changes keep arriving meanwhile, and rows that are gone at the source leave the copy at the end."
        confirmLabel="Load again"
        destructive={false}
        loading={decide.isPending}
        onConfirm={() => (reload ? decide.mutateAsync({ hold: reload, decision: "reload" }) : undefined)}
      />
    </>
  );
}
