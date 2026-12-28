import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Bot, Plus } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { CopyableId } from "@/components/ui/copyable-id";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { StatusBadge } from "@/components/ui/status-badge";
import { Textarea } from "@/components/ui/textarea";
import { FormField } from "@/pages/connectors/components/FormField";
import { useAgents, useCan } from "../api";
import { Subject } from "../components/Subject";
import type { Agent } from "../types";

const UUID = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;

function AgentDialog({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const [form, setForm] = useState({ name: "", subject: "", owner: "", purpose: "" });
  const ownerOk = !form.owner.trim() || UUID.test(form.owner.trim());
  const save = useMutation({
    mutationFn: () =>
      api.post("/platform/agents", {
        name: form.name.trim(),
        external_subject: form.subject.trim(),
        owner_user_id: form.owner.trim() || null,
        purpose: form.purpose.trim() || null,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform"] });
      notify.success("Agent registered");
      onClose();
    },
  });
  const set = (change: Partial<typeof form>) => setForm({ ...form, ...change });

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Register an agent</DialogTitle>
          <DialogDescription>The gateways recognise it by its subject. No password or key is stored here.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault();
            if (form.name.trim() && form.subject.trim() && ownerOk) save.mutate();
          }}
        >
          <DialogBody className="space-y-4">
            {save.isError && <InlineAlert tone="error" title="Couldn't register the agent">{formatApiDetail(save.error)}</InlineAlert>}
            <FormField label="Name" required>
              {(control) => <Input {...control} value={form.name} onChange={(e) => set({ name: e.target.value })} maxLength={255} />}
            </FormField>
            <FormField label="Subject" required hint="Its client ID or service account, exactly as your sign-in service puts it in the token.">
              {(control) => <Input {...control} value={form.subject} onChange={(e) => set({ subject: e.target.value })} maxLength={255} spellCheck={false} autoCapitalize="off" autoComplete="off" className="font-mono" />}
            </FormField>
            <FormField label="Owner's user ID" optional hint="The person who answers for it. Empty: you." error={ownerOk ? undefined : "This is not a user ID"}>
              {(control) => <Input {...control} value={form.owner} onChange={(e) => set({ owner: e.target.value })} spellCheck={false} autoComplete="off" className="font-mono" />}
            </FormField>
            <FormField label="Purpose" optional>
              {(control) => <Textarea {...control} value={form.purpose} onChange={(e) => set({ purpose: e.target.value })} rows={3} />}
            </FormField>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!form.name.trim() || !form.subject.trim() || !ownerOk}>Register</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

const columns: DataTableColumn<Agent>[] = [
  {
    id: "name",
    header: "Agent",
    mobile: "primary",
    sortable: true,
    sortValue: (a) => a.name,
    cell: (a) => (
      <div className="space-y-0.5">
        <span className="block font-medium">{a.name}</span>
        {a.purpose && <span className="line-clamp-2 whitespace-normal text-xs text-muted-foreground">{a.purpose}</span>}
      </div>
    ),
  },
  { id: "status", header: "Status", width: "120px", mobile: "status", sortable: true, sortValue: (a) => a.status, cell: (a) => <StatusBadge kind={a.status === "active" ? "healthy" : "paused"} label={a.status === "active" ? "Active" : "Disabled"} size="sm" /> },
  { id: "subject", header: "Subject", cell: (a) => <CopyableId value={a.external_subject} label="subject" /> },
  { id: "owner", header: "Owner", cell: (a) => <Subject value={`user:${a.owner_user_id}`} /> },
];

export function AgentsPage() {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = useAgents();
  const [adding, setAdding] = useState(false);
  const [disabling, setDisabling] = useState<Agent | null>(null);
  const setStatus = useMutation({
    mutationFn: ({ agent, step }: { agent: Agent; step: "enable" | "disable" }) => api.post(`/platform/agents/${agent.agent_id}/${step}`),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["platform"] }),
    onError: (err) => notify.error("Couldn't change the agent", { description: formatApiDetail(err) }),
  });
  const add = canWrite && <Button onClick={() => setAdding(true)}><Plus />Register an agent</Button>;

  return (
    <Page>
      <PageHeader title="Agents" description="AI agents that use your tables and tools, and the person who answers for each. In the SQL gateway, an application that was never registered here has all the rights of the person who uses it." actions={add} />
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Registered agents"
        data={query.data}
        columns={columns}
        rowKey={(a) => a.agent_id}
        defaultSort={{ id: "name" }}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={canWrite ? (a) =>
          a.status === "active" ? (
            <Button size="xs" variant="outline" aria-label={`Disable ${a.name}`} onClick={() => setDisabling(a)}>Disable</Button>
          ) : (
            <Button size="xs" variant="outline" aria-label={`Enable ${a.name}`} disabled={setStatus.isPending} onClick={() => setStatus.mutate({ agent: a, step: "enable" })}>Enable</Button>
          ) : undefined}
        empty={<EmptyState variant="plain" icon={<Bot />} title="No agent is registered yet" description="Register each agent, so that rules can name it and its calls are recorded under its own name." action={add} />}
      />
      {adding && <AgentDialog onClose={() => setAdding(false)} />}
      <ConfirmDialog
        open={!!disabling}
        onOpenChange={(open) => !open && setDisabling(null)}
        title={`Disable ${disabling?.name}?`}
        description="The gateways refuse its calls to tables, tools and search from now on, also when it acts for a person. Until it is blocked in your sign-in service, it can still sign in there."
        confirmLabel="Disable"
        loading={setStatus.isPending}
        onConfirm={() => (disabling ? setStatus.mutateAsync({ agent: disabling, step: "disable" }) : undefined)}
      />
    </Page>
  );
}
