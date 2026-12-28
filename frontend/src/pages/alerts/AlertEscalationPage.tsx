import { useState } from "react";
import { Link } from "react-router-dom";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Pencil, Plus, Siren, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { StatusBadge } from "@/components/ui/status-badge";
import { AlertsSubnav } from "./components/AlertsSubnav";
import { EscalationDialog } from "./components/EscalationDialog";
import { QueryError } from "./components/QueryError";
import { severityLabel } from "./components/alert-options";
import { SeverityRuleList } from "./components/SeverityRule";
import { useChannels, useEscalations, type Escalation } from "./components/api";

export function AlertEscalationPage() {
  const queryClient = useQueryClient();
  const { data, isError, error, refetch } = useEscalations();
  const channels = useChannels();
  const [editing, setEditing] = useState<Escalation | "new" | null>(null);
  const [deleting, setDeleting] = useState<Escalation | null>(null);

  const remove = useMutation({
    mutationFn: (id: string) => api.delete(`/alerts/escalations/${id}`),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["alerts", "escalations"] }),
  });
  const channelName = (id: string) => channels.data?.find((c) => c.channel_id === id)?.channel_name ?? "a deleted channel";

  const columns: DataTableColumn<Escalation>[] = [
    { id: "name", header: "Step", mobile: "primary", cell: (e) => <span className="font-medium">{e.escalation_name}</span> },
    {
      id: "when",
      header: "When",
      mobile: "secondary",
      cell: (e) => (
        <span className="text-muted-foreground">
          {severityLabel(e.min_severity)}
          {e.min_severity !== "critical" && " or worse"}, not confirmed for {e.after_minutes} min
          {e.repeat_minutes ? `, again every ${e.repeat_minutes} min` : ""}
        </span>
      ),
    },
    {
      id: "who",
      header: "Tells",
      mobile: "secondary",
      cell: (e) => <span className="text-muted-foreground">{channels.data ? e.channel_ids.map(channelName).join(", ") : "…"}</span>,
    },
    {
      id: "status",
      header: "Status",
      width: "100px",
      mobile: "status",
      cell: (e) => <StatusBadge kind={e.is_active ? "healthy" : "paused"} label={e.is_active ? "Active" : "Off"} size="sm" />,
    },
  ];
  const create = (
    <Button onClick={() => setEditing("new")}>
      <Plus />
      Add step
    </Button>
  );

  return (
    <Page>
      <PageHeader
        title="Escalation"
        description="Who is told when nobody confirms an alert. Confirming means pressing Acknowledge on the alert. Alerts that follow from another one are not escalated by themselves."
        actions={create}
      />
      <AlertsSubnav />

      {isError && <QueryError what="escalation steps" error={error} onRetry={() => refetch()} stale={!!data} />}
      {channels.isError && <QueryError what="notification channels" error={channels.error} onRetry={() => channels.refetch()} stale={!!channels.data} />}
      {(data || !isError) && (
        <DataTable
          caption="Escalation steps"
          data={data ?? []}
          columns={columns}
          rowKey={(e) => e.escalation_id}
          loading={!data}
          rowActions={(e) => (
            <>
              <Button size="xs" variant="outline" aria-label={`Change ${e.escalation_name}`} onClick={() => setEditing(e)}>
                <Pencil />
                Change
              </Button>
              <Button size="xs" variant="outline" aria-label={`Delete ${e.escalation_name}`} onClick={() => setDeleting(e)}>
                <Trash2 />
                Delete
              </Button>
            </>
          )}
          empty={
            <EmptyState
              variant="plain"
              icon={<Siren />}
              title="No escalation yet"
              description="Without a step, an alert is sent once and nobody else hears of it when it is overlooked."
              action={
                channels.data?.length === 0 ? (
                  <Button asChild>
                    <Link to="/alerts/channels/new">Create a channel first</Link>
                  </Button>
                ) : (
                  create
                )
              }
            />
          }
        />
      )}

      <Section title="How severe an alert is" description="The same rule for every part of the product. An alert rule that a person made keeps the severity chosen there.">
        <SeverityRuleList />
      </Section>

      {editing && (
        <EscalationDialog
          key={editing === "new" ? "new" : editing.escalation_id}
          step={editing === "new" ? null : editing}
          channels={channels.data ?? []}
          onClose={() => setEditing(null)}
        />
      )}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(open) => {
          if (!open) {
            setDeleting(null);
            remove.reset();
          }
        }}
        title={`Delete ${deleting?.escalation_name ?? "this step"}?`}
        description="Alerts that nobody confirms no longer reach its channels."
        confirmLabel="Delete step"
        onConfirm={() => remove.mutateAsync(deleting!.escalation_id)}
      >
        {remove.isError && (
          <InlineAlert tone="error" title="Couldn't delete the step">
            {formatApiDetail(remove.error)}
          </InlineAlert>
        )}
      </ConfirmDialog>
    </Page>
  );
}
