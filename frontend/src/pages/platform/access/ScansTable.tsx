import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ScanSearch } from "lucide-react";
import { Link } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { get, useCan } from "../api";
import { count } from "../labels";

interface Scan {
  table_ref: string;
  destination: string | null;
  state: "never" | "waiting" | "running" | "failed" | "done" | "cannot";
  reason: string | null;
  scanned_at: string | null;
  rows_read: number | null;
  /** False: only a part of the columns could be looked at. */
  complete: boolean | null;
  /** Columns that came after the last scan. */
  new_columns: string[];
  waiting_since: string | null;
  due: boolean;
}
interface Scans {
  automatic: boolean;
  again_after_days: number;
  tables: Scan[];
}

const STATE: Record<Scan["state"], { kind: StatusKind; label: string }> = {
  never: { kind: "lagging", label: "Never scanned" },
  waiting: { kind: "neutral", label: "Waiting" },
  running: { kind: "initial", label: "Scanning" },
  failed: { kind: "failed", label: "Failed" },
  done: { kind: "healthy", label: "Scanned" },
  cannot: { kind: "paused", label: "Cannot be scanned" },
};
const ORDER: Scan["state"][] = ["failed", "never", "cannot", "waiting", "running", "done"];
const busy = (s: Scan) => s.state === "waiting" || s.state === "running";

const columns: DataTableColumn<Scan>[] = [
  { id: "table", header: "Table", mobile: "primary", sortable: true, sortValue: (s) => s.table_ref, cell: (s) => <Link to={`/column-tags/${encodeURIComponent(s.table_ref)}`} className="break-all font-mono text-xs font-medium hover:underline">{s.table_ref}</Link> },
  {
    id: "state",
    header: "State",
    mobile: "status",
    sortable: true,
    sortValue: (s) => ORDER.indexOf(s.state),
    cell: (s) => (
      <div className="space-y-1 whitespace-normal">
        <StatusBadge kind={STATE[s.state].kind} label={STATE[s.state].label} size="sm" />
        {s.reason && <p className="text-xs text-muted-foreground">{s.reason}</p>}
      </div>
    ),
  },
  { id: "new", header: "New columns", cell: (s) => (s.new_columns.length ? <span className="break-all font-mono text-xs" title={s.new_columns.join("\n")}>{s.new_columns.slice(0, 3).join(", ")}{s.new_columns.length > 3 && ` and ${s.new_columns.length - 3} more`}</span> : <span className="text-faint">None</span>) },
  { id: "rows", header: "Rows read", numeric: true, width: "120px", cell: (s) => (s.rows_read === null ? <span className="text-faint">None</span> : `${formatNumber(s.rows_read)}${s.complete === false ? ", not all columns" : ""}`) },
  { id: "at", header: "Last scan", width: "130px", sortable: true, sortValue: (s) => s.scanned_at, cell: (s) => (s.scanned_at ? <RelativeTime date={s.scanned_at} className="text-muted-foreground" /> : <span className="text-faint">Never</span>) },
];

/** Which tables were looked at for personal data, and which nobody ever looked at. */
export function ScansTable() {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = useQuery({
    queryKey: ["platform", "access", "scans"],
    queryFn: () => get<Scans>("/access/scans"),
    refetchInterval: (q) => (q.state.data?.tables.some(busy) ? 5_000 : 60_000),
  });
  const scan = useMutation({
    mutationFn: (ref: string) => api.post("/access/scans", { table_ref: ref }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform", "access", "scans"] });
      queryClient.invalidateQueries({ queryKey: ["platform", "jobs"] });
      notify.success("The scan waits for its turn");
    },
    onError: (err) => notify.error("Couldn't start the scan", { description: formatApiDetail(err) }),
  });
  const data = query.data;
  const never = data?.tables.filter((s) => !s.scanned_at).length ?? 0;

  return (
    <div className="space-y-3">
      <p className="text-ui text-muted-foreground">
        A scan reads a sample of rows and suggests tags. Values are never stored. A person confirms the tags under Column tags.{" "}
        {data?.automatic && `New tables and new columns are scanned by themselves, and every table again after ${count(data.again_after_days, "day")}.`}
      </p>
      <StaleNotice queries={[query]} />
      {data && !data.automatic && <InlineAlert tone="warning" title="Tables are not scanned by themselves">New tables and columns stay unchecked until a person scans them. Switch it on under Settings.</InlineAlert>}
      {never > 0 && <InlineAlert tone="info">{count(never, "table")} {never === 1 ? "was" : "were"} never scanned, so nobody knows whether {never === 1 ? "it holds" : "they hold"} personal data.</InlineAlert>}
      <DataTable
        caption="Scans for personal data"
        data={data?.tables}
        columns={columns}
        rowKey={(s) => `${s.table_ref}:${s.destination}`}
        defaultSort={{ id: "state" }}
        mobileFacts={4}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canWrite ? (s) => s.state !== "cannot" && (
          <Button size="xs" variant="outline" aria-label={`Scan ${s.table_ref} now`} disabled={s.state === "running"} loading={scan.isPending && scan.variables === s.table_ref} onClick={() => scan.mutate(s.table_ref)}>Scan now</Button>
        ) : undefined}
        empty={<EmptyState variant="plain" icon={<ScanSearch />} title="No lake tables yet" description="Tables appear here once a connection copies them into a lake." />}
      />
    </div>
  );
}
