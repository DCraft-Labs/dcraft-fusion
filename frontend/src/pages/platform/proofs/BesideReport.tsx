import { formatNumber } from "@/lib/utils";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { InlineAlert } from "@/components/ui/inline-alert";
import type { Beside, BesideColumn, RunDetail } from "./api";
import { conclusion, factsOf, sideColumn } from "./report";

const mono = (text: string) => <span className="break-all font-mono text-xs">{text || "—"}</span>;

function Side({ type, wrong, note }: { type: string; wrong: number; note: string }) {
  return (
    <div className="space-y-0.5">
      {mono(type)}
      {wrong > 0 && <span className="block text-xs text-destructive">{formatNumber(wrong)} different</span>}
      {note && <span className="block whitespace-normal text-xs text-muted-foreground">{note}</span>}
    </div>
  );
}

/** What each of the two copies has wrong, compared with the source. */
export function BesideReport({ run, beside: b }: { run: RunDetail; beside: Beside }) {
  const theirs = b.name || "Other tool";
  const end = conclusion(run, b);
  if (!b.other) return <InlineAlert tone="error" title={`The table of ${theirs} could not be compared`}>{b.reason}</InlineAlert>;
  const facts = factsOf(run, b);
  const factColumns: DataTableColumn<(typeof facts)[number]>[] = [
    { id: "what", header: "Compared with the source", mobile: "primary", cell: (f) => f.label },
    { id: "ours", header: "This copy", width: "30%", cell: (f) => f.ours },
    { id: "theirs", header: theirs, width: "30%", cell: (f) => f.theirs },
  ];
  const columns: DataTableColumn<BesideColumn>[] = [
    { id: "column", header: "Column", mobile: "primary", cell: (c) => mono(c.column) },
    { id: "source", header: "Type in the source", cell: (c) => mono(c.source) },
    { id: "ours", header: "This copy", cell: (c) => <Side {...sideColumn(c, "ours")} /> },
    { id: "theirs", header: theirs, cell: (c) => <Side {...sideColumn(c, "theirs")} /> },
  ];
  return (
    <div className="space-y-4">
      <InlineAlert tone={end.tone} title={end.title}>{end.body}</InlineAlert>
      <DataTable caption="Rows of both copies" data={facts} columns={factColumns} rowKey={(f) => f.label} />
      <DataTable caption="Columns of both copies" data={b.columns} columns={columns} rowKey={(c) => c.column} />
    </div>
  );
}
