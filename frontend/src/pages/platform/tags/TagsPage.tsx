import { useState } from "react";
import { Tags } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { FilterBar } from "@/components/ui/filter-bar";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { useLakeTables, useTags } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { count } from "../labels";
import { tablesOf, type TableState } from "./columns";

function tagsAnswer(tables: TableState[]): AnswerText {
  if (tables.length === 0) return { tone: "neutral", title: "There are no lake tables yet" };
  const unchecked = tables.reduce((n, t) => n + (t.unchecked ?? 0), 0);
  const unknown = tables.filter((t) => t.unchecked === null).length;
  const suggested = tables.reduce((n, t) => n + t.suggested, 0);
  const parts = [
    unknown > 0 && `${count(unknown, "table")} ${unknown === 1 ? "was" : "were"} never measured, so not all columns are known.`,
    suggested > 0 && `${count(suggested, "suggestion")} ${suggested === 1 ? "waits" : "wait"} for a person to confirm.`,
    unchecked + unknown > 0 && "Rules treat a column that nobody checked as if it had to be protected.",
  ].filter(Boolean);
  if (unchecked === 0 && unknown === 0)
    return { tone: suggested > 0 ? "info" : "success", title: "Every known column has a tag", body: parts.join(" ") || undefined };
  return { tone: "warning", title: unchecked > 0 ? `${count(unchecked, "column")} ${unchecked === 1 ? "was" : "were"} never checked` : "Not every column is known", body: parts.join(" ") };
}

const columns: DataTableColumn<TableState>[] = [
  { id: "table", header: "Table", mobile: "primary", mono: true, sortable: true, sortValue: (t) => t.table_ref, cell: (t) => <span className="break-all font-medium">{t.table_ref}</span> },
  {
    id: "unchecked",
    header: "Not checked",
    numeric: true,
    width: "130px",
    sortable: true,
    sortValue: (t) => t.unchecked ?? Infinity,
    cell: (t) => (t.unchecked === null ? <span className="text-muted-foreground">Not known</span> : formatNumber(t.unchecked)),
  },
  { id: "suggested", header: "To confirm", numeric: true, width: "120px", sortable: true, sortValue: (t) => t.suggested, cell: (t) => formatNumber(t.suggested) },
  { id: "protected", header: "To protect", numeric: true, width: "120px", sortable: true, sortValue: (t) => t.protectedColumns, cell: (t) => formatNumber(t.protectedColumns) },
];

export function TagsPage() {
  const tables = useLakeTables();
  const tags = useTags();
  const [search, setSearch] = useState("");
  const failed = [tables, tags].filter(loadFailed);
  const all = tables.data && tags.data ? tablesOf(tables.data, tags.data) : undefined;
  const text = search.trim().toLowerCase();
  const shown = all?.filter((t) => t.table_ref.includes(text) || t.columns.some((c) => c.name.toLowerCase().includes(text)));
  const retry = () => failed.forEach((q) => q.refetch());

  return (
    <Page>
      <PageHeader title="Column tags" description="Say which columns hold personal, sensitive or financial data. Rules use these tags." />
      <StaleNotice queries={[tables, tags]} />
      {failed.length === 0 && <Answer answer={all && tagsAnswer(all)} />}
      <FilterBar search={{ value: search, onChange: setSearch, placeholder: "Search tables and columns" }} activeCount={text ? 1 : 0} onClear={() => setSearch("")} />
      <DataTable
        caption="Tables and how many of their columns were checked"
        data={shown}
        columns={columns}
        rowKey={(t) => t.table_ref}
        rowHref={(t) => `/column-tags/${encodeURIComponent(t.table_ref)}`}
        defaultSort={{ id: "unchecked", desc: true }}
        loading={failed.length === 0 && !all}
        error={failed.length > 0 ? failed[0].error ?? true : undefined}
        onRetry={retry}
        empty={
          text ? (
            <EmptyState variant="plain" icon={<Tags />} title="No table or column matches" action={<Button size="sm" variant="outline" onClick={() => setSearch("")}>Clear search</Button>} />
          ) : (
            <EmptyState variant="plain" icon={<Tags />} title="No lake tables yet" description="Tables appear here once a connection copies them into an Iceberg destination." />
          )
        }
      />
    </Page>
  );
}
