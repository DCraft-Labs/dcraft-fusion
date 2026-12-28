import { Inbox, RefreshCw } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { StaleNotice } from "@/components/ui/error-state";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { formatNumber } from "@/lib/utils";
import { useDlqOverview, type DlqOverview } from "./api";

type Row = DlqOverview["connections"][number];

const count = (n: number) => (n ? formatNumber(n) : <span className="text-faint">0</span>);

const COLUMNS: DataTableColumn<Row>[] = [
  {
    id: "connection",
    header: "Connection",
    mobile: "primary",
    sortable: true,
    sortValue: (c) => c.connection_name,
    cell: (c) => <span className="font-medium text-foreground">{c.connection_name}</span>,
  },
  {
    id: "changes",
    header: "Changes set aside",
    mobile: "secondary",
    numeric: true,
    sortable: true,
    sortValue: (c) => c.changes,
    cell: (c) => count(c.changes),
  },
  {
    id: "loads",
    header: "Failed parts of a first load",
    mobileLabel: "Failed loads",
    mobile: "secondary",
    numeric: true,
    sortable: true,
    sortValue: (c) => c.loads,
    cell: (c) => count(c.loads),
  },
];

export function DLQPage() {
  const query = useDlqOverview();
  const failed = loadFailed(query);

  return (
    <Page>
      <PageHeader
        title="Dead letter queue"
        description="Changes and loads that could not be written to their destination. They are missing there until you send them again."
        actions={
          <Button variant="outline" size="sm" onClick={() => query.refetch()} loading={query.isFetching && !query.isLoading}>
            <RefreshCw />
            Refresh
          </Button>
        }
      />
      <StaleNotice queries={[query]} />
      <DataTable
        data={query.data?.connections ?? []}
        columns={COLUMNS}
        rowKey={(c) => c.connection_id}
        rowHref={(c) => `/dlq/${c.connection_id}`}
        loading={query.isLoading && !failed}
        error={failed ? (query.error ?? true) : undefined}
        onRetry={() => query.refetch()}
        caption="Connections with changes or loads set aside"
        defaultSort={{ id: "changes", desc: true }}
        empty={
          <EmptyState
            variant="plain"
            icon={<Inbox />}
            title="Nothing is set aside"
            description="When a writer cannot use a change, or part of a first load keeps failing, it is listed here by connection."
          />
        }
      />
    </Page>
  );
}
