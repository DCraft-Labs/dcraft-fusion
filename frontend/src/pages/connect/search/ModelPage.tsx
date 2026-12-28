import { useState } from "react";
import { Link, useParams } from "react-router-dom";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { useCan } from "@/pages/platform/api";
import { JobBadge } from "@/pages/platform/components/badges";
import { ModelDialog } from "./ModelDialog";
import { ReloadList } from "./ReloadList";
import { FORMS, post, useModel, useSend, type ModelChange, type Quality, type StoreModel } from "./api";

type Counted = StoreModel["tables"][number];
type Measured = StoreModel["measured"][number];

const none = <span className="text-faint">—</span>;
const countColumns: DataTableColumn<Counted>[] = [
  { id: "table", header: "Table", mobile: "primary", cell: (t) => <span className="break-all font-mono text-xs">{t.dest_schema}.{t.dest_table}</span> },
  { id: "status", header: "Compared", mobile: "status", cell: (t) => (t.last ? <span className="flex flex-wrap items-center gap-2"><JobBadge status={t.last.status} /><RelativeTime date={t.last.finished_at ?? t.last.created_at} />{t.last.error && <span className="basis-full whitespace-normal text-xs text-muted-foreground">{t.last.error}</span>}</span> : "Never") },
  { id: "now", header: "Documents in use", numeric: true, cell: (t) => (t.last?.result.now ? formatNumber(t.last.result.now.documents) : none) },
  { id: "next", header: "In the other copy", numeric: true, cell: (t) => (t.last?.result.next ? formatNumber(t.last.result.next.documents) : none) },
  { id: "missing", header: "Missing", numeric: true, cell: (t) => (t.last?.result.difference ? formatNumber(t.last.result.difference.missing) : none) },
  { id: "rights", header: "Other rights", numeric: true, cell: (t) => (t.last?.result.difference ? formatNumber(t.last.result.difference.rights) : none) },
  { id: "ids", header: "Examples", hideBelow: "xl", cell: (t) => <span className="whitespace-normal break-all font-mono text-xs">{t.last?.result.difference?.ids?.slice(0, 5).join(", ")}</span> },
];

const answered = (q: Quality | undefined) => (q ? `${formatNumber(q.found)} of ${formatNumber(q.questions)}` : none);
const rank = (q: Quality | undefined) => (q ? q.mean_reciprocal_rank.toFixed(2) : none);
const measuredColumns: DataTableColumn<Measured>[] = [
  { id: "name", header: "Collection", mobile: "primary", cell: (m) => <Link className="font-medium hover:underline" to={`/ai-search/${m.collection_id}?tab=quality`}>{m.name}</Link> },
  { id: "status", header: "Asked", mobile: "status", cell: (m) => (m.last ? <span className="flex flex-wrap items-center gap-2"><JobBadge status={m.last.status} /><RelativeTime date={m.last.finished_at ?? m.last.created_at} />{m.last.error && <span className="basis-full whitespace-normal text-xs text-muted-foreground">{m.last.error}</span>}</span> : "Never") },
  { id: "now", header: "Answered now", numeric: true, cell: (m) => answered(m.last?.result.now) },
  { id: "next", header: "In the other copy", numeric: true, cell: (m) => answered(m.last?.result.next) },
  { id: "place", header: "Place now", numeric: true, cell: (m) => rank(m.last?.result.now) },
  { id: "place_next", header: "Place there", numeric: true, cell: (m) => rank(m.last?.result.next) },
];

const pastColumns: DataTableColumn<ModelChange>[] = [
  { id: "what", header: "Change", mobile: "primary", cell: (c) => `${c.old_model} to ${c.new_model}` },
  { id: "end", header: "Outcome", mobile: "status", cell: (c) => (c.switched_at ? "In use since then" : "Given up") },
  { id: "started", header: "Started", cell: (c) => <RelativeTime date={c.created_at} /> },
  { id: "ended", header: "Ended", cell: (c) => <RelativeTime date={c.ended_at} /> },
];

