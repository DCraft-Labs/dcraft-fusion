import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import type { DlqDetail } from "./api";

export interface ChangeAction {
  kind: "replay" | "force" | "discard";
  /** All messages with this reason, or one message. */
  choice: { reason: string } | { id: string };
  count: number;
  tables: string;
}

export const messages = (n: number) => `${formatNumber(n)} message${n === 1 ? "" : "s"}`;

/** Sends messages again or drops them, and asks first where that can do harm. */
export function useChangeActions(detail: DlqDetail) {
  const queryClient = useQueryClient();
  const [asking, setAsking] = useState<ChangeAction | null>(null);
  const [why, setWhy] = useState("");

  const run = useMutation({
    mutationFn: async ({ kind, choice }: ChangeAction) => {
      const base = `/dlq/${detail.connection_id}/changes`;
      if (kind === "discard") {
        const { data } = await api.post<{ discarded: number }>(`${base}/discard`, { ...choice, why: why.trim() });
        return `Dropped ${messages(data.discarded)}`;
      }
      const { data } = await api.post<{ queued: number }>(`${base}/replay`, { ...choice, force: kind === "force" });
      return data.queued
        ? `Asked the ${detail.writer} to try ${messages(data.queued)} again`
        : "Nothing was sent: the rows may have changed again since";
    },
    onSuccess: (text) => {
      queryClient.invalidateQueries({ queryKey: ["dlq"] });
      setAsking(null);
      notify.success(text);
    },
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });

  const start = (action: ChangeAction) => {
    if (action.kind === "replay") return run.mutate(action);
    setWhy("");
    setAsking(action);
  };
  const confirm = () => (asking ? run.mutateAsync(asking) : undefined);
  const close = (open: boolean) => !open && setAsking(null);

  const dialogs = (
    <>
      <ConfirmDialog
        open={asking?.kind === "force"}
        onOpenChange={close}
        title={`Send ${messages(asking?.count ?? 0)} again?`}
        description={`It is not known whether these rows changed again since. If they did, the older values replace the newer ones in ${asking?.tables}. Loading the table again is safer.`}
        confirmLabel="Send anyway"
        loading={run.isPending}
        onConfirm={confirm}
      />
      <ConfirmDialog
        open={asking?.kind === "discard"}
        onOpenChange={close}
        title={`Drop ${messages(asking?.count ?? 0)}?`}
        description={`Their changes never reach the destination, and ${asking?.tables} will differ from the source until the table is loaded again. This cannot be undone.`}
        confirmLabel="Drop them"
        confirmDisabled={why.trim().length < 3}
        loading={run.isPending}
        onConfirm={confirm}
      >
        <div className="space-y-1">
          <Label htmlFor="drop-why">Why they are dropped</Label>
          <Input id="drop-why" value={why} maxLength={500} onChange={(e) => setWhy(e.target.value)} placeholder="Test rows, not needed" />
          <p className="text-xs text-muted-foreground">Kept in the evidence log with your name.</p>
        </div>
      </ConfirmDialog>
    </>
  );
  return { start, pending: run.isPending, dialogs };
}
