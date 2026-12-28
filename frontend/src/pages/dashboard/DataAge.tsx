import { Link } from "react-router-dom";
import { AgeBar } from "@/components/charts/age";
import { formatAge } from "@/components/charts/format";
import type { AgeRow } from "./model";

export function DataAgeList({ rows }: { rows: AgeRow[] }) {
  return (
    <ul>
      {rows.map((r) => (
        <li key={r.key}>
          <Link
            to={`/connections/${r.connectionId}`}
            title={`${r.label} · ${r.sub}`}
            className="grid grid-cols-[minmax(0,1fr)_4.5rem_auto] items-center gap-2.5 border-b border-border-subtle px-4 py-1 hover:bg-surface-3 focus-visible:-outline-offset-2"
          >
            <span className="min-w-0 leading-tight">
              <span className="block truncate font-mono text-xs">{r.label}</span>
              <span className="block truncate text-xs text-faint">{r.sub}</span>
            </span>
            <AgeBar seconds={r.seconds} kind={r.kind} />
            <span className="num min-w-14 whitespace-nowrap text-right text-ui font-semibold">
              {r.seconds != null ? (
                formatAge(r.seconds)
              ) : r.failed ? (
                <span className="text-[var(--status-failed)]">never</span>
              ) : r.kind === "initial" ? (
                <span className="text-[var(--status-initial)]">loading</span>
              ) : (
                <span className="text-xs font-normal text-faint">not reported</span>
              )}
            </span>
          </Link>
        </li>
      ))}
    </ul>
  );
}
