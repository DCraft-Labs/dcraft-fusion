import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { DownloadCloud, Plus, Warehouse } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { isOpen, useCan, useJobs } from "../api";
import { JobBadge } from "../components/badges";
import type { Job } from "../types";
import { LoginDialog } from "./LoginDialog";
import { engineLabel, useWarehouseLogins, type WarehouseLogin } from "./api";
import { useLogins, useSaveLogin } from "./watch";

const engineOf = (login: WarehouseLogin) => login.connector_definition?.connector_type ?? "";

const SCHEDULES: [string, string][] = [["", "By hand"], ["15", "Every 15 minutes"], ["60", "Every hour"], ["360", "Every 6 hours"], ["1440", "Every day"]];
const BY_HAND = "hand";

/** Logins of warehouses and the imports of their query history. */
export function ImportsPanel({ days }: { days: number }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const canCreate = useCan("destinations:create");
  const canDelete = useCan("destinations:delete");
  const logins = useWarehouseLogins();
  const watched = useLogins();
  const saveLogin = useSaveLogin();
  const jobs = useJobs("cost", "cost_import");
  const [adding, setAdding] = useState(false);
  const [deleting, setDeleting] = useState<WarehouseLogin | null>(null);
  const busy = new Set((jobs.data ?? []).filter(isOpen).map((j) => j.destination_id));
  const nameOf = (id: string | null) => logins.data?.find((l) => l.destination_id === id)?.destination_name;

  const start = useMutation({
    mutationFn: (login: WarehouseLogin) =>
      api.post("/cost/imports", { engine: engineOf(login), destination_id: login.destination_id, days }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["platform", "jobs", "cost"] });
      notify.success("The import is waiting to start");
    },
    onError: (err) => notify.error("The import was not started", { description: formatApiDetail(err) }),
  });
  const remove = useMutation({
    mutationFn: (login: WarehouseLogin) => api.delete(`/destinations/${login.destination_id}`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["destinations"] });
      queryClient.invalidateQueries({ queryKey: ["platform", "cost"] });
    },
    onError: (err) => notify.error("Couldn't delete the login", { description: formatApiDetail(err) }),
  });

  const loginColumns: DataTableColumn<WarehouseLogin>[] = [
    { id: "name", header: "Login", mobile: "primary", cell: (l) => <span className="font-medium">{l.destination_name}</span> },
    { id: "engine", header: "Warehouse", width: "160px", cell: (l) => engineLabel(engineOf(l)) },
    {
      id: "schedule",
      header: "Import",
      width: "190px",
      cell: (l) => {
        const now = watched.data?.find((w) => w.destination_id === l.destination_id);
        if (!now) return <span className="text-faint">{watched.isLoading ? "Loading" : "Not known"}</span>;
        const every = now.import_every_minutes?.toString() ?? "";
        const offered = SCHEDULES.some(([v]) => v === every) ? SCHEDULES : [...SCHEDULES, [every, `Every ${every} minutes`] as [string, string]];
        return (
          <div className="space-y-1">
            <Select
              value={every || BY_HAND}
              disabled={!canWrite || saveLogin.isPending}
              onValueChange={(v) => saveLogin.mutate({ login: now, change: { import_every_minutes: v === BY_HAND ? null : Number(v) } })}
            >
              <SelectTrigger aria-label={`When to import from ${l.destination_name}`}><SelectValue /></SelectTrigger>
              <SelectContent>{offered.map(([v, label]) => <SelectItem key={label} value={v || BY_HAND}>{label}</SelectItem>)}</SelectContent>
            </Select>
            {now.import_failed_at && <p className="text-xs text-destructive">The last one failed</p>}
          </div>
        );
      },
    },
    {
      id: "last",
      header: "Last import",
      width: "110px",
      hideBelow: "lg",
      cell: (l) => <RelativeTime date={watched.data?.find((w) => w.destination_id === l.destination_id)?.imported_at} fallback="—" className="text-muted-foreground" />,
    },
  ];
  const jobColumns: DataTableColumn<Job>[] = [
    {
      id: "login",
      header: "Import",
      mobile: "primary",
      cell: (j) => (
        <div className="space-y-0.5">
          <span className="block font-medium">{nameOf(j.destination_id) ?? "Deleted login"}</span>
          {j.error && <span className="block whitespace-normal text-xs text-destructive">{j.error}</span>}
          {typeof j.result.idle_error === "string" && <span className="block whitespace-normal text-xs text-destructive">{j.result.idle_error}</span>}
          {typeof j.result.cost_error === "string" && <span className="block whitespace-normal text-xs text-destructive">{j.result.cost_error}</span>}
        </div>
      ),
    },
    { id: "status", header: "Status", width: "120px", mobile: "status", cell: (j) => <JobBadge status={j.status} /> },
    { id: "queries", header: "Queries", numeric: true, width: "100px", cell: (j) => formatNumber(j.result.queries as number | undefined) },
    { id: "wasteful", header: "With waste", numeric: true, width: "110px", cell: (j) => formatNumber(j.result.wasteful as number | undefined) },
    { id: "when", header: "Finished", width: "110px", cell: (j) => <RelativeTime date={j.finished_at} fallback="Not yet" className="text-muted-foreground" /> },
  ];
  const add = canCreate && <Button size="sm" variant="outline" onClick={() => setAdding(true)}><Plus />Add a login</Button>;

  return (
    <div className="space-y-6">
      <StaleNotice queries={[logins, watched, jobs]} />
      <Section title="Warehouse logins" description={`An import by hand reads the last ${days} days. A scheduled one reads what is new and the two days before, because costs arrive late. A missed one raises an alert. Reading the same days again changes nothing.`} actions={logins.data?.length ? add : undefined}>
        <DataTable
          caption="Warehouse logins"
          data={logins.data}
          columns={loginColumns}
          rowKey={(l) => l.destination_id}
          loading={logins.isLoading}
          error={loadFailed(logins) ? logins.error ?? true : undefined}
          onRetry={() => logins.refetch()}
          rowActions={(l) => (
            <div className="flex flex-wrap justify-end gap-2">
              {canWrite && (
                <Button size="xs" variant="outline" disabled={busy.has(l.destination_id) || start.isPending} onClick={() => start.mutate(l)}>
                  <DownloadCloud />
                  {busy.has(l.destination_id) ? "Importing" : "Import history"}
                </Button>
              )}
              {canDelete && <Button size="xs" variant="ghost" onClick={() => setDeleting(l)}>Delete</Button>}
            </div>
          )}
          empty={
            <EmptyState
              variant="plain"
              icon={<Warehouse />}
              title="No warehouse login yet"
              description="Add a login for Snowflake, Databricks, BigQuery or Trino. Its query history shows what queries cost and where money is wasted."
              action={add}
            />
          }
        />
      </Section>
      <Section title="Imports">
        <DataTable
          caption="Imports of query history"
          data={jobs.data}
          columns={jobColumns}
          rowKey={(j) => j.job_id}
          loading={jobs.isLoading}
          error={loadFailed(jobs) ? jobs.error ?? true : undefined}
          onRetry={() => jobs.refetch()}
          empty={<EmptyState variant="plain" size="sm" icon={<DownloadCloud />} title="Nothing was imported yet" description="Start an import from a login above." />}
        />
      </Section>
      {adding && <LoginDialog onClose={() => setAdding(false)} />}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={`Delete the login ${deleting?.destination_name}?`}
        description="No more history is imported with it, and its running queries are no longer watched. Queries imported so far stay."
        loading={remove.isPending}
        onConfirm={() => (deleting ? remove.mutateAsync(deleting) : undefined)}
      />
    </div>
  );
}
