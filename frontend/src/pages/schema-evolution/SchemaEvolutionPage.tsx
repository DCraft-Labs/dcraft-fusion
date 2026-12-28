import { useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { GitBranch, RefreshCw } from "lucide-react";
import { api, fetchList } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { useAllConnections } from "@/hooks/use-connections";
import { ErrorState, StaleNotice } from "@/components/ui/error-state";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { FlowPath } from "@/components/ui/flow-path";
import { Input } from "@/components/ui/input";
import { KeyValue } from "@/components/ui/key-value";
import { Label } from "@/components/ui/label";
import { MetricStrip, type Metric } from "@/components/ui/metric-strip";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { humanizeStatus, isFlowing, statusKind } from "@/lib/status";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { SchemaDiffView, SchemaTimeline, type SchemaChangeEvent } from "./components/SchemaTimeline";

interface ConnectionItem {
  connection_id: string;
  connection_name: string;
  status: string;
  source?: { source_name?: string; connector_type?: string } | null;
  destination?: { destination_name?: string; connector_type?: string } | null;
  streams?: Array<{ stream_id?: string }> | null;
}

export function SchemaEvolutionPage() {
  const queryClient = useQueryClient();
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState("all");
  const [reviewEvent, setReviewEvent] = useState<SchemaChangeEvent | null>(null);
  const [reviewNotes, setReviewNotes] = useState("");

  const eventsQuery = useQuery<SchemaChangeEvent[]>({
    queryKey: ["schema-evolution", "events"],
    queryFn: () => fetchList<SchemaChangeEvent>("/schema-evolution/events", "schema_changes"),
  });
  const { isFetching, refetch } = eventsQuery;
  const events = useMemo(() => eventsQuery.data ?? [], [eventsQuery.data]);
  const eventsFailed = loadFailed(eventsQuery) || (eventsQuery.isError && events.length === 0);
  const isLoading = eventsQuery.isLoading && !eventsFailed;

  const connsQuery = useAllConnections<ConnectionItem>();
  const connections = connsQuery.data ?? [];
  const connsFailed = loadFailed(connsQuery) || (connsQuery.isError && connections.length === 0);
  const connsLoading = connsQuery.isLoading && !connsFailed;

  const reviewMutation = useMutation({
    mutationFn: (changeId: string) =>
      api.post(`/schema-evolution/events/${changeId}/review`, { review_notes: reviewNotes.trim() || undefined }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["schema-evolution"] });
      setReviewEvent(null);
      setReviewNotes("");
      notify.success("Marked as reviewed");
    },
    onError: (err) => notify.error("Could not save the review", { description: formatApiDetail(err) }),
  });

  const pendingCount = events.filter((e) => e.status === "pending").length;
  const breakingCount = events.filter((e) => e.is_breaking).length;

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return events.filter((e) => {
      if (statusFilter !== "all" && (e.status === "pending") !== (statusFilter === "pending")) return false;
      if (!q) return true;
      return (
        e.table_name.toLowerCase().includes(q) ||
        (e.connection_name ?? e.source_name ?? "").toLowerCase().includes(q) ||
        e.change_type.toLowerCase().includes(q)
      );
    });
  }, [events, search, statusFilter]);

  const count = (n: number) => (eventsQuery.data ? formatNumber(n) : "—");
  const metrics: Metric[] = [
    {
      id: "pending",
      label: "Pending review",
      value: count(pendingCount),
      hint: eventsFailed ? "Unavailable" : !eventsQuery.data ? undefined : pendingCount > 0 ? "Not looked at yet" : "None waiting",
    },
    { id: "breaking", label: "Breaking", value: count(breakingCount) },
    { id: "connections", label: "Connections tracked", value: connsQuery.data ? formatNumber(connections.length) : "—" },
  ];

  const connColumns: DataTableColumn<ConnectionItem>[] = [
    {
      id: "name",
      header: "Connection",
      mobile: "primary",
      sortable: true,
      sortValue: (c) => c.connection_name,
      cell: (c) => <span className="font-medium text-foreground">{c.connection_name}</span>,
    },
    {
      id: "flow",
      header: "Flow",
      hideBelow: "lg",
      mobile: "hidden",
      cell: (c) => (
        <FlowPath
          size="compact"
          status={statusKind(c.status)}
          live={isFlowing(statusKind(c.status))}
          source={{ name: c.source?.source_name ?? "Source", type: c.source?.connector_type }}
          destination={{ name: c.destination?.destination_name ?? "Destination", type: c.destination?.connector_type }}
        />
      ),
    },
    {
      id: "status",
      header: "Status",
      mobile: "status",
      width: "120px",
      cell: (c) => <StatusBadge kind={statusKind(c.status)} label={humanizeStatus(c.status)} variant="dot" size="sm" />,
    },
    {
      id: "streams",
      header: "Streams",
      numeric: true,
      cell: (c) => formatNumber(c.streams?.length ?? 0),
    },
  ];

  const reviewId = reviewEvent?.event_id ?? "";

  return (
    <Page>
      <PageHeader
        title="Schema evolution"
        description="Changes to tables and columns on your sources. Reviewing one records that you have seen it; it does not hold back copying."
        actions={
          <Button variant="outline" size="sm" onClick={() => refetch()} loading={isFetching && !isLoading}>
            <RefreshCw />
            Refresh
          </Button>
        }
      />

      <StaleNotice queries={[eventsQuery, connsQuery]} />

      <MetricStrip aria-label="Schema evolution summary" loading={isLoading} metrics={metrics} />

      <Section title="Change timeline">
        {events.length > 0 && (
          <FilterBar
            className="mb-4"
            search={{ value: search, onChange: setSearch, placeholder: "Search table, source, or change" }}
            activeCount={Number(statusFilter !== "all")}
            onClear={() => setStatusFilter("all")}
            resultLabel={`${formatNumber(filtered.length)} changes`}
            filters={
              <FilterField label="Status">
                <Select value={statusFilter} onValueChange={setStatusFilter}>
                  <SelectTrigger className="w-full md:w-40">
                    <SelectValue placeholder="Status" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all">All statuses</SelectItem>
                    <SelectItem value="pending">Pending review</SelectItem>
                    <SelectItem value="reviewed">Reviewed</SelectItem>
                  </SelectContent>
                </Select>
              </FilterField>
            }
          />
        )}

        {isLoading ? (
          <div className="space-y-3">
            <Skeleton className="h-24 w-full rounded-lg" />
            <Skeleton className="h-24 w-full rounded-lg" />
          </div>
        ) : eventsFailed ? (
          <ErrorState
            title="Couldn't load schema changes"
            error={eventsQuery.error}
            onRetry={() => refetch()}
            retrying={isFetching}
          />
        ) : filtered.length > 0 ? (
          <SchemaTimeline
            events={filtered}
            showConnection
            onReview={(evt) => {
              setReviewEvent(evt);
              setReviewNotes("");
            }}
          />
        ) : (
          <EmptyState
            icon={<GitBranch />}
            title={events.length === 0 ? "No schema changes recorded" : "No schema changes match your filters"}
            description={
              events.length === 0
                ? "Sources are compared with their last known schema once a day. Added, dropped or altered tables and columns appear here."
                : "Try clearing the status filter or search query."
            }
          />
        )}
      </Section>

      <Section variant="panel" flush title="Schemas by connection" description="Select a connection to inspect its current columns and change history.">
        <DataTable
          variant="bare"
          data={connections}
          columns={connColumns}
          rowKey={(c) => c.connection_id}
          rowHref={(c) => `/schema-evolution/${c.connection_id}`}
          loading={connsLoading}
          error={connsFailed ? (connsQuery.error ?? true) : undefined}
          onRetry={() => connsQuery.refetch()}
          caption="Connections with tracked schemas"
          empty={
            <EmptyState
              variant="plain"
              size="sm"
              title="No connections yet"
              description="Create a connection to start tracking source schemas."
            />
          }
        />
      </Section>

      <Dialog open={!!reviewEvent} onOpenChange={(open) => !open && setReviewEvent(null)}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Review schema change</DialogTitle>
            <DialogDescription>Records that you have seen this change. Copying follows the source on its own; nothing is held back.</DialogDescription>
          </DialogHeader>
          {reviewEvent && (
            <div className="space-y-4">
              <KeyValue
                columns={2}
                items={[
                  { label: reviewEvent.connection_name ? "Connection" : "Source", value: reviewEvent.connection_name ?? reviewEvent.source_name ?? "—" },
                  { label: "Table", value: reviewEvent.table_name, mono: true },
                  { label: "Change", value: reviewEvent.change_type.replace(/_/g, " ") },
                  { label: "Detected", value: <RelativeTime date={reviewEvent.detected_at} /> },
                ]}
              />

              <SchemaDiffView event={reviewEvent} />

              {reviewEvent.schema_diff && Object.keys(reviewEvent.schema_diff).length > 0 && (
                <CodeBlock title="Schema diff" language="json" code={reviewEvent.schema_diff} maxHeight="180px" />
              )}

              <div className="space-y-1.5">
                <Label htmlFor="review-notes" optional>
                  Review notes
                </Label>
                <Input
                  id="review-notes"
                  placeholder="What you checked or changed"
                  value={reviewNotes}
                  onChange={(e) => setReviewNotes(e.target.value)}
                />
              </div>
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setReviewEvent(null)}>
              Cancel
            </Button>
            <Button onClick={() => reviewId && reviewMutation.mutate(reviewId)} loading={reviewMutation.isPending}>
              Mark as reviewed
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Page>
  );
}
