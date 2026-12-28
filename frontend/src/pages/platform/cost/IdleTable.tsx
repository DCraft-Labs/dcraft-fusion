import { PauseCircle } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { CopyButton } from "@/components/ui/copy-button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Section } from "@/components/ui/section";
import { formatUsd } from "../labels";
import { engineLabel } from "./api";
import { useIdle, type IdleRow } from "./watch";

const unit = (engine: string) => (engine === "snowflake" ? "credits" : "DBUs");
const notKnown = <span className="text-faint">Not known</span>;

const columns: DataTableColumn<IdleRow>[] = [
  {
    id: "warehouse",
    header: "Warehouse",
    mobile: "primary",
    cell: (r) => (
      <div className="space-y-1">
        <span className="font-medium">{r.warehouse}</span>
        <span className="text-xs text-muted-foreground"> {[engineLabel(r.engine), r.size, r.login].filter(Boolean).join(", ")}</span>
        {!r.exists && <p className="whitespace-normal text-xs text-muted-foreground">It no longer exists, or the login cannot see it.</p>}
        {r.advice && <p className="whitespace-normal text-xs text-muted-foreground">{r.advice}</p>}
        {r.command && (
          <p className="flex items-center gap-1">
            <code className="whitespace-normal break-all font-mono text-xs">{r.command}</code>
            <CopyButton value={r.command} label="command" />
          </p>
        )}
        {r.hours_not_known > 0 && <p className="whitespace-normal text-xs text-muted-foreground">Idle time is not known for {formatNumber(r.hours_not_known)} of its hours.</p>}
      </div>
    ),
  },
  { id: "idle", header: "Idle cost", numeric: true, width: "110px", mobile: "status", sortable: true, sortValue: (r) => r.idle_usd ?? -1, cell: (r) => (r.idle_usd === null ? notKnown : <span className="font-medium">{formatUsd(r.idle_usd)}</span>) },
  { id: "units", header: "Idle use", width: "150px", numeric: true, cell: (r) => (r.idle_units === null ? notKnown : `${formatNumber(+r.idle_units.toFixed(1))} ${unit(r.engine)}`) },
  { id: "share", header: "Share idle", width: "100px", numeric: true, sortable: true, sortValue: (r) => r.idle_share ?? -1, cell: (r) => (r.idle_share === null ? notKnown : `${Math.round(r.idle_share * 100)}%`) },
  { id: "saving", header: "Could save up to", width: "130px", numeric: true, sortable: true, sortValue: (r) => r.saving_usd ?? -1, cell: (r) => (r.saving_usd === null ? notKnown : formatUsd(r.saving_usd)) },
];

/** Warehouses that run without a query. */
export function IdleTable({ days }: { days: number }) {
  const query = useIdle(days);
  return (
    <Section title="Warehouses that run without a query" description={`The last ${days} days, from the imported history of Snowflake and Databricks.`}>
      <div className="space-y-3">
        <StaleNotice queries={[query]} />
        {query.data?.some((r) => r.idle_usd === null && r.idle_units !== null) && <InlineAlert tone="info">Some amounts are not known. Set the price per credit or DBU under Prices.</InlineAlert>}
        <DataTable
          caption="Idle warehouses"
          data={query.data}
          columns={columns}
          rowKey={(r) => `${r.engine}:${r.login}:${r.warehouse}`}
          defaultSort={{ id: "idle", desc: true }}
          loading={query.isLoading}
          error={loadFailed(query) ? query.error ?? true : undefined}
          onRetry={() => query.refetch()}
          empty={<EmptyState variant="plain" icon={<PauseCircle />} title="No idle time was imported yet" description="Import the history of a Snowflake or Databricks login. If it stays empty, look at the import: the login may not be allowed to read warehouse use." />}
        />
        <p className="text-xs text-muted-foreground">
          Snowflake reports idle credits itself, up to six hours late. Databricks does not: its idle time is worked out by the minute from when the warehouse was up and when queries ran, and the cost of its queries already includes it.
        </p>
      </div>
    </Section>
  );
}
