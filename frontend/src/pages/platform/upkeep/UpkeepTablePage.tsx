import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ArrowUpCircle, History, Ruler } from "lucide-react";
import { useParams } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatBytes, formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { MetricStrip } from "@/components/ui/metric-strip";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { useCan } from "../api";
import { JobBadge } from "../components/badges";
import { ModuleScreen } from "../components/ModuleScreen";
import { jobLabel } from "../labels";
import { UPKEEP_TEXT, HEALTH, NOT_MEASURED, useUpkeepTable, type RunKind, type UpkeepTableDetail } from "./api";
import { ColdPanel } from "./ColdPanel";
import { HistoryPanel } from "./HistoryPanel";
import { RetentionPanel } from "./RetentionPanel";
import { UpkeepSettingsForm } from "./UpkeepSettingsForm";
import { WastePanel } from "./WastePanel";

type HistoryRow = UpkeepTableDetail["history"][number];

/** The numbers a job reported, in words. Unknown fields are left out rather than guessed at. */
function outcome(kind: string, result: Record<string, unknown>): string {
  const n = (key: string) => (typeof result[key] === "number" ? (result[key] as number) : undefined);
  const some = (key: string) => (n(key) ?? 0) > 0;
  if (kind === "cold" || kind === "cold_preview")
    return [`${formatNumber(n("files") ?? 0)} files, ${formatBytes(n("bytes") ?? 0)}${kind === "cold" ? " moved" : " are old enough"}`, result.more === true && "the next run continues"].filter(Boolean).join(", ");
  const merge = n("merged_files") !== undefined;
  return [
    some("merged_files") && `${formatNumber(n("merged_files"))} files merged into ${formatNumber(n("into_files"))}`,
    some("converted_delete_files") && `${formatNumber(n("converted_delete_files"))} delete files replaced`,
    some("dropped_delete_files") && `${formatNumber(n("dropped_delete_files"))} delete files no longer needed`,
    some("frozen_files") && `${formatNumber(n("frozen_files"))} files (${formatBytes(n("frozen_bytes"))}) left alone, because rewriting them in their storage class costs extra`,
    some("merged_manifests") && `${formatNumber(n("merged_manifests"))} file lists merged`,
    merge && !["merged_files", "converted_delete_files", "dropped_delete_files", "merged_manifests"].some(some) && "nothing needed merging",
    n("files_removed") !== undefined && `${formatNumber(n("files_removed"))} files removed`,
    n("bytes_freed") !== undefined && `${formatBytes(n("bytes_freed"))} freed`,
    n("snapshots_removed") !== undefined && `${formatNumber(n("snapshots_removed"))} versions removed`,
    n("versions_added") !== undefined && `${formatNumber(n("versions_added"))} versions added from ${formatNumber(n("changes"))} changes`,
    n("rows") !== undefined && `${formatNumber(n("rows"))} rows too old`,
    n("unused_bytes") !== undefined && `${formatBytes(n("unused_bytes"))} unused`,
    result.more === true && "the next run continues",
    ...(Array.isArray(result.notes) ? result.notes.filter((v): v is string => typeof v === "string") : []),
  ].filter(Boolean).join(", ");
}

const historyColumns: DataTableColumn<HistoryRow>[] = [
  { id: "kind", header: "Job", mobile: "primary", cell: (h) => <span className="font-medium">{jobLabel(h.kind)}</span> },
  { id: "status", header: "Status", width: "120px", mobile: "status", cell: (h) => <JobBadge status={h.status} /> },
  { id: "result", header: "Result", cell: (h) => (h.status === "failed" && h.error) || outcome(h.kind, h.result) || <span className="text-faint">—</span> },
  { id: "finished", header: "Finished", width: "120px", cell: (h) => <RelativeTime date={h.finished_at} fallback="Not yet" className="text-muted-foreground" /> },
];

interface Job { kind: RunKind; label: string; what: string; confirm?: { title: string; description: string; confirmLabel: string } }

