import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Download, Gauge } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Switch } from "@/components/ui/switch";
import { get } from "../api";
import { MODULE_LABEL } from "../labels";

interface CustomerUsage {
  customer_id: string | null;
  customer: string;
  rows_written: number;
  tables: number;
  connections: number;
  connections_not_counted: number;
  seats: number;
  module_days: Record<string, number>;
  days_counted: number;
  minutes_without_report: number;
}

interface Usage {
  on: boolean;
  since: string | null;
  counted_at: string | null;
  month: string;
  customers: CustomerUsage[];
  reports: { month: string; created_at: string }[];
  can_switch: boolean;
}

const missing = (c: CustomerUsage) => [
  c.connections_not_counted > 0 && `without ${c.connections_not_counted} ${c.connections_not_counted === 1 ? "connection" : "connections"} whose writer does not count`,
  c.minutes_without_report > 0 && `without ${formatNumber(c.minutes_without_report)} minutes in which the writer did not report`,
].filter(Boolean).join(", ");

const columns: DataTableColumn<CustomerUsage>[] = [
  { id: "customer", header: "Customer", mobile: "primary", cell: (c) => <span className="font-medium">{c.customer || c.customer_id}</span> },
  {
    id: "rows", header: "Rows written", numeric: true, sortable: true, sortValue: (c) => c.rows_written,
    cell: (c) => <>{formatNumber(c.rows_written)}{missing(c) && <span className="block whitespace-normal text-xs text-muted-foreground">{missing(c)}</span>}</>,
  },
  { id: "tables", header: "Tables", numeric: true, width: "100px", cell: (c) => formatNumber(c.tables) },
  { id: "connections", header: "Connections", numeric: true, width: "120px", cell: (c) => formatNumber(c.connections) },
  { id: "seats", header: "Seats", numeric: true, width: "90px", cell: (c) => formatNumber(c.seats) },
  {
    id: "modules", header: "Modules", cell: (c) => {
      const used = Object.entries(c.module_days);
      return used.length ? <span className="text-xs">{used.map(([m, days]) => `${MODULE_LABEL[m as keyof typeof MODULE_LABEL] ?? m} (${days} ${days === 1 ? "day" : "days"})`).join(", ")}</span> : "—";
    },
  },
];

function save(data: Blob, name: string) {
  const url = URL.createObjectURL(data);
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  link.click();
  URL.revokeObjectURL(url);
}

export function UsagePage() {
  const client = useQueryClient();
  const query = useQuery({ queryKey: ["usage"], queryFn: () => get<Usage>("/usage"), refetchInterval: 60_000 });
  const change = useMutation({
    mutationFn: (on: boolean) => api.put("/usage/counting", { on }),
    onSuccess: () => client.invalidateQueries({ queryKey: ["usage"] }),
    onError: (err) => notify.error("Counting was not changed", { description: formatApiDetail(err) }),
  });
  const download = useMutation({
    mutationFn: async (month: string) => save((await api.get<Blob>(`/usage/reports/${month}`, { responseType: "blob" })).data, `usage-${month}.json`),
    onError: () => notify.error("The report could not be downloaded"),
  });
  const now = query.data;
  const state = { loading: query.isLoading, error: loadFailed(query) ? query.error ?? true : undefined, onRetry: () => query.refetch() };
  return (
    <div className="space-y-6">
      <PageHeader
        title="Usage of this product"
        description="How many rows, tables and seats each customer uses, and which modules. There are no prices here, and nothing is sent to anybody."
        actions={now?.can_switch && (
          <label className="flex items-center gap-2 text-ui"><Switch checked={now.on} disabled={change.isPending} onCheckedChange={(on) => change.mutate(on)} />Count usage</label>
        )}
      />
      <StaleNotice queries={[query]} />
      <Section
        title={now ? `So far in ${now.month}` : "This month"}
        description={now?.on
          ? <>Tables, connections and seats are the most on any day. {now.counted_at ? <>Counted <RelativeTime date={now.counted_at} />.</> : "The first count is made within a minute."}</>
          : "Usage is not counted now."}
      >
        <DataTable
          caption="Usage per customer" data={now?.customers} columns={columns} rowKey={(c) => c.customer_id ?? "none"} {...state}
          empty={<EmptyState variant="plain" size="sm" icon={<Gauge />} title="Nothing counted this month" description={now?.on ? "The first numbers appear within a minute." : "Switch counting on to see numbers here. Rows from before are not added."} />}
        />
      </Section>
      <Section title="Monthly reports" description="Made on the second day of the next month and signed with the key of this installation, so that a later change can be seen. Check a report with the address /api/v1/public/certificates/check.">
        <DataTable
          caption="Monthly usage reports" data={now?.reports} rowKey={(r) => r.month} {...state}
          columns={[
            { id: "month", header: "Month", mobile: "primary", cell: (r) => <span className="font-medium">{r.month}</span> },
            { id: "made", header: "Made", cell: (r) => <RelativeTime date={r.created_at} /> },
            {
              id: "do", header: "", width: "140px",
              cell: (r) => <Button size="sm" variant="outline" loading={download.isPending && download.variables === r.month} onClick={() => download.mutate(r.month)}><Download />Download</Button>,
            },
          ]}
          empty={<EmptyState variant="plain" size="sm" icon={<Gauge />} title="No report yet" description="The first one is made after a month in which usage was counted." />}
        />
      </Section>
    </div>
  );
}
