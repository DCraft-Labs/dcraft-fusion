import { ArrowRight, Shuffle } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { Section } from "@/components/ui/section";
import { formatUsd } from "../labels";
import { engineLabel } from "./api";
import { useEngines, type EngineRow } from "./watch";

const columns: DataTableColumn<EngineRow>[] = [
  {
    id: "query",
    header: "Query",
    mobile: "primary",
    cell: (r) => (
      <div className="space-y-1">
        <code title={r.sql_shape} className="line-clamp-2 whitespace-normal break-words font-mono text-xs font-medium">{r.sql_shape}</code>
        <ul className="space-y-0.5 text-xs text-muted-foreground">{r.basis.map((b) => <li key={b} className="whitespace-normal">{b}</li>)}</ul>
      </div>
    ),
  },
  { id: "engine", header: "Engine", width: "190px", mobile: "status", cell: (r) => <span className="inline-flex items-center gap-1.5">{engineLabel(r.engine)}<ArrowRight className="size-3.5 text-muted-foreground" aria-label="to" />{engineLabel(r.suggested)}</span> },
  { id: "now", header: "Cost now", width: "100px", numeric: true, sortable: true, sortValue: (r) => r.spend_usd ?? -1, cell: (r) => formatUsd(r.spend_usd, "Not known") },
  { id: "there", header: "Cost there", width: "110px", numeric: true, cell: (r) => (r.there_usd === null ? "Not known" : `About ${formatUsd(r.there_usd)}`) },
  { id: "runs", header: "Runs", width: "80px", numeric: true, sortable: true, sortValue: (r) => r.runs, cell: (r) => formatNumber(r.runs) },
];

export function EnginesTable({ days }: { days: number }) {
  const query = useEngines(days);
  return (
    <Section title="Queries a cheaper engine could run" description="They only read tables that are in the lake too. Nothing is moved. Nobody has run them there, so check the SQL and the result first.">
      <div className="space-y-3">
        <StaleNotice queries={[query]} />
        <DataTable
          caption="Queries a cheaper engine could run"
          data={query.data}
          columns={columns}
          rowKey={(r) => `${r.engine}:${r.fingerprint}`}
          loading={query.isLoading}
          error={loadFailed(query) ? query.error ?? true : undefined}
          onRetry={() => query.refetch()}
          empty={<EmptyState variant="plain" size="sm" icon={<Shuffle />} title="No query to suggest" description="A query is listed when all its tables are lake tables whose size was measured." />}
        />
        <p className="text-xs text-muted-foreground">A warehouse that is paid by time gets cheaper only when it can then stop earlier or be smaller.</p>
      </div>
    </Section>
  );
}
