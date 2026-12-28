import { useState } from "react";
import { HardDrive, SlidersHorizontal } from "lucide-react";
import { Link } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { formatBytes, formatCompact, formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { MetricStrip } from "@/components/ui/metric-strip";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { Answer, type AnswerText } from "../components/Answer";
import { ModuleScreen } from "../components/ModuleScreen";
import { count } from "../labels";
import { UPKEEP_TEXT, HEALTH, NOT_MEASURED, useUpkeepSummary, useUpkeepTables, type UpkeepSummary, type UpkeepTable } from "./api";
import { OneStepPanel } from "./OneStepPanel";
import { UpkeepOptionsDialog } from "./UpkeepOptionsDialog";

function healthAnswer(s: UpkeepSummary): AnswerText {
  const unmeasured = s.tables - s.good - s.needs_work - s.bad;
  const rest = unmeasured > 0 ? `${count(unmeasured, "table")} ${unmeasured === 1 ? "was" : "were"} never measured, so nothing is known about ${unmeasured === 1 ? "it" : "them"}.` : undefined;
  if (s.tables === 0) return { tone: "neutral", title: "There are no lake tables yet" };
  if (s.bad > 0)
    return { tone: "error", title: `No. ${count(s.bad, "table")} of ${s.tables} ${s.bad === 1 ? "is" : "are"} in bad shape`, body: rest ?? "Open them below to see why and to start the work." };
  if (s.needs_work > 0)
    return { tone: "warning", title: `Mostly. ${count(s.needs_work, "table")} of ${s.tables} could use some work`, body: rest };
  if (s.good === 0) return { tone: "info", title: "Not known yet. No table was measured", body: "Open a table and measure it, or switch on automatic upkeep for it." };
  if (unmeasured > 0) return { tone: "info", title: `Every measured table is in good shape, but not all were measured`, body: rest };
  return { tone: "success", title: `Yes. ${s.tables === 1 ? "The only table is" : `All ${s.tables} tables are`} in good shape` };
}

const RANK = { bad: 0, needs_work: 1, good: 3 };

const columns: DataTableColumn<UpkeepTable>[] = [
  {
    id: "table",
    header: "Table",
    mobile: "primary",
    sortable: true,
    sortValue: (t) => t.table_ref,
    cell: (t) => (
      <div className="space-y-0.5">
        <span className="block break-all font-mono text-xs font-medium">{t.table_ref}</span>
        {t.reasons.length > 0 && <span className="block whitespace-normal text-xs text-muted-foreground">{t.reasons.join(". ")}</span>}
      </div>
    ),
  },
  {
    id: "health",
    header: "Health",
    width: "130px",
    mobile: "status",
    sortable: true,
    sortValue: (t) => (t.health ? RANK[t.health] : 2),
    cell: (t) => <StatusBadge {...(t.health ? HEALTH[t.health] : NOT_MEASURED)} size="sm" />,
  },
  { id: "size", header: "Size", numeric: true, width: "90px", sortable: true, sortValue: (t) => t.total_bytes, cell: (t) => formatBytes(t.total_bytes) },
  { id: "files", header: "Files", numeric: true, width: "80px", hideBelow: "lg", sortable: true, sortValue: (t) => t.data_files, cell: (t) => formatCompact(t.data_files) },
  { id: "snapshots", header: "Snapshots", numeric: true, width: "100px", hideBelow: "lg", mobile: "hidden", sortable: true, sortValue: (t) => t.snapshots, cell: (t) => formatCompact(t.snapshots) },
  { id: "measured", header: "Measured", width: "110px", cell: (t) => <RelativeTime date={t.measured_at} className="text-muted-foreground" /> },
];

function UpkeepContent() {
  const summary = useUpkeepSummary();
  const tables = useUpkeepTables();
  const s = summary.data;
  return (
    <>
      <StaleNotice queries={[summary, tables]} />
      {loadFailed(summary) ? (
        <Answer answer={{ tone: "error", title: "Couldn't work out the health of the lake" }} action={<Button size="sm" variant="outline" onClick={() => summary.refetch()}>Retry</Button>} />
      ) : (
        <Answer answer={s && healthAnswer(s)} />
      )}
      {!loadFailed(summary) && (
        <MetricStrip
          aria-label="Upkeep"
          loading={!s}
          metrics={[
            { id: "tables", label: "Tables", value: formatNumber(s?.tables) },
            { id: "size", label: "Measured size", value: formatBytes(s?.bytes_total) },
            { id: "files", label: "Files removed", value: formatNumber(s?.files_removed_30d), hint: "last 30 days" },
            { id: "freed", label: "Space freed", value: formatBytes(s?.bytes_freed_30d), hint: "last 30 days" },
          ]}
        />
      )}
      <DataTable
        caption="Lake tables"
        data={tables.data}
        columns={columns}
        rowKey={(t) => t.table_ref}
        rowHref={(t) => `/upkeep/${encodeURIComponent(t.table_ref)}`}
        defaultSort={{ id: "health" }}
        loading={tables.isLoading}
        error={loadFailed(tables) ? tables.error ?? true : undefined}
        onRetry={() => tables.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<HardDrive />}
            title="No lake tables yet"
            description="Tables appear here once a connection copies them into an Iceberg destination."
            action={<Button asChild size="sm"><Link to="/connections/new">Create connection</Link></Button>}
          />
        }
      />
      <OneStepPanel />
    </>
  );
}

export function UpkeepPage() {
  const [editing, setEditing] = useState(false);
  return (
    <ModuleScreen {...UPKEEP_TEXT} secondaryActions={[{ label: "Price and limits", icon: <SlidersHorizontal />, onSelect: () => setEditing(true) }]}>
      <UpkeepContent />
      {editing && <UpkeepOptionsDialog onClose={() => setEditing(false)} />}
    </ModuleScreen>
  );
}