function jobsFor(t: UpkeepTableDetail): Job[] {
  const days = t.settings?.keep_days ?? 5;
  const keep = t.settings?.keep_snapshots ?? 20;
  const most = t.settings?.max_snapshots ?? 2000;
  const nessie = t.catalog === "Nessie";
  const limit = !nessie && most > 0 ? ` Of a table with more than ${formatNumber(most)} versions, younger ones go too, until that many are left.` : "";
  const onNessie = nessie ? " This includes Nessie commits: what only an old commit shows can no longer be read. Whatever a branch or a tag shows stays. Files that no version uses are removed too, once they are 3 days old." : "";
  const jobs: Job[] = [
    { kind: "measure", label: "Measure", what: "Reads the table's metadata and updates the numbers above." },
    { kind: "compact", label: "Merge small files", what: `Rewrites small files into larger ones${t.settings?.sort_by?.length ? `, sorted by ${t.settings.sort_by.join(", ")}` : ""}. The rows stay the same.` },
    { kind: "waste", label: "Count files", what: "Lists the files in the table's folder to find out what old versions and unused files take up." },
    {
      kind: "expire",
      label: "Remove old versions",
      what: `Deletes versions older than ${days} days, except the newest ${keep}.${limit}${onNessie}`,
      confirm: {
        title: `Remove old versions of ${t.table_ref}?`,
        description: `Versions older than ${days} days are deleted, except the newest ${keep}.${limit}${onNessie} Queries can no longer go back to them. This cannot be undone.`,
        confirmLabel: "Remove them",
      },
    },
    {
      kind: "remove_orphans",
      label: "Remove unused files",
      what: "Deletes files in the table's folder that no version uses and that are older than 3 days.",
      confirm: {
        title: `Remove unused files of ${t.table_ref}?`,
        description: "Files in this table's folder that are older than 3 days and that no version uses are deleted from storage. If something else keeps files in the same folder, they are deleted too. This cannot be undone.",
        confirmLabel: "Remove them",
      },
    },
  ];
  return jobs.filter((job) => !t.refused[job.kind]);
}

/** Jobs that this catalog does not need or allow, each reason once. */
function RefusedJobs({ refused }: { refused: UpkeepTableDetail["refused"] }) {
  const reasons = [...new Set(Object.values(refused))];
  if (!reasons.length) return null;
  return (
    <ul className="mt-3 space-y-1 border-t border-border-subtle pt-3 text-xs text-muted-foreground">
      {reasons.map((reason) => <li key={reason}>{reason}.</li>)}
    </ul>
  );
}

const UPGRADE = (ref: string): Job => ({
  kind: "upgrade_v3",
  label: "Upgrade to Iceberg v3",
  what: "",
  confirm: {
    title: `Upgrade ${ref} to Iceberg v3?`,
    description: "The table's format changes for good and cannot go back to v2. Query engines that do not read Iceberg v3 can no longer open this table. Check every engine that uses it first.",
    confirmLabel: "Upgrade for good",
  },
});

function offText(t: UpkeepTableDetail): string {
  if (t.settings?.enabled) return "The jobs above run by themselves when they are due.";
  if (!t.settings && t.guard_snapshots > 0)
    return `Off. Only when the table has more than ${formatNumber(t.guard_snapshots)} versions, the oldest are removed, because they slow down every commit.`;
  return "Off: none of the jobs above runs on this table by itself.";
}

