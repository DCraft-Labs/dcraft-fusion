import { format, isToday } from "date-fns";
import { OpCounts } from "@/components/charts/change-tape";
import { PanelNote, TABLE, TD, TH } from "@/components/charts/panel";
import { KeyValue } from "@/components/ui/key-value";
import { formatDuration, formatNumber } from "@/lib/utils";
import type { ActivityCommit } from "./live-data";
import { formatExact } from "@/lib/relative";

function at(iso: string) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  return format(d, isToday(d) ? "HH:mm:ss" : "MMM d HH:mm");
}

const took = (ms: number | null | undefined) => (typeof ms === "number" ? formatDuration(ms / 1000) : "not reported");

/** The sink's recent commits, newest first. A row opens its per-table counts in the drawer. */
export function CommitLog({
  commits,
  note,
  onOpen,
  detailed = false,
}: {
  commits: ActivityCommit[];
  note?: string;
  onOpen: (commit: ActivityCommit) => void;
  detailed?: boolean;
}) {
  if (commits.length === 0) return <PanelNote>{note ?? "No commits reported yet."}</PanelNote>;
  return (
    <table className={TABLE}>
      <caption className="sr-only">Recent commits, newest first</caption>
      <thead>
        <tr>
          <th className={`${TH} w-24`}>Commit</th>
          <th className={`${TH} w-24`}>Time</th>
          {detailed && <th className={`${TH} @max-[640px]:hidden`}>Tables</th>}
          <th className={TH}>Rows</th>
          <th className={`${TH} w-24 text-right @max-[420px]:hidden`}>Took</th>
        </tr>
      </thead>
      <tbody>
        {commits.map((c) => (
          <tr key={c.seq} onClick={() => onOpen(c)} className="cursor-pointer hover:bg-surface-3">
            <td className={TD}>
              <button
                type="button"
                className="font-mono text-xs hover:underline"
                title="Commit number since the writer last started (starts again at 1 when the writer restarts)"
                onClick={(e) => (e.stopPropagation(), onOpen(c))}
              >
                #{c.seq}
              </button>
            </td>
            <td className={`${TD} num whitespace-nowrap`}>{at(c.at)}</td>
            {detailed && (
              <td className={`${TD} truncate whitespace-nowrap text-muted-foreground @max-[640px]:hidden`}>
                {c.tables?.length ? `${c.tables_total ?? c.tables.length} · ${c.tables.map((t) => t.table).join(", ")}` : "—"}
              </td>
            )}
            <td className={`${TD} truncate whitespace-nowrap`}>
              <OpCounts exact inserts={c.inserts} updates={c.updates} deletes={c.deletes} />
            </td>
            <td className={`${TD} num whitespace-nowrap text-right @max-[420px]:hidden`}>{took(c.duration_ms)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function CommitDetail({ commit }: { commit: ActivityCommit }) {
  return (
    <>
      <KeyValue
        layout="rows"
        items={[
          { label: "Committed", value: formatExact(commit.at) },
          { label: "Took", value: took(commit.duration_ms) },
          {
            label: "Change events",
            value: <OpCounts exact inserts={commit.inserts} updates={commit.updates} deletes={commit.deletes} />,
          },
        ]}
      />
      {!!commit.tables_total && commit.tables_total > (commit.tables?.length ?? 0) && (
        <p className="text-ui text-muted-foreground">
          Showing {formatNumber(commit.tables?.length ?? 0)} of {formatNumber(commit.tables_total)} tables.
        </p>
      )}
      {commit.tables?.length ? (
        <table className={TABLE}>
          <caption className="sr-only">Rows per table</caption>
          <thead>
            <tr>
              <th className={TH}>Table</th>
              <th className={`${TH} w-24 text-right`}>Rows</th>
            </tr>
          </thead>
          <tbody>
            {commit.tables.map((t) => (
              <tr key={t.table}>
                <td className={`${TD} font-mono text-xs [overflow-wrap:anywhere]`}>{t.table}</td>
                <td className={`${TD} num text-right`}>{formatNumber(t.rows)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : (
        <p className="text-ui text-muted-foreground">Per-table counts not reported for this commit.</p>
      )}
    </>
  );
}
