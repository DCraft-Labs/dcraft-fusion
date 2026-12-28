import { useState } from "react";
import { RotateCcw, Trash2 } from "lucide-react";
import { Drawer } from "@/pages/connections/detail/Drawer";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { SkeletonText } from "@/components/ui/skeleton";
import { formatNumber } from "@/lib/utils";
import { CHANGES_PAGE, useSingleChanges, type DlqDetail } from "./api";
import type { ChangeAction } from "./use-change-actions";

interface SingleChangesProps {
  detail: DlqDetail;
  /** Null: closed. */
  reason: string | null;
  onClose: () => void;
  onAction: (action: ChangeAction) => void;
  pending: boolean;
}

/** The messages behind one reason, each with its own buttons. Values of rows are never shown. */
export function SingleChanges({ detail, reason, onClose, onAction, pending }: SingleChangesProps) {
  // The ids after which each page starts, so that one can also go back.
  const [pages, setPages] = useState<string[]>([]);
  const query = useSingleChanges(detail.connection_id, reason, pages.at(-1));
  const { data } = query;
  const close = () => {
    setPages([]);
    onClose();
  };

  return (
    <Drawer open={reason !== null} onClose={close} title="Single messages" description={reason || "No reason was recorded"}>
      {query.isError && !data ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load the messages" error={query.error} onRetry={() => query.refetch()} retrying={query.isFetching} />
      ) : !data ? (
        <SkeletonText lines={6} />
      ) : data.length === 0 ? (
        <p className="text-ui text-muted-foreground">No messages are left here.</p>
      ) : (
        <ul className="divide-y divide-border-subtle rounded-lg border border-border bg-card">
          {data.map((m) => {
            const act = (kind: ChangeAction["kind"]) => onAction({ kind, choice: { id: m.id }, count: 1, tables: m.table_ref ?? "the table" });
            return (
              <li key={m.id} className="flex flex-wrap items-center gap-2 px-3 py-2.5">
                <div className="min-w-0 flex-1 basis-48">
                  <span className="block truncate font-mono text-xs font-medium" title={m.table_ref ?? undefined}>{m.table_ref ?? "unknown table"}</span>
                  <span className="block text-xs text-muted-foreground">
                    {m.usable ? `${formatNumber(m.rows)} row${m.rows === 1 ? "" : "s"} · ` : "Cannot be sent again · "}
                    <RelativeTime date={m.at} />
                  </span>
                </div>
                {m.usable && (
                  <Button size="xs" variant="outline" disabled={pending} onClick={() => act(m.needs_force ? "force" : "replay")}>
                    <RotateCcw />
                    {m.needs_force ? "Send anyway" : "Send again"}
                  </Button>
                )}
                <Button size="xs" variant="ghost" disabled={pending} onClick={() => act("discard")}>
                  <Trash2 />
                  Drop
                </Button>
              </li>
            );
          })}
        </ul>
      )}
      {(pages.length > 0 || data?.length === CHANGES_PAGE) && (
        <div className="flex justify-between">
          <Button size="sm" variant="outline" disabled={!pages.length} onClick={() => setPages((p) => p.slice(0, -1))}>
            Previous
          </Button>
          <Button size="sm" variant="outline" disabled={data?.length !== CHANGES_PAGE} onClick={() => setPages((p) => [...p, data!.at(-1)!.id])}>
            Next
          </Button>
        </div>
      )}
    </Drawer>
  );
}
