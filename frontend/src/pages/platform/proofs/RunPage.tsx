import { Download } from "lucide-react";
import { useParams } from "react-router-dom";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { DetailLoadError, StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { KeyValue } from "@/components/ui/key-value";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { loadFailed } from "@/lib/query-client";
import { useModules } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { ModuleScreen } from "../components/ModuleScreen";
import { PRIVACY_TEXT } from "../privacy/api";
import { BesideReport } from "./BesideReport";
import { useRun, type Result, type RunDetail, type Skipped } from "./api";
import { saveReport } from "./report";
import { kindName, what } from "./words";

function answer(r: RunDetail): AnswerText {
  const body = r.reason ? `${r.reason}.`.replace(/\.\.$/, ".") : undefined;
  switch (r.verdict) {
    case null: return { tone: "info", title: r.status === "queued" ? "It waits for a free worker" : "Both sides are being read" };
    case "same": return { tone: "success", title: r.options.recent ? "Yes, in the rows that were compared" : "Yes. Every row and every column is the same" };
    case "repaired": return { tone: "success", title: "It is now. Wrong rows were loaded again", body };
    case "partly": return { tone: "warning", title: "As far as it could be compared", body };
    case "uncertain": return { tone: "warning", title: "Not certain", body };
    case "differs": return { tone: "error", title: "No. The copy differs from its source", body };
    default: return { tone: "error", title: "It could not be compared", body };
  }
}

const skippedColumns: DataTableColumn<Skipped>[] = [
  { id: "column", header: "Column", mobile: "primary", width: "240px", cell: (c) => <span className="break-all font-mono text-xs">{c.column}</span> },
  { id: "reason", header: "Why", cell: (c) => <span className="whitespace-normal">{c.reason}</span> },
];

function Details({ result: r }: { result: Result }) {
  const wrong = Object.entries(r.columns_different ?? {}).sort((a, b) => b[1] - a[1]);
  return (
    <>
      <Section title="Rows" variant="panel">
        <KeyValue items={[
          { label: "In the source", value: formatNumber(r.source_rows) },
          { label: "In the copy", value: formatNumber(r.lake_rows) },
          { label: "Missing in the copy", value: formatNumber(r.missing) },
          { label: "Too many in the copy", value: formatNumber(r.extra) },
          { label: "With a different value", value: formatNumber(r.different) },
          { label: "There more than once", value: formatNumber(r.duplicates) },
          ...(r.unconfirmed > 0 ? [{ label: "Could not be confirmed", value: formatNumber(r.unconfirmed) }] : []),
          ...(r.suppressed_rows > 0 ? [{ label: "Left out, as the person was erased", value: formatNumber(r.suppressed_rows) }] : []),
          ...(r.repair ? [{ label: "Sent again", value: formatNumber(r.repair.sent) }, { label: "Still wrong", value: formatNumber(r.repair.left) }] : []),
          ...(wrong.length > 0 ? [{ label: "Columns with different values", value: wrong.map(([c, n]) => `${c} (${formatNumber(n)})`).join(", "), span: "full" as const }] : []),
          { label: "Compared columns", value: (r.columns_compared ?? []).join(", "), mono: true, span: "full" },
        ]} />
      </Section>
      {(r.columns_skipped?.length ?? 0) > 0 && (
        <Section title="Columns that were not compared">
          <DataTable caption="Columns that were not compared" data={r.columns_skipped} columns={skippedColumns} rowKey={(c) => c.column} />
        </Section>
      )}
      {(r.columns_rounded?.length ?? 0) > 0 && (
        <Section title="Columns that keep less than the source" description="They were compared as far as the type of the copy can hold them.">
          <DataTable caption="Columns that keep less" data={r.columns_rounded} columns={skippedColumns} rowKey={(c) => c.column} />
        </Section>
      )}
      {(r.notes?.length ?? 0) > 0 && (
        <Section title="Good to know"><ul className="list-disc space-y-1 pl-5 text-ui text-muted-foreground">{r.notes?.map((n) => <li key={n}>{n}</li>)}</ul></Section>
      )}
    </>
  );
}

export function RunPage() {
  const { id = "" } = useParams();
  const on = useModules().data?.find((m) => m.module === "privacy")?.enabled;
  return (
    <ModuleScreen {...PRIVACY_TEXT} title="Comparison" back={{ to: "/comparisons", label: "Comparisons" }}>
      {on && <Content id={id} />}
    </ModuleScreen>
  );
}

function Content({ id }: { id: string }) {
  const query = useRun(id);
  const r = query.data;
  if (loadFailed(query)) return <DetailLoadError error={query.error} what="Comparison" backTo="/comparisons" backLabel="Comparisons" onRetry={() => query.refetch()} />;
  if (!r) return <Skeleton className="h-64 w-full" />;
  return (
    <div className="space-y-6">
      <StaleNotice queries={[query]} />
      <p className="text-ui text-muted-foreground">Is the copy of <span className="break-all font-mono font-medium text-foreground">{r.table_ref}</span> right?</p>
      <Answer answer={answer(r)} />
      <KeyValue items={[
        { label: "Copy", value: r.copy_name ? `${kindName(r.copy_kind)}, ${r.copy_name}` : "The connection was removed" },
        { label: "Compared", value: what(r.options) },
        { label: "Finished", value: <RelativeTime date={r.finished_at} fallback="Not yet" /> },
      ]} />
      {r.options.recent && r.verdict && (
        <InlineAlert tone="info">Only rows with a new time were compared. Changes and deletes of older rows are not part of this result.</InlineAlert>
      )}
      {r.result?.beside && (
        <Section title="Beside the other tool" actions={<Button size="sm" variant="outline" onClick={() => saveReport(r)}><Download />Download report</Button>}>
          <BesideReport run={r} beside={r.result.beside} />
        </Section>
      )}
      {r.result && <Details result={r.result} />}
      {r.verdict && !r.result && r.verdict !== "failed" && <p className="text-ui text-muted-foreground">The details of this comparison were deleted after their time. The counts stay in the history.</p>}
    </div>
  );
}
