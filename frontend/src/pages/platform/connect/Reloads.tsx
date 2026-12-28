import { useState } from "react";
import { RotateCcw } from "lucide-react";
import { FooterAction, TABLE, TD, TH } from "@/components/charts/panel";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { formatNumber } from "@/lib/utils";
import { Drawer } from "@/pages/connections/detail/Drawer";
import type { Reload } from "./api";

/** After a pause the tables are loaded again, and rows that are gone at the source are removed. */
export function ReloadsBar({ reloads }: { reloads: Reload[] }) {
  const [open, setOpen] = useState(false);
  if (!reloads.length) return null;
  const removed = reloads.reduce((sum, r) => sum + r.removed, 0);
  const kept = reloads.filter((r) => r.kept_because).length;
  return (
    <>
      <div className="flex min-h-11 shrink-0 items-center gap-2 rounded-lg border border-border bg-card px-4 text-ui">
        <RotateCcw className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
        <b className="whitespace-nowrap font-semibold">Loaded again</b>
        <span className="num min-w-0 truncate text-muted-foreground">
          {formatNumber(removed)} old row{removed === 1 ? "" : "s"} removed
          {kept > 0 && <span className="text-[var(--status-lagging)]">{` · not checked in ${formatNumber(kept)} of ${formatNumber(reloads.length)} tables`}</span>}
          <span className="max-sm:hidden">
            {" · "}
            <RelativeTime date={reloads[0].ended_at} />
          </span>
        </span>
        <span className="ml-auto">
          <FooterAction onClick={() => setOpen(true)}>Details</FooterAction>
        </span>
      </div>
      <ReloadsDrawer open={open} onClose={() => setOpen(false)} reloads={reloads} />
    </>
  );
}

export function ReloadsDrawer({ open, onClose, reloads }: { open: boolean; onClose: () => void; reloads: Reload[] }) {
  return (
    <Drawer
      open={open}
      onClose={onClose}
      title="Tables that were loaded again"
      description="After a pause every table is loaded again. Rows that were deleted at the source meanwhile are then removed from the destination."
    >
      {reloads
        .filter((r) => r.kept_because)
        .map((r) => (
          <InlineAlert key={r.table_ref} tone="warning" title={`${r.table_ref}: old rows were not removed`}>
            {r.kept_because}
          </InlineAlert>
        ))}
      <table className={TABLE}>
        <caption className="sr-only">The last reload of each table</caption>
        <thead>
          <tr>
            <th className={TH}>Table at the destination</th>
            <th className={`${TH} w-32 text-right`}>Rows removed</th>
            <th className={`${TH} w-32 text-right max-sm:hidden`}>Finished</th>
          </tr>
        </thead>
        <tbody>
          {reloads.map((r) => (
            <tr key={r.table_ref}>
              <td className={`${TD} font-mono text-xs [overflow-wrap:anywhere]`}>{r.table_ref}</td>
              <td className={`${TD} num text-right`}>{r.kept_because ? "Not checked" : formatNumber(r.removed)}</td>
              <td className={`${TD} text-right text-muted-foreground max-sm:hidden`}>
                <RelativeTime date={r.ended_at} />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </Drawer>
  );
}
