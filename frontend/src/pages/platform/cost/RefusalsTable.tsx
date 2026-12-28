import { Ban } from "lucide-react";
import { Link } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Subject } from "../components/Subject";
import { useRefusals, type Refusal } from "./watch";

const columns: DataTableColumn<Refusal>[] = [
  { id: "reason", header: "Why, as the caller was told", mobile: "primary", cell: (r) => <span className="whitespace-normal">{r.reason ?? "No reason was recorded"}</span> },
  { id: "who", header: "Who", width: "200px", cell: (r) => <Subject value={r.subject} /> },
  { id: "rule", header: "Rule", width: "180px", cell: (r) => <Link to={`/policies/${r.policy_id}`} className="hover:underline">{r.policy_name}</Link> },
  { id: "at", header: "When", width: "110px", mobile: "status", cell: (r) => <RelativeTime date={r.at} className="text-muted-foreground" /> },
];

export function RefusalsTable() {
  const query = useRefusals();
  return (
    <Section title="Refused queries" description="The newest 200 of the last 7 days. DuckDB clients and AI agents see the reason themselves. Trino clients only see that the query was refused, so tell them from here.">
      <div className="space-y-3">
        <StaleNotice queries={[query]} />
        <DataTable
          caption="Refused queries"
          data={query.data}
          columns={columns}
          rowKey={(r, i) => `${r.at}:${i}`}
          loading={query.isLoading}
          error={loadFailed(query) ? query.error ?? true : undefined}
          onRetry={() => query.refetch()}
          empty={<EmptyState variant="plain" size="sm" icon={<Ban />} title="No query was refused in the last 7 days" />}
        />
      </div>
    </Section>
  );
}
