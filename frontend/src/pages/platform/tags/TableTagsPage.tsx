import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "react-router-dom";
import { CheckCheck, ScanSearch, Tags } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { isOpen, useCan, useJobs, useLakeTables, useModules, useTags } from "../api";
import { TagBadge } from "../components/badges";
import { TAGS, TAG_LABEL, count, sentence } from "../labels";
import type { Tag } from "../types";
import { LeftOutNote } from "../capture/LeftOutNote";
import { columnsOf, isProtective, type ColumnState } from "./columns";

const percent = (v: number | null) => (v === null ? "" : `, ${Math.round(v * 100)}% sure`);

function Origin({ column }: { column: ColumnState }) {
  if (column.tags.length === 0) return <span className="text-faint">Nobody</span>;
  return (
    <ul className="space-y-0.5">
      {column.tags.map((t) => (
        <li key={t.column_tag_id}>
          {t.confirmed ? "A person" : `The scan${percent(t.confidence)}`}
          {t.kind && <span className="text-muted-foreground"> ({sentence(t.kind)})</span>}
        </li>
      ))}
    </ul>
  );
}

export function TableTagsPage() {
  const { tableRef = "" } = useParams<{ tableRef: string }>();
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const modules = useModules();
  const tables = useLakeTables();
  const tags = useTags(tableRef);
  const accessOn = modules.data?.find((m) => m.module === "access")?.enabled;
  const [lowering, setLowering] = useState<ColumnState | null>(null);
  const [confirmingAll, setConfirmingAll] = useState(false);
  const table = tables.data?.find((t) => t.table_ref === tableRef);
  const failed = [tables, tags].filter(loadFailed);
  const columnsState = tables.data && tags.data ? columnsOf(table, tags.data) : undefined;
  const single = (columnsState ?? []).filter((c) => c.tags.length === 1 && !c.tags[0].confirmed);

  const save = useMutation({
    // One after another: each writes one entry to the ledger, and a failure stops the rest.
    mutationFn: async (choices: { column: ColumnState; tag: Tag }[]) => {
      for (const { column, tag } of choices) {
        const kind = column.tags.find((t) => t.tag === tag)?.kind ?? null;
        for (const spelling of new Set([column.name, ...column.tags.map((t) => t.column_name)]))
          await api.put("/platform/tags", { table_ref: tableRef, column_name: spelling, tag, kind });
      }
    },
    onError: (err) => notify.error("Not every tag was saved", { description: formatApiDetail(err) }),
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["platform"] }),
  });
  const choose = (column: ColumnState, tag: Tag) => {
    if (tag === "none" && column.tags.some((t) => isProtective(t.tag))) setLowering(column);
    else save.mutate([{ column, tag }]);
  };

  const columns: DataTableColumn<ColumnState>[] = [
    { id: "name", header: "Column", mobile: "primary", mono: true, sortable: true, sortValue: (c) => c.name, cell: (c) => <span className="break-all font-medium">{c.name}</span> },
    {
      id: "tag",
      header: "Tag",
      width: "220px",
      mobile: "status",
      sortable: true,
      sortValue: (c) => (c.tags.length === 0 ? 0 : c.tags.some((t) => !t.confirmed) ? 1 : 2),
      cell: (c) => (c.tags.length === 0 ? <TagBadge tag={null} /> : <span className="flex flex-wrap gap-1.5">{c.tags.map((t) => <TagBadge key={t.column_tag_id} tag={t.tag} suggested={!t.confirmed} />)}</span>),
    },
    { id: "by", header: "Decided by", cell: (c) => <Origin column={c} /> },
  ];

  return (
    <Page>
      <PageHeader
        title={tableRef}
        back={{ to: "/column-tags", label: "Column tags" }}
        actions={canWrite && single.length > 0 && <Button variant="outline" onClick={() => setConfirmingAll(true)}><CheckCheck />Confirm {count(single.length, "suggestion")}</Button>}
      />
      <StaleNotice queries={[tables, tags]} />
      {accessOn ? <ScanPanel tableRef={tableRef} toConfirm={tags.data?.some((t) => !t.confirmed) ?? false} /> : accessOn === false && (
        <InlineAlert tone="neutral">A scan can suggest tags. It belongs to the AI access module, which is switched off. <Link to="/ai-access" className="text-accent-text hover:underline">Open AI access</Link></InlineAlert>
      )}
      {tables.data && !table?.columns && (
        <InlineAlert tone="warning" title="Not all columns are known">
          This table was never measured, so only columns with a tag are listed. Measure it under Upkeep to see the rest.
        </InlineAlert>
      )}
      <LeftOutNote tableRef={tableRef} />
      <DataTable
        caption={`Columns of ${tableRef}`}
        data={columnsState}
        columns={columns}
        rowKey={(c) => c.name.toLowerCase()}
        defaultSort={{ id: "tag" }}
        loading={failed.length === 0 && !columnsState}
        error={failed.length > 0 ? failed[0].error ?? true : undefined}
        onRetry={() => failed.forEach((q) => q.refetch())}
        rowActions={canWrite ? (c) => (
          <Select value={c.tags.length === 1 && c.tags[0].confirmed ? c.tags[0].tag : ""} disabled={save.isPending} onValueChange={(v) => choose(c, v as Tag)}>
            <SelectTrigger aria-label={`Tag of ${c.name}`} className="w-44"><SelectValue placeholder={c.tags.length ? "Confirm or change" : "Choose a tag"} /></SelectTrigger>
            <SelectContent>{TAGS.map((t) => <SelectItem key={t} value={t}>{TAG_LABEL[t]}</SelectItem>)}</SelectContent>
          </Select>
        ) : undefined}
        empty={<EmptyState variant="plain" icon={<Tags />} title="No column is known yet" description="Measure this table under Upkeep, or scan it for personal data." action={<Button asChild size="sm" variant="outline"><Link to="/upkeep">Open upkeep</Link></Button>} />}
      />
      <ConfirmDialog
        open={!!lowering}
        onOpenChange={(open) => !open && setLowering(null)}
        title={`Nothing to protect in ${lowering?.name}?`}
        description="Rules that mask or block by tag stop covering this column, and its values can be read. Be sure that it holds no personal, sensitive or financial data."
        confirmLabel="Nothing to protect"
        loading={save.isPending}
        onConfirm={() => (lowering ? save.mutateAsync([{ column: lowering, tag: "none" }]) : undefined)}
      />
      <ConfirmDialog
        open={confirmingAll}
        onOpenChange={setConfirmingAll}
        title={`Confirm ${count(single.length, "suggestion")}?`}
        description="The scan looked at a sample only. Your confirmation counts as a person's decision, and later scans do not change it."
        confirmLabel="Confirm all"
        destructive={false}
        loading={save.isPending}
        onConfirm={() => save.mutateAsync(single.map((column) => ({ column, tag: column.tags[0].tag })))}
      >
        <ul className="max-h-60 space-y-1 overflow-auto text-ui">
          {single.map((c) => <li key={c.name} className="flex justify-between gap-3"><span className="break-all font-mono text-xs">{c.name}</span><span className="shrink-0">{TAG_LABEL[c.tags[0].tag]}</span></li>)}
        </ul>
      </ConfirmDialog>
    </Page>
  );
}

