import { useState } from "react";
import { Pencil, Trash2 } from "lucide-react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { api } from "@/lib/api";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { MetricStrip } from "@/components/ui/metric-strip";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { isOpen, useCan } from "@/pages/platform/api";
import { count } from "@/pages/platform/labels";
import { CollectionDialog } from "./CollectionDialog";
import { LogTable } from "./LogTable";
import { QualityPanel } from "./QualityPanel";
import { TryPanel } from "./TryPanel";
import { kindsInWords, post, useCollections, useCounts, useSend, type Collection } from "./api";

function Contents({ c }: { c: Collection }) {
  const canWrite = useCan("platform:write");
  const query = useCounts(c.collection_id);
  const start = useSend(() => post(`/search/collections/${c.collection_id}/count`), undefined, "Counting was not started");
  const last = query.data?.[0];
  const done = query.data?.find((r) => r.status === "succeeded");
  const now = done?.result.now;
  const running = !!last && isOpen(last);
  const replaced = kindsInWords(now?.replaced);
  return (
    <Section
      variant="panel"
      title="What is in it"
      description="Counted in the store itself."
      actions={canWrite && <Button size="sm" variant="outline" loading={start.isPending || running} onClick={() => start.mutate(undefined)}>Count now</Button>}
    >
      <div className="space-y-3">
        {last?.status === "failed" && <InlineAlert tone="error" title="The last count failed">{last.error}</InlineAlert>}
        {now ? (
          <>
            <MetricStrip
              variant="bare"
              aria-label="What is in the collection"
              metrics={[
                { id: "docs", label: "Documents", value: formatNumber(now.documents) },
                { id: "pieces", label: "Pieces", value: formatNumber(now.pieces) },
                { id: "nobody", label: "Nobody may see", value: formatNumber(now.nobody), hint: "Their rights are not known" },
                { id: "open", label: "Being written", value: formatNumber(now.unfinished), hint: "Not found until complete" },
              ]}
            />
            <p className="text-ui text-muted-foreground">
              Counted <RelativeTime date={done?.finished_at} />. Model: {now.model}.{" "}
              {replaced
                ? `Personal values replaced before the text left for the embedding server: ${replaced}.`
                : "No personal values were replaced in the texts."}
            </p>
          </>
        ) : (
          !query.isLoading && <p className="text-ui text-muted-foreground">{running ? "Counting now." : "Not counted yet."}</p>
        )}
      </div>
    </Section>
  );
}

const TABS = [["try", "Try it"], ["quality", "Quality"], ["log", "Questions"]] as const;

export function CollectionPage() {
  const { id = "" } = useParams();
  const navigate = useNavigate();
  const canWrite = useCan("platform:write");
  const query = useCollections();
  const [params, setParams] = useSearchParams();
  const tab = TABS.find(([t]) => t === params.get("tab"))?.[0] ?? "try";
  const [editing, setEditing] = useState(false);
  const [removing, setRemoving] = useState(false);
  const c = query.data?.find((x) => x.collection_id === id);
  const remove = useSend(async () => {
    await api.delete(`/search/collections/${id}`);
    navigate("/ai-search", { replace: true });
  }, "Collection removed", "The collection was not removed");

  if (loadFailed(query)) return <DetailLoadError error={query.error} what="Collection" backTo="/ai-search" backLabel="Back to AI search" onRetry={() => query.refetch()} />;
  if (!query.data) return <Page><Skeleton className="h-64 w-full" /></Page>;
  if (!c) return <DetailLoadError error={{ response: { status: 404 } }} what="Collection" backTo="/ai-search" backLabel="Back to AI search" onRetry={() => query.refetch()} />;

  return (
    <Page>
      <PageHeader
        title={c.name}
        back={{ to: "/ai-search", label: "AI search" }}
        description={c.description || undefined}
        meta={
          <>
            <StatusBadge kind={!c.enabled ? "paused" : c.problem ? "failed" : "healthy"} label={!c.enabled ? "Switched off" : c.problem ? "Cannot be searched" : "Can be searched"} />
            <span className="break-all font-mono text-xs">{c.dest_schema}.{c.dest_table}</span>
            <span>in {c.destination_name}</span>
            <span>{count(c.per_minute, "question")} per minute for one caller</span>
          </>
        }
        secondaryActions={canWrite ? [
          { label: "Change", icon: <Pencil />, onSelect: () => setEditing(true) },
          { label: "Remove collection", icon: <Trash2 />, destructive: true, onSelect: () => setRemoving(true) },
        ] : []}
      />
      <StaleNotice queries={[query]} />
      {c.enabled && c.problem && <InlineAlert tone="error" title="Nobody can search it now">{c.problem}</InlineAlert>}
      <InlineAlert title="How fast a right is gone">
        A right that is taken away at the source is gone from the search as soon as the connection has delivered the change. A connection that reads the source every hour is up to an hour late.
      </InlineAlert>
      <p className="text-ui text-muted-foreground">
        Rules under <Link to="/policies" className="text-accent-text hover:underline">Policies</Link> apply here too. If this table has personal or unchecked columns, a residency rule refuses the search until you enter where the engine "search" runs, under <Link to="/residency" className="text-accent-text hover:underline">Residency</Link>. A rule about hidden columns refuses it until the columns of this table are checked, and always when it hides the text itself.
      </p>
      <Contents c={c} />
      {canWrite && (
        <Tabs value={tab} onValueChange={(t) => setParams(t === "try" ? {} : { tab: t }, { replace: true })}>
          <TabsList>{TABS.map(([t, label]) => <TabsTrigger key={t} value={t}>{label}</TabsTrigger>)}</TabsList>
          <TabsContent value="try"><TryPanel c={c} /></TabsContent>
          <TabsContent value="quality"><QualityPanel c={c} /></TabsContent>
          <TabsContent value="log"><LogTable collectionId={c.collection_id} /></TabsContent>
        </Tabs>
      )}
      {editing && <CollectionDialog saved={c} onClose={() => setEditing(false)} />}
      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={`Remove ${c.name}?`}
        description="Nobody can search it any more, and its test questions are deleted. The documents in the store stay."
        confirmLabel="Remove it"
        destructive
        loading={remove.isPending}
        onConfirm={() => remove.mutateAsync(undefined)}
      />
    </Page>
  );
}
