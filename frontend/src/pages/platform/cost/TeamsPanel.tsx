import { useState } from "react";
import { Plus, Users } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { Section } from "@/components/ui/section";
import { useCan } from "../api";
import { formatUsd } from "../labels";
import { TeamDialog } from "./TeamDialog";
import { useDeleteTeam, useTeams, type Team } from "./watch";

function Used({ usd, budget, warn }: { usd: number; budget: number | null; warn: number }) {
  if (!budget) return <>{formatUsd(usd)}</>;
  const share = (usd / budget) * 100;
  const tone = share >= 100 ? "text-destructive" : share >= warn ? "text-[var(--status-degraded)]" : "text-muted-foreground";
  return <>{formatUsd(usd)} <span className={`block text-xs ${tone}`}>{Math.round(share)}% of {formatUsd(budget)}</span></>;
}

const columns: DataTableColumn<Team>[] = [
  {
    id: "name",
    header: "Team",
    mobile: "primary",
    cell: (t) => (
      <div className="space-y-0.5">
        <span className="font-medium">{t.name}</span>
        <span className="line-clamp-2 whitespace-normal break-words text-xs text-muted-foreground">{t.members.join(", ")}</span>
      </div>
    ),
  },
  { id: "today", header: "Today", numeric: true, width: "150px", sortable: true, sortValue: (t) => t.today_usd, cell: (t) => <Used usd={t.today_usd} budget={t.daily_usd} warn={t.warn_percent} /> },
  { id: "month", header: "This month", numeric: true, width: "150px", mobile: "status", sortable: true, sortValue: (t) => t.month_usd, cell: (t) => <Used usd={t.month_usd} budget={t.monthly_usd} warn={t.warn_percent} /> },
  { id: "usual", header: "Usual day", numeric: true, width: "120px", cell: (t) => formatUsd(t.usual_day_usd, "Not known yet") },
];

export function TeamsPanel() {
  const canWrite = useCan("platform:write");
  const query = useTeams();
  const remove = useDeleteTeam();
  const [editing, setEditing] = useState<Team | "new" | null>(null);
  const [deleting, setDeleting] = useState<Team | null>(null);
  const add = canWrite && <Button size="sm" variant="outline" onClick={() => setEditing("new")}><Plus />Add a team</Button>;
  return (
    <Section
      title="Teams"
      description="Checked every ten minutes. Days and months are in UTC. Costs from imported history arrive hours late, so today is a lower limit."
      actions={query.data?.length ? add : undefined}
    >
      <div className="space-y-3">
        <StaleNotice queries={[query]} />
        <DataTable
          caption="Teams"
          data={query.data}
          columns={columns}
          rowKey={(t) => t.cost_team_id}
          loading={query.isLoading}
          error={loadFailed(query) ? query.error ?? true : undefined}
          onRetry={() => query.refetch()}
          rowActions={
            canWrite
              ? (t) => (
                  <div className="flex justify-end gap-2">
                    <Button size="xs" variant="outline" onClick={() => setEditing(t)}>Change</Button>
                    <Button size="xs" variant="ghost" onClick={() => setDeleting(t)}>Delete</Button>
                  </div>
                )
              : undefined
          }
          empty={<EmptyState variant="plain" icon={<Users />} title="No team yet" description="A team adds up what its people, roles, query tags or agents spend, and warns before its budget is used up." action={add} />}
        />
        <p className="text-xs text-muted-foreground">Queries that are both in the imported history and at the SQL gateway are counted once: for each engine and day the larger sum is taken.</p>
      </div>
      {editing && <TeamDialog team={editing === "new" ? undefined : editing} onClose={() => setEditing(null)} />}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={`Delete the team ${deleting?.name}?`}
        description="Its budgets raise no more alerts. Its queries stay in the history."
        loading={remove.isPending}
        onConfirm={() => (deleting ? remove.mutateAsync(deleting.cost_team_id) : undefined)}
      />
    </Section>
  );
}