function TableContent({ tableRef }: { tableRef: string }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const query = useUpkeepTable(tableRef);
  const [asking, setAsking] = useState<Job | null>(null);
  const t = query.data;

  const run = useMutation({
    mutationFn: (job: Job) =>
      api.post(`/upkeep/tables/${encodeURIComponent(tableRef)}/run`, { kind: job.kind, confirm: job.kind === "upgrade_v3" }),
    onSuccess: (_, job) => {
      queryClient.invalidateQueries({ queryKey: ["platform", "upkeep"] });
      notify.success(`${job.label}: the job is waiting to start`);
    },
    onError: (err) => notify.error("The job was not started", { description: formatApiDetail(err) }),
  });

  if (loadFailed(query))
    return <DetailLoadError error={query.error} what="Table" backTo="/upkeep" backLabel="Back to upkeep" onRetry={() => query.refetch()} />;
  if (!t) return <Skeleton className="h-64 w-full" />;

  return (
    <>
      <StaleNotice queries={[query]} />
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-ui text-muted-foreground">
        <StatusBadge {...(t.health ? HEALTH[t.health] : NOT_MEASURED)} />
        <span>Measured <RelativeTime date={t.measured_at} fallback="never" /></span>
        {t.reasons.length > 0 && <span>{t.reasons.join(". ")}</span>}
      </div>
      <MetricStrip
        aria-label="Table size"
        metrics={[
          { id: "rows", label: "Rows", value: formatNumber(t.row_count) },
          { id: "size", label: "Size", value: formatBytes(t.total_bytes) },
          { id: "files", label: "Data files", value: formatNumber(t.data_files), hint: t.small_files ? `${formatNumber(t.small_files)} small` : undefined },
          { id: "deletes", label: "Delete files", value: formatNumber(t.delete_files) },
          { id: "snapshots", label: "Snapshots", value: formatNumber(t.snapshots) },
          { id: "format", label: "Iceberg format", value: t.format_version ? `v${t.format_version}` : "—" },
        ]}
      />
      <WastePanel table={t} />
      {canWrite && (
        <Section variant="panel" title="Run a job now" description="A job starts as soon as no other one works on this table.">
          <ul className="divide-y divide-border-subtle">
            {jobsFor(t).map((job) => (
              <li key={job.kind} className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3 first:pt-0 last:pb-0">
                <span className="min-w-0 flex-1 basis-56 text-ui text-muted-foreground">{job.what}</span>
                <Button size="sm" variant="outline" disabled={run.isPending} onClick={() => (job.confirm ? setAsking(job) : run.mutate(job))}>
                  {job.kind === "measure" && <Ruler />}
                  {job.label}
                </Button>
              </li>
            ))}
            {t.format_version !== null && t.format_version < 3 && !t.refused.upgrade_v3 && (
              <li className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 pt-3">
                <span className="min-w-0 flex-1 basis-56 text-ui text-muted-foreground">
                  Changes the table's format. It cannot be undone, and not every query engine reads v3.
                </span>
                <Button size="sm" variant="outline" disabled={run.isPending} onClick={() => setAsking(UPGRADE(t.table_ref))}>
                  <ArrowUpCircle />
                  Upgrade to Iceberg v3
                </Button>
              </li>
            )}
          </ul>
          <RefusedJobs refused={t.refused} />
        </Section>
      )}
      {canWrite && (
        <Section variant="panel" title="Automatic upkeep" description={offText(t)}>
          <UpkeepSettingsForm key={JSON.stringify(t.settings)} tableRef={t.table_ref} settings={t.settings} columns={t.columns} proposal={t.sort_proposal} limited={t.catalog !== "Nessie"} />
        </Section>
      )}
      <HistoryPanel tableRef={t.table_ref} />
      <RetentionPanel tableRef={t.table_ref} />
      <ColdPanel tableRef={t.table_ref} />
      <Section title="Jobs">
        <DataTable
          caption="Jobs on this table"
          data={t.history}
          columns={historyColumns}
          rowKey={(h) => h.job_id}
          empty={<EmptyState variant="plain" size="sm" icon={<History />} title="No job ran on this table yet" description="Measure it to see how it is doing." />}
        />
      </Section>
      <ConfirmDialog
        open={!!asking}
        onOpenChange={(open) => !open && setAsking(null)}
        title={asking?.confirm?.title}
        description={asking?.confirm?.description}
        confirmLabel={asking?.confirm?.confirmLabel}
        confirmText={asking?.kind === "upgrade_v3" ? t.table_ref : undefined}
        loading={run.isPending}
        onConfirm={() => (asking ? run.mutateAsync(asking) : undefined)}
      />
    </>
  );
}

export function UpkeepTablePage() {
  const { tableRef = "" } = useParams<{ tableRef: string }>();
  return (
    <ModuleScreen {...UPKEEP_TEXT} title={<span className="break-all">{tableRef}</span>} back={{ to: "/upkeep", label: "Upkeep" }}>
      <TableContent tableRef={tableRef} />
    </ModuleScreen>
  );
}
