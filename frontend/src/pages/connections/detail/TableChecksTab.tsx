import { useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { SlidersHorizontal } from "lucide-react";
import { api } from "@/lib/api";
import { Panel, PanelNote, TABLE, TD, TH } from "@/components/charts/panel";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { SearchInput } from "@/components/ui/filter-bar";
import { RelativeTime } from "@/components/ui/relative-time";
import { SkeletonText } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { formatDuration, formatNumber } from "@/lib/utils";
import { secondsSince } from "./live-data";
import { TableLimitsDialog } from "./TableLimitsDialog";
import { LinkFindings } from "./LinkFindings";
import { ValueFindings } from "./ValueFindings";
import type { TableCheck, TableChecks } from "./table-checks";

const NOT_NOW: Partial<Record<TableChecks["state"], string>> = {
  off: "Table checks are switched off on this server. An administrator switches them on with the server setting TABLE_CHECKS=true and a restart.",
  paused: "This connection does not run, so its tables are not compared. The last results stay here.",
  loading: "The first load is not finished. The tables are compared after it.",
};
const SHOWN = 200;

const Quiet = ({ children }: { children: ReactNode }) => <span className="block text-xs text-muted-foreground">{children}</span>;
const Bad = ({ children }: { children: ReactNode }) => <span className="block text-xs text-[var(--status-failed)]">{children}</span>;

function Fresh({ check, now }: { check: TableCheck; now: number }) {
  const waits = secondsSince(check.behind_since, now);
  if (!check.is_watched) return <Quiet>Not checked</Quiet>;
  if (!check.checked_at) return <Quiet>Not checked yet</Quiet>;
  return (
    <>
      {check.fresh_problem && <Quiet>{check.fresh_problem}</Quiet>}
      {check.behind_since ? (
        <StatusBadge kind={check.is_behind ? "failed" : "lagging"} size="sm" label={`Behind for ${formatDuration(Math.round(waits ?? 0))}`} />
      ) : (
        !check.fresh_problem && <StatusBadge kind="healthy" size="sm" label={check.source_newest ? "Up to date" : "No rows at the source"} />
      )}
      {check.source_newest && (
        <Quiet>
          Newest {check.time_column} at the source <RelativeTime date={check.source_newest} />
          {check.copy_newest ? (
            <>
              , in the copy <RelativeTime date={check.copy_newest} />
            </>
          ) : (
            check.behind_since && ", none in the copy"
          )}
        </Quiet>
      )}
    </>
  );
}

function Content({ check, connectionId, tables }: { check: TableCheck; connectionId: string; tables: string[] }) {
  if (!check.is_watched || !check.checked_at) return null;
  return (
    <>
      {check.row_count !== null && (
        <span className="num block">
          {formatNumber(check.row_count)}
          {check.rows_before !== null && check.rows_before !== check.row_count && (
            <span className="text-xs text-muted-foreground"> · {formatNumber(check.rows_before)} within the last day</span>
          )}
        </span>
      )}
      {check.lost_rows && <Bad>Lost more than {check.drop_percent} % of its rows</Bad>}
      {check.emptier.map((e) => (
        <Bad key={e.column}>
          {e.column}: {Math.round(e.now)} % empty, before {Math.round(e.before)} %
        </Bad>
      ))}
      {check.content_problem && <Quiet>{check.content_problem}</Quiet>}
      <ValueFindings connectionId={connectionId} check={check} />
      {check.check_links && <LinkFindings connectionId={connectionId} check={check} tables={tables} />}
    </>
  );
}

/** Is the copy of each table fresh and complete? Measured by the control plane, not by the worker that copies. */
export function TableChecksTab({ connectionId, now }: { connectionId: string; now: number }) {
  const [search, setSearch] = useState("");
  const [editing, setEditing] = useState<TableCheck | "all" | null>(null);
  const { data, isError, error, refetch } = useQuery({
    queryKey: ["connection", connectionId, "table-checks"],
    queryFn: () => api.get<TableChecks>(`/connections/${connectionId}/table-checks`).then((r) => r.data),
    refetchInterval: (query) => (query.state.data ? 30_000 : false),
  });
  const found = data?.tables.filter((t) => t.source_table.toLowerCase().includes(search.trim().toLowerCase())) ?? [];
  const bad =
    data?.tables.filter(
      (t) =>
        t.is_behind || t.lost_rows || t.emptier.length > 0 || t.findings.some((f) => !f.normal) || t.links.some((l) => l.state === "checked" && !!l.orphan_rows),
    ).length ?? 0;
  const names = data?.tables.map((t) => t.source_table) ?? [];

  return (
    <Panel
      title="Is the copy fresh and complete"
      count={data ? (bad ? `${bad} of ${data.tables.length} need a look` : `${data.tables.length} tables`) : undefined}
      className="flex-1"
      actions={
        <>
          <SearchInput value={search} onValueChange={setSearch} placeholder="Search tables" className="w-32 sm:w-56" />
          <Button size="sm" variant="outline" className="h-7" disabled={!data} onClick={() => setEditing("all")}>
            <SlidersHorizontal />
            Limits
          </Button>
        </>
      }
      footer={
        <span className="min-w-0 truncate">
          {isError && data
            ? "The last refresh failed, so this may be out of date."
            : found.length > SHOWN
              ? `The first ${SHOWN} of ${found.length} tables. Search for the others.`
              : "Newest rows are compared every 5 minutes, row counts and empty values every hour."}
        </span>
      }
    >
      {!data ? (
        isError ? (
          <ErrorState variant="plain" size="sm" title="Couldn't load the table checks" error={error} onRetry={() => refetch()} />
        ) : (
          <SkeletonText lines={5} className="p-4" />
        )
      ) : (
        <>
          {NOT_NOW[data.state] && <p className="px-4 py-2 text-ui text-muted-foreground">{NOT_NOW[data.state]}</p>}
          {found.length === 0 ? (
            <PanelNote>{search ? "No table matches." : "This connection has no enabled table."}</PanelNote>
          ) : (
            <table className={TABLE}>
              <caption className="sr-only">Freshness and content of each table</caption>
              <thead>
                <tr>
                  <th className={TH}>Table</th>
                  <th className={TH}>Freshness</th>
                  <th className={`${TH} @max-[640px]:hidden`}>Rows and empty values</th>
                  <th className={`${TH} w-24`}>
                    <span className="sr-only">Actions</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {found.slice(0, SHOWN).map((t) => (
                  <tr key={t.source_table}>
                    <td className={TD}>
                      <span className="block truncate font-mono text-ui" title={t.source_table}>{t.source_table}</span>
                      {t.checked_at && (
                        <Quiet>
                          Checked <RelativeTime date={t.checked_at} />
                        </Quiet>
                      )}
                      <span className="hidden @max-[640px]:block">
                        <Content check={t} connectionId={connectionId} tables={names} />
                      </span>
                    </td>
                    <td className={TD}>
                      <Fresh check={t} now={now} />
                    </td>
                    <td className={`${TD} @max-[640px]:hidden`}>
                      <Content check={t} connectionId={connectionId} tables={names} />
                    </td>
                    <td className={TD}>
                      <Button size="xs" variant="outline" aria-label={`Limits of ${t.source_table}`} onClick={() => setEditing(t)}>
                        Limits
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}
      {editing && data && (
        <TableLimitsDialog connectionId={connectionId} checks={data} table={editing === "all" ? null : editing} onClose={() => setEditing(null)} />
      )}
    </Panel>
  );
}
