import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Download, FileCheck2 } from "lucide-react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { get, useCan } from "../api";
import { TagBadge } from "../components/badges";
import { downloadFile } from "../components/download";
import { sentence, TAGS } from "../labels";
import type { Tag } from "../types";
import { HOW, type TableDetail, type TargetColumn, type Version } from "./api";
import { OwnerDialog } from "./OwnerDialog";
import { formatExact } from "@/lib/relative";

const when = formatExact;
const asTag = (t: string): Tag => (TAGS as string[]).includes(t) ? (t as Tag) : "none";

const columns = (steps: TableDetail["steps"]): DataTableColumn<TargetColumn>[] => [
  { id: "name", header: "Column", mobile: "primary", cell: (c) => <span className="break-all font-mono text-xs font-medium">{c.name}</span> },
  { id: "type", header: "Type", hideBelow: "lg", cell: (c) => c.type ?? <span className="text-faint">Not known</span> },
  {
    id: "from",
    header: "Comes from",
    cell: (c) =>
      c.from.length ? (
        <span className="break-all">{c.from.map((f) => `${f.column} (${HOW[f.how] ?? f.how})`).join(", ")}</span>
      ) : (
        <span className="text-muted-foreground">{c.sure ? "Made by a step, or emptied by a mask" : "Not known"}</span>
      ),
  },
  { id: "steps", header: "Steps", cell: (c) => c.steps.map((n) => `${n}. ${sentence(steps[n - 1]?.type ?? "step")}`).join(", ") },
  { id: "sure", header: "Sure", cell: (c) => (c.sure ? "Yes" : <span title={c.why}>Not sure{c.why && `: ${c.why}`}</span>) },
  { id: "tags", header: "Tags", cell: (c) => <span className="flex flex-wrap gap-1.5">{c.tags.map((t) => <TagBadge key={t} tag={asTag(t)} />)}</span> },
];

export function LineageTablePage() {
  const { streamId = "" } = useParams<{ streamId: string }>();
  const [params] = useSearchParams();
  const at = params.get("at") ?? undefined;
  const canWrite = useCan("platform:write");
  const [naming, setNaming] = useState<string | null>(null);
  const table = useQuery({
    queryKey: ["platform", "lineage", "table", streamId, at ?? "now"],
    queryFn: () => get<TableDetail>(`/lineage/tables/${streamId}`, { at }),
    retry: false,
  });
  const versions = useQuery({
    queryKey: ["platform", "lineage", "versions", streamId],
    queryFn: () => get<Version[]>(`/lineage/tables/${streamId}/versions`),
  });
  const t = table.data;

  return (
    <Page>
      <PageHeader
        title={t?.targets[0]?.table_ref ?? "Lineage"}
        back={{ to: "/lineage", label: "Lineage" }}
        meta={t && <span className="text-ui text-muted-foreground">{t.source.name} ({t.source.table}) → {t.destination.name} · connection <Link to={`/connections/${t.connection_id}`} className="hover:underline">{t.connection.name}</Link></span>}
        actions={t && <Button asChild variant="outline"><Link to={`/contracts/${streamId}`}><FileCheck2 />Data contract</Link></Button>}
        secondaryActions={[{ label: "Export CSV", icon: <Download />, onSelect: () => downloadFile("/lineage/export", "lineage.csv", { format: "csv", stream_id: streamId, at }) }]}
      />
      {at && <InlineAlert tone="info">Showing how it was on {when(at)}. Tags are those of today.</InlineAlert>}
      {table.isError && <InlineAlert tone="error">{formatApiDetail(table.error)}</InlineAlert>}
      {table.isLoading && <Skeleton className="h-40" />}
      {t?.notes.map((n) => <InlineAlert key={n} tone="neutral">{n}</InlineAlert>)}
      {t?.targets.map((target) => {
        const owner = t.owners[target.table_ref] ?? null;
        return (
          <Section
            key={target.table_ref}
            title={target.table_ref}
            description={`Responsible: ${owner ? owner.name + (owner.active ? "" : " (no active account)") : "nobody"}`}
            actions={canWrite && !at && <Button size="sm" variant="ghost" onClick={() => setNaming(target.table_ref)}>Name a person</Button>}
          >
            <DataTable caption={`Columns of ${target.table_ref}`} data={target.columns} columns={columns(t.steps)} rowKey={(c) => c.name} />
          </Section>
        );
      })}
      <Section title="How it changed">
        {versions.isError && <InlineAlert tone="error">{formatApiDetail(versions.error)}</InlineAlert>}
        <ul className="space-y-2 text-ui">
          {versions.data?.map((v) => (
            <li key={v.version_id}>
              <span className="font-medium">{when(v.valid_from)}</span>
              {v.valid_to && <span className="text-muted-foreground"> to {when(v.valid_to)}</span>}
              {v.changes.length > 0 && <ul className="ml-4 list-disc">{v.changes.map((c) => <li key={c} className="break-all">{c}</li>)}</ul>}
            </li>
          ))}
          {versions.data?.length === 0 && <li className="text-muted-foreground">Nothing is recorded yet.</li>}
        </ul>
      </Section>
      {naming && <OwnerDialog tableRef={naming} owner={t?.owners[naming] ?? null} onClose={() => setNaming(null)} />}
    </Page>
  );
}
