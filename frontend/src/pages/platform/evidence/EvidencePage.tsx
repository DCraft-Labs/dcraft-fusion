import { useState } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { format } from "date-fns";
import { ScrollText, ShieldCheck } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { KeyValue } from "@/components/ui/key-value";
import { Page } from "@/components/ui/page";
import { PageHeader } from "@/components/ui/page-header";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Drawer } from "@/pages/connections/detail/Drawer";
import { get } from "../api";
import { Answer, type AnswerText } from "../components/Answer";
import { Subject } from "../components/Subject";
import { count, jobLabel, sentence } from "../labels";
import { LedgerCopy } from "../privacy/LedgerCopy";
import { formatExact } from "@/lib/relative";

interface Entry {
  seq: number;
  at: string;
  actor: string;
  kind: string;
  subject: string;
  body: Record<string, unknown>;
  prev_hash: string;
  hash: string;
}
interface Check {
  ok: boolean;
  entries: number;
  first_bad_seq: number | null;
  /** The database keeps the application's login from changing the ledger. */
  separate_owner: boolean;
  /** Its hash is copied to a bucket, and the last copy worked. */
  outside_copy: boolean;
}

const PAGE = 100;
const ALL = "all";
const KIND_LABEL: Record<string, string> = {
  module_change: "Module switched or set",
  policy_change: "Rule changed",
  tag_change: "Column tagged",
  table_rule_change: "Table settings changed",
  agent_change: "Agent changed",
  upkeep_run: "Upkeep asked for",
  erasure: "Erasure",
  erase_again: "Everyone erased again",
  ledger_copy: "Copy of the ledger's hash",
  privacy_intake: "Connected privacy system",
  privacy_place: "Place outside this product",
  hold: "Legal hold",
  query_decision: "Query or call blocked",
  finding_resolved: "Finding closed",
  residency_engines: "Engine regions changed",
  dead_letters: "Dead letters handled",
};
const kindLabel = (kind: string) => KIND_LABEL[kind] ?? (kind.startsWith("job.") ? `Job: ${jobLabel(kind.slice(4))}` : sentence(kind));

function checkAnswer(c: Check): AnswerText {
  if (!c.ok)
    return {
      tone: "error",
      title: `The ledger was changed after it was written, at entry ${c.first_bad_seq?.toLocaleString("en-US")}`,
      body: "Entries before it are intact. Do not rely on this one and later ones, and find out who can write to the database.",
    };
  if (c.entries === 0) return { tone: "neutral", title: "The ledger is empty" };
  const title = `${count(c.entries, "entry", "entries")}, none changed or missing`;
  const owner = c.separate_owner
    ? "In the database only an administrator can change entries, not this application."
    : "In the database this application's own login could change entries: the installation gives the ledger no owner of its own.";
  if (!c.outside_copy)
    return { tone: "warning", title: `${title}, as far as the ledger itself can tell`, body: `No working copy of its hash is kept outside, so somebody who rewrote or cut the whole ledger would not be noticed. ${owner}` };
  return { tone: "success", title, body: `Each entry was compared with the hash of the one before it. Compare with the copies below to see that nobody rewrote or cut all of it. ${owner}` };
}

const columns: DataTableColumn<Entry>[] = [
  { id: "seq", header: "No.", width: "80px", numeric: true, cell: (e) => e.seq },
  { id: "kind", header: "What", mobile: "primary", cell: (e) => <span className="font-medium">{kindLabel(e.kind)}</span> },
  { id: "subject", header: "About", cell: (e) => <span className="line-clamp-2 break-all font-mono text-xs">{e.subject}</span> },
  { id: "actor", header: "Who", cell: (e) => <Subject value={e.actor} /> },
  { id: "at", header: "When", width: "150px", cell: (e) => <span className="num text-muted-foreground">{format(new Date(e.at), "MMM d yyyy, HH:mm")}</span> },
];

export function EvidencePage() {
  const [kind, setKind] = useState(ALL);
  const [open, setOpen] = useState<Entry | null>(null);
  const query = useInfiniteQuery({
    queryKey: ["platform", "evidence", kind],
    queryFn: ({ pageParam }) =>
      get<Entry[]>("/platform/evidence", { limit: PAGE, before_seq: pageParam, kind: kind === ALL ? undefined : kind }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (page) => (page.length === PAGE ? page[page.length - 1].seq : undefined),
  });
  // Reads the whole ledger, so only when asked.
  const check = useQuery({ queryKey: ["platform", "evidence-check"], queryFn: () => get<Check>("/platform/evidence/verify"), enabled: false });
  const entries = query.data?.pages.flat();
  const filter = (
    <FilterField label="What">
      <Select value={kind} onValueChange={setKind}>
        <SelectTrigger aria-label="Kind of entry" className="w-full sm:w-56"><SelectValue /></SelectTrigger>
        <SelectContent>
          <SelectItem value={ALL}>Everything</SelectItem>
          {Object.entries(KIND_LABEL).map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}
        </SelectContent>
      </Select>
    </FilterField>
  );

  return (
    <Page>
      <PageHeader
        title="Evidence"
        description="Every change of a rule, a tag or a setting, and every erasure and blocked query, in the order it happened."
        actions={<Button variant="outline" loading={check.isFetching} onClick={() => check.refetch()}><ShieldCheck />Check the ledger</Button>}
      />
      <StaleNotice queries={[query]} />
      {check.isError && !check.isFetching ? (
        <Answer answer={{ tone: "error", title: "The ledger could not be checked", body: "This says nothing about its entries. Try again." }} />
      ) : (
        check.data && !check.isFetching && <Answer answer={checkAnswer(check.data)} />
      )}
      <LedgerCopy />
      <FilterBar filters={filter} activeCount={kind === ALL ? 0 : 1} onClear={() => setKind(ALL)} />
      <DataTable
        caption="Evidence ledger, newest first"
        data={entries}
        columns={columns}
        rowKey={(e) => String(e.seq)}
        onRowClick={setOpen}
        mobileFacts={4}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={
          <EmptyState
            variant="plain"
            icon={<ScrollText />}
            title={kind === ALL ? "Nothing was recorded yet" : "No entry of this kind"}
            description={kind === ALL ? "Switch on a module or add a rule, and it is written down here." : undefined}
            action={kind !== ALL && <Button size="sm" variant="outline" onClick={() => setKind(ALL)}>Show everything</Button>}
          />
        }
      />
      {query.hasNextPage && (
        <div className="flex justify-center">
          <Button variant="outline" loading={query.isFetchingNextPage} onClick={() => query.fetchNextPage()}>Show older entries</Button>
        </div>
      )}
      <Drawer open={!!open} onClose={() => setOpen(null)} title={open ? `Entry ${open.seq}` : ""} description={open ? kindLabel(open.kind) : undefined}>
        {open && (
          <>
            <KeyValue
              columns={1}
              items={[
                { label: "When", value: formatExact(open.at) },
                { label: "Who", value: <Subject value={open.actor} /> },
                { label: "About", value: open.subject, mono: true },
                { label: "Hash", value: open.hash, mono: true, copy: open.hash },
                { label: "Hash of the entry before", value: open.prev_hash, mono: true, copy: open.prev_hash },
              ]}
            />
            <CodeBlock code={open.body} language="json" title="Details" maxHeight="none" />
          </>
        )}
      </Drawer>
    </Page>
  );
}
