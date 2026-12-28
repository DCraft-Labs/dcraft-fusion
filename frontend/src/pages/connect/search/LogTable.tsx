import { useInfiniteQuery } from "@tanstack/react-query";
import { ScrollText } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { formatNumber } from "@/lib/utils";
import type { StatusKind } from "@/lib/status";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { get } from "@/pages/platform/api";
import { Subject } from "@/pages/platform/components/Subject";
import type { Asked } from "./api";

const OUTCOME: Record<Asked["outcome"], { kind: StatusKind; label: string }> = {
  answered: { kind: "healthy", label: "Answered" },
  refused: { kind: "paused", label: "Refused" },
  failed: { kind: "failed", label: "Failed" },
};
const PAGE = 50;

const columnsFor = (one: boolean): DataTableColumn<Asked>[] => [
  { id: "at", header: "Asked", width: "130px", cell: (q) => <RelativeTime date={q.asked_at} /> },
  {
    id: "who",
    header: "By",
    mobile: "primary",
    cell: (q) => (
      <span className="flex flex-col">
        {q.who.split(" > ").map((one) => <Subject key={one} value={one} />)}
        {q.on_behalf_of && <span className="text-xs text-muted-foreground">for <Subject value={q.on_behalf_of} /></span>}
      </span>
    ),
  },
  ...(one ? [] : [{ id: "collection", header: "Collection", cell: (q: Asked) => q.collection_name || <span className="text-faint">Removed</span> }]),
  { id: "outcome", header: "Outcome", width: "120px", mobile: "status", cell: (q) => <StatusBadge {...OUTCOME[q.outcome]} size="sm" /> },
  { id: "question", header: "Question", cell: (q) => (q.question ? <span className="line-clamp-2 whitespace-normal">{q.question}</span> : <span className="text-faint">Not kept</span>) },
  { id: "hits", header: "Hits", numeric: true, width: "80px", cell: (q) => formatNumber(q.hits) },
  { id: "held", header: "Held back", numeric: true, width: "100px", cell: (q) => formatNumber(q.held_back) },
  { id: "hidden", header: "Values hidden", numeric: true, width: "120px", hideBelow: "xl", cell: (q) => formatNumber(q.hidden_values) },
];

/** Who asked, newest first. Of one collection or of all. */
export function LogTable({ collectionId }: { collectionId?: string }) {
  const query = useInfiniteQuery({
    queryKey: ["ai-search", "log", collectionId ?? "all"],
    queryFn: ({ pageParam }) => get<Asked[]>("/search/queries", { collection_id: collectionId, before: pageParam, limit: PAGE }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => (last.length === PAGE ? last[last.length - 1].search_query_id : undefined),
  });
  return (
    <div className="space-y-3">
      <p className="text-ui text-muted-foreground">
        "Held back" counts pieces that the store returned and the second check took out, for example because a right had just been taken away. What the first filter leaves out is not counted: the store does not say how much that is.
      </p>
      <DataTable
        caption="Questions"
        data={query.data?.pages.flat()}
        columns={columnsFor(!!collectionId)}
        rowKey={(q) => String(q.search_query_id)}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={<EmptyState variant="plain" icon={<ScrollText />} title="No questions yet" description="Every question of a person or an agent is listed here some seconds after it was asked." />}
      />
      {query.hasNextPage && <div className="flex justify-center"><Button size="sm" variant="outline" loading={query.isFetchingNextPage} onClick={() => query.fetchNextPage()}>Show older ones</Button></div>}
    </div>
  );
}
