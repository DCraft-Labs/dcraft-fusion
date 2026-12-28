import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Building2, Plus, Users } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { CopyableId } from "@/components/ui/copyable-id";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { StatusBadge } from "@/components/ui/status-badge";
import { useMyId } from "@/pages/platform/api";
import { customerName, useCustomers, useIsAdministrator, usePeople, useRoles, type Customer, type Person } from "./api";
import { AddPersonDialog, CustomerDialog, PasswordDialog, RightsDialog } from "./dialogs";

type Open = { what: "add" | "customer" } | { what: "rights" | "password" | "disable"; person: Person } | { what: "name"; customer: Customer } | null;

export function PeoplePage() {
  const administrator = useIsAdministrator();
  return (
    <Page>
      {administrator ? <People /> : (
        <>
          <PageHeader title="People" />
          <InlineAlert tone="info" title="Only an administrator can manage people">Ask one of them if you need other rights.</InlineAlert>
        </>
      )}
    </Page>
  );
}

function People() {
  const queryClient = useQueryClient();
  const me = useMyId();
  const people = usePeople();
  const roles = useRoles();
  const customers = useCustomers();
  const [open, setOpen] = useState<Open>(null);
  const close = () => setOpen(null);
  const setActive = useMutation({
    mutationFn: ({ person, on }: { person: Person; on: boolean }) => api.patch(`/people/${person.user_id}`, { is_active: on }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["people"] }),
    onError: (err) => notify.error("Couldn't change the account", { description: formatApiDetail(err) }),
  });
  const label = (role: string) => roles.data?.find((r) => r.name === role)?.label ?? role;
  const add = <Button onClick={() => setOpen({ what: "add" })}><Plus />Add a person</Button>;
  const alone = people.data && people.data.filter((p) => p.is_active).length < 2;

  const columns: DataTableColumn<Person>[] = [
    {
      id: "name", header: "Person", mobile: "primary", sortable: true, sortValue: (p) => p.username,
      cell: (p) => (
        <div className="space-y-0.5">
          <span className="block font-medium">{p.name || p.username}{p.user_id === me && " (you)"}</span>
          <span className="block text-xs text-muted-foreground">{p.name && p.name !== p.username ? `${p.username} · ${p.email}` : p.email}</span>
        </div>
      ),
    },
    { id: "status", header: "Status", width: "120px", mobile: "status", sortable: true, sortValue: (p) => String(p.is_active), cell: (p) => <StatusBadge kind={p.is_active ? "healthy" : "paused"} label={p.is_active ? "Active" : "Disabled"} size="sm" /> },
    { id: "roles", header: "May do", cell: (p) => (p.is_superuser ? "Administrator" : p.roles.map(label).join(", ") || <span className="text-faint">No role</span>) },
    { id: "customer", header: "Belongs to", cell: (p) => customerName(p.bank_id, customers.data) ?? (p.is_superuser ? "Every customer" : p.of_installation ? "This installation" : <span className="text-faint">None: sees nothing</span>) },
    { id: "seen", header: "Last sign-in", sortable: true, sortValue: (p) => p.last_login_at ?? "", cell: (p) => (p.last_login_at ? <RelativeTime date={p.last_login_at} /> : <span className="text-faint">Never</span>) },
  ];
  const customerColumns: DataTableColumn<Customer>[] = [
    { id: "name", header: "Customer", mobile: "primary", sortable: true, sortValue: (c) => c.name ?? "", cell: (c) => c.name ?? <span className="text-faint">No name yet</span> },
    { id: "people", header: "People", width: "100px", sortable: true, sortValue: (c) => c.people, cell: (c) => c.people },
    { id: "id", header: "ID", cell: (c) => <CopyableId value={c.bank_id} label="customer ID" /> },
  ];

  return (
    <>
      <PageHeader title="People" description="Who may sign in, and what each person may do." actions={add} />
      <StaleNotice queries={[people, customers, roles]} />
      {alone && (
        <InlineAlert tone="warning" title="There is only one person">
          Erasing somebody's data and releasing a legal hold always need a second person who approves. Add one before you need it.
        </InlineAlert>
      )}
      <DataTable
        caption="People"
        data={people.data}
        columns={columns}
        rowKey={(p) => p.user_id}
        defaultSort={{ id: "name" }}
        loading={people.isLoading}
        error={loadFailed(people) ? people.error ?? true : undefined}
        onRetry={() => people.refetch()}
        rowActions={(p) => (
          <div className="flex flex-wrap justify-end gap-1.5">
            <Button size="xs" variant="outline" aria-label={`Change what ${p.username} may do`} onClick={() => setOpen({ what: "rights", person: p })}>Rights</Button>
            {p.user_id !== me && (
              <>
                <Button size="xs" variant="outline" aria-label={`Set a new password for ${p.username}`} onClick={() => setOpen({ what: "password", person: p })}>Password</Button>
                {p.is_active
                  ? <Button size="xs" variant="outline" aria-label={`Disable ${p.username}`} onClick={() => setOpen({ what: "disable", person: p })}>Disable</Button>
                  : <Button size="xs" variant="outline" aria-label={`Enable ${p.username}`} disabled={setActive.isPending} onClick={() => setActive.mutate({ person: p, on: true })}>Enable</Button>}
              </>
            )}
          </div>
        )}
        empty={<EmptyState variant="plain" icon={<Users />} title="Nobody here yet" action={add} />}
      />
      <Section title="Customers" description="Only needed when several companies share this installation. Each one sees only what belongs to it." actions={<Button variant="outline" onClick={() => setOpen({ what: "customer" })}><Plus />Add a customer</Button>}>
        <DataTable
          caption="Customers"
          data={customers.data}
          columns={customerColumns}
          rowKey={(c) => c.bank_id}
          defaultSort={{ id: "name" }}
          loading={customers.isLoading}
          error={loadFailed(customers) ? customers.error ?? true : undefined}
          onRetry={() => customers.refetch()}
          rowActions={(c) => <Button size="xs" variant="outline" aria-label={`Name ${c.name ?? c.bank_id}`} onClick={() => setOpen({ what: "name", customer: c })}>{c.name ? "Rename" : "Name it"}</Button>}
          empty={<EmptyState variant="plain" icon={<Building2 />} title="No customers" description="Everything belongs to this installation, and only administrators see it." />}
        />
      </Section>
      {open?.what === "add" && <AddPersonDialog onClose={close} />}
      {open?.what === "customer" && <CustomerDialog onClose={close} />}
      {open?.what === "name" && <CustomerDialog customer={open.customer} onClose={close} />}
      {open?.what === "rights" && <RightsDialog person={open.person} own={open.person.user_id === me} onClose={close} />}
      {open?.what === "password" && <PasswordDialog person={open.person} onClose={close} />}
      <ConfirmDialog
        open={open?.what === "disable"}
        onOpenChange={(on) => !on && close()}
        title={`Disable ${open?.what === "disable" ? open.person.username : ""}?`}
        description="They are signed out at once and cannot sign in again until you enable the account. What they made stays."
        confirmLabel="Disable"
        loading={setActive.isPending}
        onConfirm={() => (open?.what === "disable" ? setActive.mutateAsync({ person: open.person, on: false }) : undefined)}
      />
    </>
  );
}
