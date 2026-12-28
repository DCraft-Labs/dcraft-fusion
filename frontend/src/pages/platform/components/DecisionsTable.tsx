import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { ListChecks } from "lucide-react";
import { format } from "date-fns";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { formatNumber } from "@/lib/utils";
import { get } from "../api";
import { formatUsd } from "../labels";
import type { Decision } from "../types";
import { DecisionBadge } from "./badges";
import { Subject } from "./Subject";

/** What the rules did in the last 7 days, or would have done while they only watch. */
export function DecisionsTable({ module, policyId }: { module: "cost" | "access"; policyId?: string }) {
  const query = useQuery({
    queryKey: ["platform", module, "decisions"],
    queryFn: () => get<Decision[]>(`/${module}/decisions`, { days: 7 }),
    select: (all) => (policyId ? all.filter((d) => d.policy_id === policyId) : all),
  });
  const columns: DataTableColumn<Decision>[] = [
    ...(policyId ? [] : [{
      id: "policy",
      header: "Rule",
      mobile: "primary" as const,
      cell: (d: Decision) =>
        d.policy_name ? (
          <Link to={`/policies/${d.policy_id}`} className="font-medium hover:underline">{d.policy_name}</Link>
        ) : (
          <span className="text-muted-foreground">{d.policy_id ? "Deleted rule" : "No rule"}</span>
        ),
    }]),
    { id: "decision", header: "Result", width: "170px", mobile: policyId ? "primary" : "status", cell: (d) => <DecisionBadge {...d} /> },
    { id: "subject", header: "Who", cell: (d) => <Subject value={d.subject} /> },
    ...(module === "access"
      ? [{ id: "target", header: "What", cell: (d: Decision) => d.target ?? <span className="text-faint">Not recorded</span> }]
      : [{ id: "usd", header: "Estimated cost", numeric: true, cell: (d: Decision) => formatUsd(d.estimated_usd || null) }]),
    { id: "count", header: "Times", width: "80px", numeric: true, sortable: true, sortValue: (d) => d.count, cell: (d) => formatNumber(d.count) },
    {
      id: "minute",
      header: "When",
      width: "140px",
      sortable: true,
      sortValue: (d) => d.minute,
      cell: (d) => <span className="num text-muted-foreground">{format(new Date(d.minute), "MMM d, HH:mm")}</span>,
    },
  ];
  return (
    <div className="space-y-3">
      <StaleNotice queries={[query]} />
      <DataTable
        caption="What the rules did in the last 7 days"
        data={query.data}
        columns={columns}
        rowKey={(d, i) => `${d.minute}:${d.policy_id}:${d.subject}:${i}`}
        defaultSort={{ id: "minute", desc: true }}
        mobileFacts={4}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<ListChecks />}
            title={policyId ? "This rule had nothing to decide in the last 7 days" : "No rule had anything to decide in the last 7 days"}
            description={
              policyId
                ? "Nobody it covers sent a query or used a tool through the gateways."
                : "Add a rule that only watches. It shows here what it would have done, and changes nothing."
            }
            action={!policyId && <Button asChild size="sm"><Link to={`/policies/new?module=${module}`}>Add a rule</Link></Button>}
          />
        }
      />
    </div>
  );
}
