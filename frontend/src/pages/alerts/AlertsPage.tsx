import { useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { BellRing, Check, CheckCheck, MoreHorizontal } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { useBreakpoint } from "@/components/ui/use-media-query";
import { toast } from "@/hooks/use-toast";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Select, SelectTrigger, SelectValue, SelectContent, SelectItem } from "@/components/ui/select";
import {
  DropdownMenu,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
} from "@/components/ui/dropdown-menu";
import { AlertsSubnav } from "./components/AlertsSubnav";
import { SeverityBadge } from "./components/SeverityBadge";
import { AlertStateBadge } from "./components/AlertStateBadge";
import { QueryError } from "./components/QueryError";
import { SEVERITIES } from "./components/alert-options";
import { severityLabel } from "./components/alert-options";
import { fetchAllPages, useLookup, type Alert } from "./components/api";

type StateFilter = "active" | "acknowledged" | "resolved" | "all";

const SEVERITY_RANK: Record<string, number> = { critical: 0, error: 1, warning: 2, info: 3 };

const SEVERITY_COLOR: Record<string, string> = {
  critical: "var(--status-failed)",
  error: "var(--status-degraded)",
  warning: "var(--status-lagging)",
  info: "var(--status-initial)",
};

const REFRESH_MS = 15_000;

/** Every open alert (so header counts are complete) plus the newest page of resolved ones. */
async function fetchAlerts() {
  const [active, acknowledged, resolved] = await Promise.all([
    fetchAllPages<Alert>("/alerts", "alerts", { status: "active" }),
    fetchAllPages<Alert>("/alerts", "alerts", { status: "acknowledged" }),
    api
      .get<{ alerts: Alert[]; total: number }>("/alerts", { params: { status: "resolved", page_size: 100 } })
      .then((r) => r.data),
  ]);
  return { open: [...active, ...acknowledged], resolved: resolved.alerts, resolvedTotal: resolved.total };
}