function Change({ store, change }: { store: StoreModel; change: ModelChange }) {
  const canChange = useCan("destinations:update");
  const [asking, setAsking] = useState<"switch" | "end" | null>(null);
  const url = `/search/models/${store.destination_id}`;
  const compare = useSend(() => post(`${url}/compare`), undefined, "Comparing was not started");
  const again = useSend(() => post(`${url}/reload`), "The tables will be loaded again", "The tables were not loaded again");
  const move = useSend((step: "switch" | "end") => post(`${url}/${step}`, step === "switch" ? { anyway: store.against.length > 0 } : undefined), "Done. The search follows within half a minute", "That did not work");
  const switched = !!change.switched_at;
  const searched = switched ? change.new_model : change.old_model;
  const other = switched ? change.old_model : change.new_model;
  const open = store.against.length > 0;

  return (
    <>
      <InlineAlert tone={switched ? "info" : open ? "info" : "success"} title={switched ? `Searches use ${searched}. The old copy is still kept up to date` : open ? `The copy for ${other} is being filled. Searches still use ${searched}` : `The copy for ${other} is complete`}>
        {!switched && open ? (
          <ul className="list-inside list-disc">{store.against.map((line) => <li key={line}>{line}</li>)}</ul>
        ) : switched ? "You can go back at once. End the change to remove the old copy and stop paying for both." : "The test questions are answered at least as well. You can switch."}
      </InlineAlert>
      {store.reload?.status === "failed" && <InlineAlert tone="error" title="The tables were not loaded again">{store.reload.error}</InlineAlert>}
      <Section
        variant="panel"
        title={`From ${change.old_model} to ${change.new_model}`}
        description={<>Started <RelativeTime date={change.created_at} />. {change.reloaded_at ? <>The tables were asked for again <RelativeTime date={change.reloaded_at} />.</> : "The tables are loaded again about three minutes after the start, when every writer has the new settings."}</>}
        actions={canChange && <Button size="sm" variant="outline" loading={compare.isPending} onClick={() => compare.mutate(undefined)}>Compare the copies</Button>}
      >
        <div className="space-y-4">
          <div className="text-ui text-muted-foreground">Connections that are loaded again:<ReloadList connections={change.connections} /></div>
          <DataTable variant="bare" caption="Both copies compared" data={store.tables} columns={countColumns} rowKey={(t) => `${t.dest_schema}.${t.dest_table}`} />
          {store.measured.length > 0 ? (
            <div className="space-y-2">
              <p className="text-ui text-muted-foreground">Test questions, asked in both copies when the second one is complete. Place is 1 when the right document always comes first, and 0 when it is never found.</p>
              <DataTable variant="bare" caption="Test questions in both copies" data={store.measured} columns={measuredColumns} rowKey={(m) => m.collection_id} />
            </div>
          ) : !switched && <InlineAlert tone="warning">No collection of this store has test questions, so nobody knows whether the answers get worse. Add some on the Quality tab of a collection.</InlineAlert>}
          {change.switch_itself && !switched && <p className="text-ui">The search switches by itself when both tables above show nothing against it.</p>}
          {canChange && (
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant={open && !switched ? "outline" : "default"} onClick={() => setAsking("switch")}>{switched ? `Go back to ${other}` : `Switch to ${other}`}</Button>
              {!switched && <Button size="sm" variant="outline" loading={again.isPending} onClick={() => again.mutate(undefined)}>Load the tables again</Button>}
              <Button size="sm" variant="outline" onClick={() => setAsking("end")}>{switched ? "End and remove the old copy" : "Give up the change"}</Button>
            </div>
          )}
        </div>
      </Section>
      <ConfirmDialog
        open={!!asking}
        onOpenChange={(o) => !o && setAsking(null)}
        title={asking === "end" ? `Remove the copy for ${other}?` : `Search with ${other}?`}
        description={asking === "end" ? "It is no longer written, and removed after about ten minutes. To use this model again, everything must be loaded again." : "Every search uses it within half a minute. The other copy is still kept up to date, so you can go back."}
        confirmLabel={asking === "end" ? "Remove it" : open ? "Switch anyway" : "Switch"}
        destructive={asking === "end" || open}
        loading={move.isPending}
        onConfirm={() => (asking ? move.mutateAsync(asking) : undefined)}
      >
        {asking === "switch" && open && (
          <InlineAlert tone="warning" title="Something speaks against the other copy">
            People may not find everything, or find it later. Rights are applied in it too.
            <ul className="mt-1 list-inside list-disc">{store.against.map((line) => <li key={line}>{line}</li>)}</ul>
          </InlineAlert>
        )}
      </ConfirmDialog>
    </>
  );
}

export function ModelPage() {
  const { id = "" } = useParams();
  const canChange = useCan("destinations:update");
  const query = useModel(id);
  const [starting, setStarting] = useState(false);
  const store = query.data;
  if (loadFailed(query)) return <DetailLoadError error={query.error} what="Vector store" backTo="/ai-search?tab=models" backLabel="Back to the models" onRetry={() => query.refetch()} />;
  if (!store) return <Page><Skeleton className="h-64 w-full" /></Page>;
  const now = store.current;
  return (
    <Page>
      <PageHeader
        title={`Model of ${store.destination_name}`}
        back={{ to: "/ai-search?tab=models", label: "AI search" }}
        description="Every copy holds vectors of one model, and a search uses one copy. Models are never mixed."
        actions={canChange && !store.change && <Button disabled={store.would_reload.length === 0} onClick={() => setStarting(true)}>Change the model or index</Button>}
      />
      <StaleNotice queries={[query]} />
      {!store.change && store.would_reload.length === 0 && <InlineAlert tone="info">To change the model or the index, a running connection must write into this store: it fills the second copy.</InlineAlert>}
      {store.change && <Change store={store} change={store.change} />}
      <Section variant="panel" title="In use now">
        <KeyValue
          items={[
            { label: "Model", value: String(now.embed_model ?? "") },
            { label: "Dimensions", value: String(now.embed_dimensions ?? "") },
            { label: "Distance", value: String(now.metric ?? "cosine") },
            { label: "Embedding server", value: String(now.embed_url ?? ""), mono: true },
            { label: "Region of the server", value: String(now.embed_region ?? "") },
            { label: "Characters per piece", value: String(now.piece_size ?? 1500) },
            { label: "Word forms", value: FORMS[String(now.word_forms ?? "")] ?? "" },
          ]}
        />
      </Section>
      {store.past.length > 0 && <Section title="Earlier changes"><DataTable caption="Earlier changes" data={store.past} columns={pastColumns} rowKey={(c) => c.change_id} /></Section>}
      {starting && <ModelDialog store={store} onClose={() => setStarting(false)} />}
    </Page>
  );
}
