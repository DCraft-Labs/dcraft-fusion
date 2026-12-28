import { useState } from "react";
import { OctagonX, Warehouse } from "lucide-react";
import { Link } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { formatDuration } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { StatusBadge } from "@/components/ui/status-badge";
import { useCan } from "../api";
import { ModeBadge } from "../components/badges";
import { formatUsd } from "../labels";
import { formatGb } from "../policies/describe";
import { engineLabel } from "./api";
import { GuardDialog } from "./GuardDialog";
import { useLogins, useStops, type Limits, type Stop, type WatchedLogin } from "./watch";

const limitsText = (l: Limits) =>
  [
    l.max_minutes && `${l.max_minutes} minutes`,
    l.max_bytes && formatGb(l.max_bytes),
    l.max_usd && `${formatUsd(l.max_usd)} a query`,
    l.daily_usd_per_user && `${formatUsd(l.daily_usd_per_user)} a person and day`,
  ].filter(Boolean).join(", ");

const STATE: Record<Stop["state"], { kind: StatusKind; label: string }> = {
  over: { kind: "lagging", label: "Over the limit" },
  asked: { kind: "initial", label: "Being stopped" },
  stopped: { kind: "healthy", label: "Stopped" },
  not_stopped: { kind: "failed", label: "Not stopped" },
  ended: { kind: "neutral", label: "Ended by itself" },
};

const stopColumns: DataTableColumn<Stop>[] = [
  {
    id: "query",
    header: "Query",
    mobile: "primary",
    cell: (s) => (
      <div className="space-y-1">
        <code title={s.sql_shape ?? undefined} className="line-clamp-2 whitespace-normal break-words font-mono text-xs font-medium">{s.sql_shape ?? s.external_id}</code>
        <p className="whitespace-normal text-xs text-muted-foreground">{s.reason}</p>
        {s.error && <p className="whitespace-normal text-xs text-destructive">{s.error}</p>}
      </div>
    ),
  },
  { id: "state", header: "Result", width: "140px", mobile: "status", cell: (s) => <StatusBadge kind={STATE[s.state].kind} label={STATE[s.state].label} size="sm" /> },
  { id: "who", header: "Who", width: "160px", cell: (s) => <span className="break-all">{s.subject ?? "Not known"}</span> },
  { id: "login", header: "Login", width: "150px", hideBelow: "xl", cell: (s) => s.login ?? "Deleted login" },
  { id: "ran", header: "Ran for", width: "90px", numeric: true, cell: (s) => formatDuration(s.running_ms / 1000) },
  { id: "usd", header: "Cost by then", width: "110px", numeric: true, cell: (s) => (s.estimated_usd === null ? "Not known" : `About ${formatUsd(s.estimated_usd)}`) },
  { id: "at", header: "Found", width: "100px", cell: (s) => <RelativeTime date={s.found_at} className="text-muted-foreground" /> },
];

/** Queries that go to a warehouse directly and are stopped while they run. */
export function GuardPanel({ days }: { days: number }) {
  const canWrite = useCan("platform:write");
  const logins = useLogins();
  const stops = useStops(days);
  const [editing, setEditing] = useState<WatchedLogin | null>(null);
  const loginColumns: DataTableColumn<WatchedLogin>[] = [
    {
      id: "name",
      header: "Login",
      mobile: "primary",
      cell: (l) => (
        <div className="space-y-0.5">
          <span className="font-medium">{l.name}</span> <span className="text-xs text-muted-foreground">{engineLabel(l.engine)}</span>
          {l.guard_mode !== "off" && <p className="whitespace-normal text-xs text-muted-foreground">Limit: {limitsText(l.guard_limits)}. A look every {l.guard_every_seconds} seconds.</p>}
          {l.guard_mode !== "off" && l.look_error && <p className="whitespace-normal text-xs text-destructive">Not watched now: {l.look_error}</p>}
          {l.guard_mode !== "off" && l.notes.map((n) => <p key={n} className="whitespace-normal text-xs text-[var(--status-degraded)]">{n}</p>)}
        </div>
      ),
    },
    { id: "mode", header: "Queries over a limit", width: "170px", mobile: "status", cell: (l) => <ModeBadge mode={l.guard_mode} /> },
    { id: "looked", header: "Last look", width: "120px", cell: (l) => <RelativeTime date={l.guard_mode === "off" ? null : l.looked_at} fallback={l.guard_mode === "off" ? "—" : "Not yet"} className="text-muted-foreground" /> },
  ];
  return (
    <div className="space-y-6">
      <StaleNotice queries={[logins, stops]} />
      <Section title="Warehouses" description="Queries sent to a warehouse directly do not pass the SQL gateway. Here they can be stopped while they run, some seconds after they went over a limit.">
        <DataTable
          caption="Warehouses whose running queries can be watched"
          data={logins.data}
          columns={loginColumns}
          rowKey={(l) => l.destination_id}
          loading={logins.isLoading}
          error={loadFailed(logins) ? logins.error ?? true : undefined}
          onRetry={() => logins.refetch()}
          rowActions={canWrite ? (l) => <Button size="xs" variant="outline" onClick={() => setEditing(l)}>Set limits</Button> : undefined}
          empty={<EmptyState variant="plain" icon={<Warehouse />} title="No warehouse login yet" description="Add a login under Imports. The same login is used here." action={<Button asChild size="sm" variant="outline"><Link to="?tab=imports">Go to Imports</Link></Button>} />}
        />
      </Section>
      <Section title="Queries over a limit" description={`Found in the last ${days} days, the newest 500.`}>
        <DataTable
          caption="Queries over a limit"
          data={stops.data}
          columns={stopColumns}
          rowKey={(s) => s.cost_stop_id}
          loading={stops.isLoading}
          error={loadFailed(stops) ? stops.error ?? true : undefined}
          onRetry={() => stops.refetch()}
          empty={<EmptyState variant="plain" size="sm" icon={<OctagonX />} title="No running query went over a limit" description="Set limits for a warehouse above. Only watch first to see what would be stopped." />}
        />
      </Section>
      {editing && <GuardDialog login={editing} onClose={() => setEditing(null)} />}
    </div>
  );
}