function RowActions({
  alert,
  onAcknowledge,
  onResolve,
  busy,
}: {
  alert: Alert;
  onAcknowledge: (id: string) => void;
  onResolve: (id: string) => void;
  busy: boolean;
}) {
  const desktop = useBreakpoint("md");
  if (alert.status === "resolved") return null;
  const canAck = alert.status === "active";

  if (desktop) {
    return (
      <>
        {canAck && (
          <Button size="xs" variant="outline" disabled={busy} onClick={() => onAcknowledge(alert.alert_id)}>
            <Check />
            Acknowledge
          </Button>
        )}
        <Button size="xs" variant="outline" disabled={busy} onClick={() => onResolve(alert.alert_id)}>
          <CheckCheck />
          Resolve
        </Button>
      </>
    );
  }

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${alert.title ?? "alert"}`}>
          <MoreHorizontal />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent>
        {canAck && (
          <DropdownMenuItem onSelect={() => onAcknowledge(alert.alert_id)}>
            <Check />
            Acknowledge
          </DropdownMenuItem>
        )}
        <DropdownMenuItem onSelect={() => onResolve(alert.alert_id)}>
          <CheckCheck />
          Resolve
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

export function AlertsPage() {
  const queryClient = useQueryClient();
  const [stateFilter, setStateFilter] = useState<StateFilter>("active");
  const [severityFilter, setSeverityFilter] = useState("all");
  const [connectionFilter, setConnectionFilter] = useState("all");
  const [search, setSearch] = useState("");
  const [showEffects, setShowEffects] = useState(false);

  const query = useQuery({
    queryKey: ["alerts", "list"],
    queryFn: fetchAlerts,
    refetchInterval: REFRESH_MS,
  });
  const { data, error, refetch } = query;
  // A poll on a query with no data resets it to "pending"; keep showing the failure meanwhile.
  const isError = query.isError || (!data && query.errorUpdateCount > 0);
  const alerts = useMemo(() => (data ? [...data.open, ...data.resolved] : []), [data]);
  const connections = useLookup("connection");

  const onMutationError = (what: string) => (err: unknown) =>
    toast({
      title: `Couldn't ${what} the alert`,
      description: formatApiDetail(err),
      variant: "destructive",
    });

  const acknowledgeMutation = useMutation({
    mutationFn: (id: string) => api.post(`/alerts/${id}/acknowledge`, {}),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["alerts"] }),
    onError: onMutationError("acknowledge"),
  });

  const resolveMutation = useMutation({
    mutationFn: (id: string) => api.post(`/alerts/${id}/resolve`, {}),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["alerts"] }),
    onError: onMutationError("resolve"),
  });

  const open = data?.open ?? [];
  const counts = {
    active: open.filter((a) => a.status === "active").length,
    acknowledged: open.filter((a) => a.status === "acknowledged").length,
    resolved: data?.resolvedTotal ?? 0,
  };
  const severityCounts = SEVERITIES.map((s) => ({ severity: s, count: open.filter((a) => a.severity === s).length }))
    .filter((s) => s.count > 0)
    .reverse();

  const connectionIds = useMemo(
    () => [...new Set(alerts.map((a) => a.connection_id).filter(Boolean))] as string[],
    [alerts],
  );

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return alerts.filter((a) => {
      if (stateFilter !== "all" && a.status !== stateFilter) return false;
      if (severityFilter !== "all" && a.severity !== severityFilter) return false;
      if (connectionFilter !== "all" && a.connection_id !== connectionFilter) return false;
      if (q && !a.title?.toLowerCase().includes(q) && !a.message?.toLowerCase().includes(q)) return false;
      return true;
    });
  }, [alerts, stateFilter, severityFilter, connectionFilter, search]);

  // An effect is listed below its cause, unless the cause is not in this list.
  const listed = useMemo(() => new Set(filtered.map((a) => a.alert_id)), [filtered]);
  const effects = filtered.filter((a) => a.cause_alert_id && listed.has(a.cause_alert_id)).length;
  const rows = showEffects ? filtered : filtered.filter((a) => !a.cause_alert_id || !listed.has(a.cause_alert_id));

  const activeFilters = Number(severityFilter !== "all") + Number(connectionFilter !== "all");
  const clearFilters = () => {
    setSeverityFilter("all");
    setConnectionFilter("all");
    setSearch("");
  };
  const refined = activeFilters > 0 || search.trim() !== "";
  const busy = acknowledgeMutation.isPending || resolveMutation.isPending;

  const columns: DataTableColumn<Alert>[] = [
    {
      id: "alert",
      header: "Alert",
      mobile: "primary",
      sortable: true,
      sortValue: (a) => a.title ?? a.message,
      cell: (a) => (
        <span className="block min-w-0">
          <span className="block truncate font-medium">{a.title ?? a.message}</span>
          {a.title && a.message && (
            <span className="block truncate text-xs font-normal text-muted-foreground">{a.message}</span>
          )}
          {a.explains > 0 && (
            <span className="block text-xs font-normal text-muted-foreground">
              Explains {a.explains} more {a.explains === 1 ? "alert" : "alerts"}
            </span>
          )}
          {a.cause_alert_id && (
            <span className="block text-xs font-normal text-muted-foreground">Follows from another alert, not sent by itself</span>
          )}
        </span>
      ),
    },
    {
      id: "severity",
      header: "Severity",
      width: "120px",
      sortable: true,
      sortValue: (a) => SEVERITY_RANK[a.severity] ?? 9,
      cell: (a) => <SeverityBadge severity={a.severity} />,
      mobile: "secondary",
      mobileLabel: "Severity",
    },
    {
      id: "state",
      header: "State",
      width: "140px",
      mobile: "status",
      sortable: true,
      sortValue: (a) => a.status,
      cell: (a) => <AlertStateBadge status={a.status} />,
    },
    {
      id: "connection",
      header: "Connection",
      hideBelow: "lg",
      sortable: true,
      sortValue: (a) => (a.connection_id ? connections.nameOf(a.connection_id) : null),
      cell: (a) => (a.connection_id ? connections.nameOf(a.connection_id) : <span className="text-faint">None</span>),
      mobile: "secondary",
      mobileLabel: "Connection",
    },
    {
      id: "fired",
      header: "Fired",
      width: "110px",
      sortable: true,
      sortValue: (a) => new Date(a.triggered_at),
      cell: (a) => <RelativeTime date={a.triggered_at} className="text-muted-foreground" />,
      mobile: "secondary",
      mobileLabel: "Fired",
    },
  ];

  // Never claim "nothing is firing" unless the latest request succeeded.
  const summary = !data ? undefined : isError ? (
    <span className="text-muted-foreground">Current state unknown, last refresh failed</span>
  ) : open.length === 0 ? (
    <span className="text-muted-foreground">Nothing is firing</span>
  ) : (
    <>
      {severityCounts.map(({ severity, count }) => (
        <span key={severity} className="num font-medium" style={{ color: SEVERITY_COLOR[severity] }}>
          {count} {severityLabel(severity).toLowerCase()}
        </span>
      ))}
      <span className="num text-muted-foreground">{open.length} open in total</span>
    </>
  );

  const noAlertsAtAll = !isError && !!data && alerts.length === 0;

  return (
    <Page>
      <PageHeader title="Alerts" meta={summary} />
      <AlertsSubnav />

      {isError && <QueryError what="alerts" error={error ?? "Retrying…"} onRetry={() => refetch()} stale={!!data} />}

      {isError && !data ? null : noAlertsAtAll ? (
        <EmptyState
          icon={<BellRing />}
          title="Nothing is firing"
          description="Alerts appear here when copying stops, a table falls behind, or a rule's condition is met. Rules decide what to watch; channels decide who gets told."
          action={
            <Button asChild>
              <Link to="/alerts/rules/new">Create a rule</Link>
            </Button>
          }
          secondaryAction={
            <Button asChild variant="ghost">
              <Link to="/alerts/channels">Set up channels</Link>
            </Button>
          }
        />
      ) : (
        <div className="space-y-4">
          <Tabs value={stateFilter} onValueChange={(v) => setStateFilter(v as StateFilter)}>
            <TabsList variant="pill" aria-label="Alert state">
              <TabsTrigger value="active">
                Firing <span className="num ml-1.5 text-muted-foreground">{counts.active}</span>
              </TabsTrigger>
              <TabsTrigger value="acknowledged">
                Acknowledged <span className="num ml-1.5 text-muted-foreground">{counts.acknowledged}</span>
              </TabsTrigger>
              <TabsTrigger value="resolved">
                Resolved <span className="num ml-1.5 text-muted-foreground">{counts.resolved}</span>
              </TabsTrigger>
              <TabsTrigger value="all">All</TabsTrigger>
            </TabsList>
          </Tabs>

          <FilterBar
            search={{ value: search, onChange: setSearch, placeholder: "Search alerts" }}
            activeCount={activeFilters}
            onClear={refined ? clearFilters : undefined}
            resultLabel={!data ? undefined : `${rows.length} ${rows.length === 1 ? "alert" : "alerts"}`}
            filters={
              <>
                <FilterField label="Severity">
                  <Select value={severityFilter} onValueChange={setSeverityFilter}>
                    <SelectTrigger className="w-[150px]">
                      <SelectValue placeholder="Severity" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="all">All severities</SelectItem>
                      <SelectItem value="critical">Critical</SelectItem>
                      <SelectItem value="error">Error</SelectItem>
                      <SelectItem value="warning">Warning</SelectItem>
                      <SelectItem value="info">Info</SelectItem>
                    </SelectContent>
                  </Select>
                </FilterField>
                {connectionIds.length > 0 && (
                  <FilterField label="Connection">
                    <Select value={connectionFilter} onValueChange={setConnectionFilter}>
                      <SelectTrigger className="w-[180px]">
                        <SelectValue placeholder="Connection" />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="all">All connections</SelectItem>
                        {connectionIds.map((c) => (
                          <SelectItem key={c} value={c}>
                            {connections.nameOf(c)}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </FilterField>
                )}
              </>
            }
          />

          {data && data.resolvedTotal > data.resolved.length && (stateFilter === "resolved" || stateFilter === "all") && (
            <p className="text-xs text-muted-foreground">
              Showing the newest {data.resolved.length} of {data.resolvedTotal} resolved alerts.
            </p>
          )}

          {effects > 0 && (
            <label className="flex w-fit cursor-pointer items-center gap-2 text-ui text-muted-foreground">
              <input type="checkbox" checked={showEffects} onChange={(e) => setShowEffects(e.target.checked)} className="accent-primary" />
              Also list the {effects} {effects === 1 ? "alert" : "alerts"} that {effects === 1 ? "follows" : "follow"} from these
            </label>
          )}

          <DataTable
            caption="Alerts"
            data={rows}
            columns={columns}
            rowKey={(a) => a.alert_id}
            rowHref={(a) => `/alerts/${a.alert_id}`}
            loading={!data}
            defaultSort={{ id: "fired", desc: true }}
            rowActions={(a) => (
              <RowActions
                alert={a}
                busy={busy}
                onAcknowledge={(id) => acknowledgeMutation.mutate(id)}
                onResolve={(id) => resolveMutation.mutate(id)}
              />
            )}
            empty={
              <EmptyState
                variant="plain"
                size="sm"
                icon={<BellRing />}
                title={
                  isError
                    ? "Couldn't refresh alerts"
                    : refined
                    ? "No alerts match these filters"
                    : stateFilter === "active"
                      ? "Nothing is firing"
                      : stateFilter === "acknowledged"
                        ? "No acknowledged alerts"
                        : stateFilter === "resolved"
                          ? "No resolved alerts yet"
                          : "No alerts"
                }
                description={
                  isError
                    ? "This list may be out of date."
                    : refined
                    ? "Clear the search or filters to see more."
                    : stateFilter === "active"
                      ? "No rule is over its limit and no module has raised an alert."
                      : "Alerts move here after someone acknowledges or resolves them."
                }
                action={
                  refined ? (
                    <Button variant="outline" size="sm" onClick={clearFilters}>
                      Clear filters
                    </Button>
                  ) : undefined
                }
              />
            }
          />
        </div>
      )}
    </Page>
  );
}
