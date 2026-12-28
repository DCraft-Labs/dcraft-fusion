import { Link } from "react-router-dom";
import { Table2 } from "lucide-react";
import { AgeBar } from "@/components/charts/age";
import { formatAge } from "@/components/charts/format";
import { Panel, TABLE, TD, TH } from "@/components/charts/panel";
import { Button } from "@/components/ui/button";
import { EmptyState } from "@/components/ui/empty-state";
import { ErrorState } from "@/components/ui/error-state";
import { SearchInput } from "@/components/ui/filter-bar";
import { SkeletonText } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import type { StatusKind } from "@/lib/status";
import { formatNumber } from "@/lib/utils";
import { findTable, secondsSince, type Activity } from "./live-data";
import { tableOf, type StreamRecord } from "@/lib/records";

interface StreamsProps {
  connectionId: string;
  kind: StatusKind;
  streams: StreamRecord[];
  total: number;
  totalPages: number;
  page: number;
  onPage: (page: number) => void;
  search: string;
  onSearch: (value: string) => void;
  loading: boolean;
  failed: boolean;
  error: unknown;
  onRetry: () => void;
  activity?: Activity;
  activityNote?: string;
  now: number;
  onToggle: (stream: { streamId: string; name: string; isEnabled: boolean }) => void;
}

export function StreamsTab(p: StreamsProps) {
  const known = !p.loading && !p.failed;
  return (
    <Panel
      title="Configured streams"
      count={known ? formatNumber(p.total) : undefined}
      className="flex-1"
      actions={<SearchInput value={p.search} onValueChange={p.onSearch} placeholder="Search tables" className="w-36 sm:w-56" />}
      footer={
        <>
          <span className="num min-w-0 truncate">
            {p.totalPages > 1
              ? `Page ${p.page} of ${p.totalPages} (${formatNumber(p.total)} streams)`
              : known
                ? `${formatNumber(p.total)} table${p.total === 1 ? "" : "s"}`
                : ""}
          </span>
          {p.totalPages > 1 && (
            <span className="ml-auto flex shrink-0 gap-2">
              <Button size="sm" variant="outline" className="h-7" disabled={p.page <= 1} onClick={() => p.onPage(Math.max(1, p.page - 1))}>
                Previous
              </Button>
              <Button size="sm" variant="outline" className="h-7" disabled={p.page >= p.totalPages} onClick={() => p.onPage(Math.min(p.totalPages, p.page + 1))}>
                Next
              </Button>
            </span>
          )}
        </>
      }
    >
      {p.failed ? (
        <ErrorState variant="plain" size="sm" title="Couldn't load streams" error={p.error} onRetry={p.onRetry} />
      ) : p.loading ? (
        <SkeletonText lines={5} className="p-4" />
      ) : p.streams.length === 0 ? (
        <EmptyState
          variant="plain"
          size="sm"
          icon={<Table2 />}
          title={p.search ? "No matching tables" : "No tables chosen"}
          description={p.search ? "Try a different table name." : "Add tables from the source to start copying them."}
          action={
            !p.search && (
              <Button size="sm" variant="outline" asChild>
                <Link to={`/connections/${p.connectionId}/edit`}>Add tables</Link>
              </Button>
            )
          }
        />
      ) : (
        <table className={TABLE}>
          <caption className="sr-only">Configured streams</caption>
          <thead>
            <tr>
              <th className={TH}>Table → destination</th>
              <th className={`${TH} w-20`}>Enabled</th>
              <th className={`${TH} w-32 @max-[640px]:hidden`}>Primary key</th>
              <th className={`${TH} w-32 @max-[480px]:hidden`}>Data age</th>
            </tr>
          </thead>
          <tbody>
            {p.streams.map((s) => {
              const schema = s.source_schema_name;
              const table = tableOf(s);
              const dest = s.destination_table_name ?? table;
              const pk = Array.isArray(s.primary_keys) && s.primary_keys.length > 0 ? s.primary_keys.join(", ") : "—";
              const age = secondsSince(findTable(p.activity?.tables, schema, table)?.last_commit_at, p.now);
              return (
                <tr key={s.stream_id}>
                  <td className={TD}>
                    <div className="truncate font-mono text-ui" title={schema ? `${schema}.${table}` : table}>
                      {schema ? <span className="text-muted-foreground">{schema}.</span> : null}
                      {table}
                    </div>
                    <div className="truncate text-xs text-faint" title={dest}>
                      <span className="font-mono">{dest}</span>
                      <span className="hidden @max-[640px]:inline">
                        {" "}
                        · {pk}
                      </span>
                    </div>
                  </td>
                  <td className={TD}>
                    <Switch
                      checked={s.is_enabled !== false}
                      aria-label={`Toggle table ${table}`}
                      onCheckedChange={(checked) =>
                        p.onToggle({ streamId: s.stream_id, name: table, isEnabled: checked })
                      }
                    />
                  </td>
                  <td className={`${TD} truncate whitespace-nowrap font-mono text-xs @max-[640px]:hidden`} title={pk}>
                    {pk}
                  </td>
                  <td className={`${TD} @max-[480px]:hidden`}>
                    {age != null ? (
                      <span className="flex items-center gap-2">
                        <span className="num min-w-12 whitespace-nowrap font-semibold">{formatAge(age)}</span>
                        <AgeBar seconds={age} kind={p.kind} className="w-12 shrink-0" />
                      </span>
                    ) : (
                      <span className="text-xs text-faint" title={p.activityNote}>
                        not reported
                      </span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </Panel>
  );
}