function ScanPanel({ tableRef, toConfirm }: { tableRef: string; toConfirm: boolean }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const jobs = useJobs("access", "scan_personal");
  const last = jobs.data?.find((j) => j.table_ref === tableRef);
  const running = !!last && isOpen(last);
  const start = useMutation({
    mutationFn: () => api.post("/access/scans", { table_ref: tableRef }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["platform", "jobs", "access"] }),
    onError: (err) => notify.error("The scan was not started", { description: formatApiDetail(err) }),
  });
  const text = loadFailed(jobs)
    ? "The state of earlier scans could not be loaded."
    : running
      ? "A scan is on its way. Suggestions appear here when it is done."
      : last?.status === "failed"
        ? `The last scan failed: ${last.error ?? "no reason was recorded"}`
        : last?.status === "succeeded"
          ? toConfirm ? "The last scan is done. A person still has to confirm what it suggests." : "The last scan is done."
          : "A scan reads a sample of the rows and suggests tags. It changes no data.";
  return (
    <InlineAlert
      tone={last?.status === "failed" ? "error" : "info"}
      action={
        <span className="flex flex-wrap gap-2">
          {running && <Button size="sm" variant="ghost" onClick={() => queryClient.invalidateQueries({ queryKey: ["platform", "tags"] })}>Look again</Button>}
          {canWrite && <Button size="sm" variant="outline" loading={start.isPending} disabled={running} onClick={() => start.mutate()}><ScanSearch />Scan for personal data</Button>}
        </span>
      }
    >
      {text}
    </InlineAlert>
  );
}
