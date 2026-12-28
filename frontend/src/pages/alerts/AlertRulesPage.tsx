import { Link } from "react-router-dom";
import { Plus, SlidersHorizontal } from "lucide-react";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StatusBadge } from "@/components/ui/status-badge";
import { AlertsSubnav } from "./components/AlertsSubnav";
import { SeverityBadge } from "./components/SeverityBadge";
import { QueryError } from "./components/QueryError";
import { alertTypeLabel, conditionText, humanize } from "./components/alert-options";
import { useRules, type Rule } from "./components/api";

const scopeText = (r: Rule) => (r.scope_type === "global" ? "All connections" : `One ${humanize(r.scope_type).toLowerCase()}`);

export function AlertRulesPage() {
  const { data: rules, isError, error, refetch } = useRules();

  const columns: DataTableColumn<Rule>[] = [
    {
      id: "name",
      header: "Rule",
      mobile: "primary",
      sortable: true,
      sortValue: (r) => r.rule_name,
      cell: (r) => (
        <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
          <span className="min-w-48 font-medium">{r.rule_name}</span>
          {r.default_key && <Badge variant="outline">Came with the product</Badge>}
        </span>
      ),
    },
    {
      id: "condition",
      header: "Watches",
      hideBelow: "lg",
      mobile: "secondary",
      mobileLabel: "Watches",
      cell: (r) => {
        const cond = conditionText(r);
        return cond ? (
          <span className="font-mono text-xs">{cond}</span>
        ) : (
          <span className="text-muted-foreground">{alertTypeLabel(r.alert_type)}</span>
        );
      },
    },
    {
      id: "severity",
      header: "Severity",
      width: "120px",
      sortable: true,
      sortValue: (r) => r.severity,
      cell: (r) => <SeverityBadge severity={r.severity} />,
      mobile: "secondary",
      mobileLabel: "Severity",
    },
    {
      id: "scope",
      header: "Scope",
      hideBelow: "lg",
      mobile: "hidden",
      cell: (r) => <span className="text-muted-foreground">{scopeText(r)}</span>,
    },
    {
      id: "status",
      header: "Status",
      width: "120px",
      mobile: "status",
      sortable: true,
      sortValue: (r) => r.is_active,
      cell: (r) =>
        r.condition_problem ? (
          <StatusBadge kind="failed" label="Not working" size="sm" />
        ) : (
          <StatusBadge kind={r.is_active ? "healthy" : "paused"} label={r.is_active ? "Active" : "Muted"} size="sm" />
        ),
    },
  ];

  return (
    <Page>
      <PageHeader
        title="Alert rules"
        actions={
          <Button asChild>
            <Link to="/alerts/rules/new">
              <Plus />
              Create rule
            </Link>
          </Button>
        }
      />
      <AlertsSubnav />

      {isError && <QueryError what="alert rules" error={error} onRetry={() => refetch()} stale={!!rules} />}

      {(rules || !isError) && (
        <DataTable
          caption="Alert rules"
          data={rules ?? []}
          columns={columns}
          rowKey={(r) => r.rule_id}
          rowHref={(r) => `/alerts/rules/${r.rule_id}`}
          loading={!rules}
          defaultSort={{ id: "name" }}
          empty={
            <EmptyState
              variant="plain"
              icon={<SlidersHorizontal />}
              title="No alert rules yet"
              description="A rule watches a metric, such as lag, and raises an alert when it crosses your threshold. Attach channels to the rule so the right people are told."
              action={
                <Button asChild>
                  <Link to="/alerts/rules/new">Create a rule</Link>
                </Button>
              }
              secondaryAction={
                <Button asChild variant="ghost">
                  <Link to="/alerts/channels">Set up channels first</Link>
                </Button>
              }
            />
          }
        />
      )}
    </Page>
  );
}
