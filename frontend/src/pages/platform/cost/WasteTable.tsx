import { PiggyBank } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { formatUsd } from "../labels";
import { engineLabel, useWaste, type WasteRow } from "./api";

const columns: DataTableColumn<WasteRow>[] = [
  {
    id: "what",
    header: "Query or table",
    mobile: "primary",
    cell: (w) => (
      <div className="space-y-1">
        <code title={w.sql_shape} className="line-clamp-2 whitespace-normal break-words font-mono text-xs font-medium">{w.sql_shape}</code>
        <ul className="space-y-0.5 text-xs text-muted-foreground">
          {w.reasons.map((r) => <li key={r} className="whitespace-normal">{r}</li>)}
        </ul>
      </div>
    ),
  },
  { id: "saving", header: "Could save", numeric: true, width: "110px", mobile: "status", sortable: true, sortValue: (w) => w.saving_usd, cell: (w) => (w.saving_usd > 0 ? <span className="font-medium">{formatUsd(w.saving_usd)}</span> : <span className="text-faint">Not known</span>) },
  { id: "spend", header: "Cost", numeric: true, width: "100px", sortable: true, sortValue: (w) => w.spend_usd, cell: (w) => (w.spend_usd > 0 ? formatUsd(w.spend_usd) : <span className="text-faint">Not known</span>) },
  { id: "runs", header: "Runs", numeric: true, width: "80px", sortable: true, sortValue: (w) => w.runs, cell: (w) => (w.engine === "storage" ? "—" : formatNumber(w.runs)) },
  { id: "engine", header: "Engine", width: "110px", cell: (w) => engineLabel(w.engine) },
  { id: "who", header: "Who", hideBelow: "xl", cell: (w) => <span className="break-all">{w.subject ?? "—"}</span> },
];

export function WasteTable({ days }: { days: number }) {
  const query = useWaste(days);
  return (
    <div className="space-y-3">
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Where money is wasted"
        data={query.data}
        columns={columns}
        rowKey={(w) => `${w.fingerprint}:${w.engine}:${w.subject}`}
        defaultSort={{ id: "saving", desc: true }}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<PiggyBank />}
            title={`No waste was found in the last ${days} days`}
            description="Waste is looked for in imported query history: full scans, SELECT * on wide tables, repeated queries and tables nobody reads. Import more history to look further."
          />
        }
      />
    </div>
  );
}
