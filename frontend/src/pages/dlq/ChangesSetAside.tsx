import { useState } from "react";
import { CheckCircle2, List, RotateCcw, Trash2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { formatNumber } from "@/lib/utils";
import { SingleChanges } from "./SingleChanges";
import type { ChangeGroup, DlqDetail } from "./api";
import { messages, useChangeActions, type ChangeAction } from "./use-change-actions";

/** The server picks messages by reason or by table, not both, so rows are one reason each. */
interface ReasonRow {
  reason: string;
  tables: string;
  count: number;
  needsForce: number;
  notUsable: number;
  lastAt: string;
}

function byReason(groups: ChangeGroup[]): ReasonRow[] {
  const rows = new Map<string, ReasonRow & { names: Set<string> }>();
  for (const g of groups) {
    const row = rows.get(g.reason) ?? { reason: g.reason, tables: "", count: 0, needsForce: 0, notUsable: 0, lastAt: g.last_at, names: new Set() };
    row.count += g.count;
    row.needsForce += g.needs_force;
    row.notUsable += g.not_usable;
    if (g.last_at > row.lastAt) row.lastAt = g.last_at;
    row.names.add(g.table_ref ?? "unknown table");
    rows.set(g.reason, row);
  }
  return [...rows.values()].map(({ names, ...row }) => ({ ...row, tables: [...names].sort().join(", ") }));
}

export function ChangesSetAside({ detail }: { detail: DlqDetail }) {
  const { start, pending, dialogs } = useChangeActions(detail);
  const [listed, setListed] = useState<string | null>(null);

  const pick = (row: ReasonRow, kind: ChangeAction["kind"]) => {
    const usable = row.count - row.notUsable;
    const count = kind === "discard" ? row.count : kind === "force" ? usable : usable - row.needsForce;
    start({ kind, choice: { reason: row.reason }, tables: row.tables, count });
  };

  const columns: DataTableColumn<ReasonRow>[] = [
    {
      id: "reason",
      header: "Reason",
      mobile: "primary",
      cell: (r) => (
        <div className="space-y-0.5">
          <span className="block whitespace-normal break-words font-medium">{r.reason || "No reason was recorded"}</span>
          <span className="block whitespace-normal break-words text-xs text-muted-foreground">{r.tables}</span>
          {r.notUsable > 0 && (
            <span className="block whitespace-normal text-xs text-[var(--status-lagging)]">
              {messages(r.notUsable)} cannot be sent again. Load the table again, then drop them.
            </span>
          )}
        </div>
      ),
    },
    {
      id: "count",
      header: "Messages",
      width: "100px",
      numeric: true,
      mobile: "secondary",
      cell: (r) => formatNumber(r.count),
    },
    {
      id: "last",
      header: "Latest",
      width: "110px",
      mobile: "secondary",
      cell: (r) => <RelativeTime date={r.lastAt} className="text-muted-foreground" />,
    },
  ];

  return (
    <div className="space-y-3">
      {!detail.changes_complete && (
        <InlineAlert tone="info">
          {messages(detail.changes_total)} are waiting. The counts below cover only the oldest of them.
        </InlineAlert>
      )}
      <DataTable
        caption="Changes set aside, by reason"
        data={byReason(detail.changes)}
        columns={columns}
        rowKey={(r) => r.reason}
        rowActions={(r) => (
          <div className="flex justify-end gap-2 whitespace-nowrap max-sm:flex-col max-sm:items-end">
            {r.count - r.notUsable > r.needsForce ? (
              <Button size="xs" variant="outline" disabled={pending} onClick={() => pick(r, "replay")}>
                <RotateCcw />
                Send again
              </Button>
            ) : r.count > r.notUsable ? (
              <Button size="xs" variant="outline" disabled={pending} onClick={() => pick(r, "force")}>
                <RotateCcw />
                Send anyway
              </Button>
            ) : null}
            {detail.can_list && (
              <Button size="xs" variant="ghost" onClick={() => setListed(r.reason)}>
                <List />
                Show each
              </Button>
            )}
            <Button size="xs" variant="ghost" disabled={pending} onClick={() => pick(r, "discard")}>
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
            title="No changes are set aside"
            description={`Every change the ${detail.writer} received for this connection could be used.`}
          />
        }
      />
      <SingleChanges detail={detail} reason={listed} onClose={() => setListed(null)} onAction={start} pending={pending} />
      {dialogs}
    </div>
  );
}
