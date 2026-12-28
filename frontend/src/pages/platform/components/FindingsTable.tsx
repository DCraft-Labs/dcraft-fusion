import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, RefreshCw } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { get, useCan } from "../api";
import { count } from "../labels";
import type { Finding } from "../types";
import { SeverityBadge } from "./badges";

const ORDER = { high: 0, medium: 1, low: 2 };

const useFindings = (module: "access" | "residency") =>
  useQuery({
    queryKey: ["platform", module, "findings"],
    queryFn: () => get<Finding[]>(`/${module}/findings`, { status: "open", limit: 1000 }),
  });

/** Things a person should look at. The report closes one by itself when its cause is gone. */
export function FindingsTable({ module }: { module: "access" | "residency" }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = useFindings(module);
  const [closing, setClosing] = useState<Finding | null>(null);
  const done = () => queryClient.invalidateQueries({ queryKey: ["platform", module] });

  const refresh = useMutation({
    mutationFn: () => api.post<{ opened: number; closed: number; complete?: boolean }>(`/${module}/findings/refresh`).then((r) => r.data),
    onSuccess: (r) => {
      done();
      const text = `${count(r.opened, "new finding")}, ${r.closed.toLocaleString("en-US")} closed`;
      if (r.complete === false) notify.warning("The report covers only some of the agents", { description: text });
      else notify.success("Report finished", { description: text });
    },
    onError: (err) => notify.error("The report could not run", { description: formatApiDetail(err) }),
  });
  const resolve = useMutation({
    mutationFn: (f: Finding) => api.post(`/${module}/findings/${f.finding_id}/resolve`),
    onSuccess: done,
    onError: (err) => notify.error("Couldn't close the finding", { description: formatApiDetail(err) }),
  });

  const columns: DataTableColumn<Finding>[] = [
    {
      id: "title",
      header: "Finding",
      mobile: "primary",
      cell: (f) => <span className="whitespace-normal font-medium">{f.title}</span>,
    },
    {
      id: "severity",
      header: "Severity",
      width: "120px",
      mobile: "status",
      sortable: true,
      sortValue: (f) => ORDER[f.severity],
      cell: (f) => <SeverityBadge severity={f.severity} />,
    },
    {
      id: "since",
      header: "Found",
      width: "120px",
      sortable: true,
      sortValue: (f) => f.created_at,
      cell: (f) => <RelativeTime date={f.created_at} className="text-muted-foreground" />,
    },
  ];
  const runButton = canWrite && (
    <Button size="sm" variant="outline" loading={refresh.isPending} onClick={() => refresh.mutate()}>
      <RefreshCw />
      Run the report now
    </Button>
  );

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-ui text-muted-foreground">The report runs once a day.</p>
        {query.data && query.data.length > 0 && runButton}
      </div>
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Open findings"
        data={query.data}
        columns={columns}
        rowKey={(f) => f.finding_id}
        defaultSort={{ id: "severity" }}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canWrite ? (f) => (
          <Button size="xs" variant="outline" aria-label={`Close: ${f.title}`} onClick={() => setClosing(f)}>Close</Button>
        ) : undefined}
        empty={
          <EmptyState
            variant="plain"
            icon={<CheckCircle2 />}
            title="No open findings"
            description="Nothing was found when the report last ran. Run it again after you change rules, tags or agents."
            action={runButton}
          />
        }
      />
      <ConfirmDialog
        open={!!closing}
        onOpenChange={(open) => !open && setClosing(null)}
        title="Close this finding?"
        description="It is closed without changing its cause, and opens again when its facts change. The evidence ledger records that you closed it."
        confirmLabel="Close it"
        destructive={false}
        loading={resolve.isPending}
        onConfirm={() => (closing ? resolve.mutateAsync(closing) : undefined)}
      />
    </div>
  );
}
