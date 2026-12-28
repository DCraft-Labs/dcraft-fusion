import { useState } from "react";
import { RotateCcw, Settings2, Zap } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { MetricStrip } from "@/components/ui/metric-strip";
import { Section } from "@/components/ui/section";
import { useCan, useModules } from "../api";
import { count, formatUsd } from "../labels";
import type { CostOptions } from "./api";
import { ShortcutsDialog } from "./ShortcutsDialog";
import { useShortcuts, useWatchAgain, type ShortcutQuery, type Shortcuts } from "./shortcuts";

/** How far one query is on its way to DuckDB. */
function State({ q, all }: { q: ShortcutQuery; all: Shortcuts }) {
  const [label, variant, text] = ((): [string, "success" | "warning" | "secondary", string] => {
    if (q.different > 0) return ["Stays on Trino", "warning", `Another result on DuckDB. ${q.difference}`];
    if (q.reason) return ["Stays on Trino", "secondary", q.reason];
    if (q.ready) return ["May move", "success", `${count(q.same, "comparison")}, always the same result`];
    if (q.could_move === 0) return ["Not looked at", "secondary", "Moving queries is off."];
    return ["Watched", "secondary", `Same result ${q.same} of ${all.compare} times, day ${q.days} of ${all.watch_days}`];
  })();
  return <div className="space-y-1"><Badge variant={variant}>{label}</Badge><p className="whitespace-normal text-xs text-muted-foreground">{text}</p></div>;
}

export function ShortcutsPanel({ days }: { days: number }) {
  const query = useShortcuts(days);
  const canWrite = useCan("platform:write");
  const again = useWatchAgain();
  const [editing, setEditing] = useState(false);
  const options = (useModules().data?.find((m) => m.module === "cost")?.options ?? {}) as CostOptions;
  const reuse = options.shortcuts?.reuse?.on ?? false;
  const move = options.shortcuts?.move?.mode ?? "off";
  const all = query.data;
  const quiet = !!all && !all.running;

  const columns: DataTableColumn<ShortcutQuery>[] = [
    { id: "query", header: "Query", mobile: "primary", cell: (q) => <code title={q.sql_shape} className="line-clamp-2 whitespace-normal break-words font-mono text-xs font-medium">{q.sql_shape}</code> },
    { id: "state", header: "On DuckDB", width: "260px", mobile: "status", cell: (q) => all && <State q={q} all={all} /> },
    { id: "runs", header: "Runs", numeric: true, width: "90px", sortable: true, sortValue: (q) => q.runs, cell: (q) => formatNumber(q.runs) },
    {
      id: "without", header: "Without Trino", numeric: true, width: "140px", sortable: true, sortValue: (q) => q.reused + q.moved,
      cell: (q) => <>{formatNumber(q.reused + q.moved)}{q.fell_back > 0 && <span className="block text-xs text-muted-foreground">{formatNumber(q.fell_back)} went back to Trino</span>}</>,
    },
    {
      id: "saved", header: "Saved", numeric: true, width: "140px", sortable: true, sortValue: (q) => q.saved_usd,
      cell: (q) => <>{formatUsd(q.saved_usd)}{q.could_save_usd > q.saved_usd && <span className="block text-xs text-muted-foreground">{formatUsd(q.could_save_usd)} if moved</span>}</>,
    },
    ...(canWrite ? [{
      id: "again", header: "", width: "130px",
      cell: (q: ShortcutQuery) => (q.same + q.different > 0
        ? <Button size="sm" variant="outline" loading={again.isPending && again.variables === q.fingerprint} onClick={() => again.mutate(q.fingerprint)}><RotateCcw />Start again</Button> : null),
    }] : []),
  ];

  return (
    <div className="space-y-6">
      <StaleNotice queries={[query]} />
      {all?.problem && !quiet && <InlineAlert tone="warning" title="Something does not answer">{all.problem}. Queries that need it run on Trino.</InlineAlert>}
      {quiet && (reuse || move !== "off") && (
        <InlineAlert tone="warning" title={all?.seen_at ? "The shortcuts service is not running" : "The shortcuts service is not installed"}>
          Every query runs on Trino. {all?.seen_at ? "It has not reported for more than five minutes." : "Your administrator starts it with the SQL gateway: see “Reuse and move” in gateway/queryflux/README.md."}
        </InlineAlert>
      )}
      <Section
        title="Queries that need not run on Trino"
        description="For queries through the SQL gateway. Savings are estimates from the size of the tables and your prices."
        actions={canWrite && <Button size="sm" variant="outline" onClick={() => setEditing(true)}><Settings2 />Settings</Button>}
      >
        <MetricStrip
          aria-label="Reuse and move" loading={!all}
          metrics={[
            { id: "reused", label: "Reused", value: formatNumber(all?.reused), hint: reuse ? "from earlier results" : "reuse is off" },
            { id: "moved", label: "Moved to DuckDB", value: formatNumber(all?.moved), hint: { off: "moving is off", watch: "only watching", on: "after a week of the same results" }[move] },
            { id: "runs", label: "Queries seen", value: formatNumber(all?.runs) },
            { id: "saved", label: "Saved", value: formatUsd(all?.saved_usd), hint: "estimate" },
          ]}
        />
      </Section>
      <DataTable
        caption="Queries that need not run on Trino" data={all?.queries} columns={columns} rowKey={(q) => q.fingerprint}
        loading={query.isLoading} error={loadFailed(query) ? query.error ?? true : undefined} onRetry={() => query.refetch()}
        empty={<EmptyState variant="plain" size="sm" icon={<Zap />} title="No queries seen" description={reuse || move !== "off" ? "Queries that read lake tables appear here." : "Switch on reuse or moving in the settings."} />}
      />
      {editing && <ShortcutsDialog options={options} onClose={() => setEditing(false)} />}
    </div>
  );
}
