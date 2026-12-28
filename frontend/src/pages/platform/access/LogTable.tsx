import { useState } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { format } from "date-fns";
import { Download, ScrollText } from "lucide-react";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { FilterBar, FilterField } from "@/components/ui/filter-bar";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { StatusBadge } from "@/components/ui/status-badge";
import { get } from "../api";
import { downloadFile } from "../components/download";
import { count, sentence } from "../labels";

interface Call {
  access_log_id: number;
  at: string;
  subject: string;
  subject_name: string | null;
  on_behalf_of: string | null;
  on_behalf_of_name: string | null;
  action: string;
  engine: string;
  target: string;
  tables: string[];
  decision: "allow" | "mask" | "filter" | "deny" | "lost";
  reason: string | null;
  policy: string | null;
  policy_name: string | null;
  hidden: number;
}

const PAGE = 100;
const RESULT: Record<Call["decision"], { kind: StatusKind; label: string }> = {
  allow: { kind: "neutral", label: "Allowed" },
  mask: { kind: "lagging", label: "Masked" },
  filter: { kind: "lagging", label: "Rows left out" },
  deny: { kind: "failed", label: "Blocked" },
  lost: { kind: "failed", label: "Gap in the log" },
};

const who = (name: string | null, subject: string) => name ?? subject;

const columns: DataTableColumn<Call>[] = [
  { id: "at", header: "When", width: "150px", cell: (c) => <span className="num text-muted-foreground">{format(new Date(c.at), "MMM d, HH:mm:ss")}</span> },
  {
    id: "who",
    header: "Who",
    mobile: "primary",
    cell: (c) => (
      <div className="whitespace-normal break-words" title={[c.subject, c.on_behalf_of].filter(Boolean).join(" for ")}>
        <span className="font-medium">{who(c.subject_name, c.subject)}</span>
        {c.on_behalf_of && <div className="text-xs text-muted-foreground">for {who(c.on_behalf_of_name, c.on_behalf_of)}</div>}
      </div>
    ),
  },
  {
    id: "what",
    header: "What",
    cell: (c) => (
      <div className="whitespace-normal break-all" title={c.tables.join("\n")}>
        {sentence(c.action)} {c.target && <span className="font-mono text-xs">{c.target}</span>}
        {c.tables.length > 0 && c.tables[0] !== c.target && <div className="font-mono text-xs text-muted-foreground">{c.tables.slice(0, 3).join(", ")}{c.tables.length > 3 && ` and ${c.tables.length - 3} more`}</div>}
      </div>
    ),
  },
  {
    id: "result",
    header: "Result",
    mobile: "status",
    cell: (c) => (
      <div className="space-y-1 whitespace-normal">
        <StatusBadge kind={RESULT[c.decision].kind} label={RESULT[c.decision].label} size="sm" />
        {(c.reason || c.policy_name) && <p className="text-xs text-muted-foreground">{[c.policy_name, c.reason].filter(Boolean).join(": ")}</p>}
        {c.hidden > 0 && <p className="text-xs text-muted-foreground">{count(c.hidden, "value")} hidden</p>}
      </div>
    ),
  },
];

const NOTHING = { about: "", subject: "", decision: "all", since: "", until: "" };

/** Local date and time from the field to the form the server reads. */
const instant = (local: string) => (local && !Number.isNaN(Date.parse(local)) ? new Date(local).toISOString() : undefined);

/** Every single call at the gateways, while AI access or residency is on. */
export function LogTable({ keepDays }: { keepDays: number }) {
  const [form, setForm] = useState(NOTHING);
  const [asked, setAsked] = useState(NOTHING);
  const [saving, setSaving] = useState(false);
  const set = (change: Partial<typeof NOTHING>) => setForm({ ...form, ...change });
  const params = {
    about: asked.about.trim() || undefined,
    subject: asked.subject.trim() || undefined,
    decision: asked.decision === "all" ? undefined : asked.decision,
    since: instant(asked.since),
    until: instant(asked.until),
  };
  const query = useInfiniteQuery({
    queryKey: ["platform", "access", "log", params],
    queryFn: ({ pageParam }) => get<Call[]>("/access/log", { ...params, limit: PAGE, before_id: pageParam }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => (last.length === PAGE ? last[last.length - 1].access_log_id : undefined),
  });
  const active = (Object.keys(NOTHING) as (keyof typeof NOTHING)[]).filter((k) => asked[k] !== NOTHING[k]).length;
  const clear = () => {
    setForm(NOTHING);
    setAsked(NOTHING);
  };
  const save = async () => {
    setSaving(true);
    await downloadFile("/access/log/export", "access-log.csv", params);
    setSaving(false);
  };

  return (
    <div className="space-y-3">
      <p className="text-ui text-muted-foreground">
        Each query and call of an agent or person at the SQL, tool and model gateways, newest first. It is kept for {count(keepDays, "day")}. Prompts, answers and values are never written here.
      </p>
      <form onSubmit={(e) => { e.preventDefault(); setAsked(form); }}>
        <FilterBar
          search={{ value: form.about, onChange: (about) => set({ about }), placeholder: "Tool, model or schema.table" }}
          activeCount={active}
          onClear={clear}
          filters={
            <>
              <FilterField label="Who"><Input aria-label="Who" value={form.subject} onChange={(e) => set({ subject: e.target.value })} placeholder="agent:bot, user:id" spellCheck={false} autoCapitalize="off" className="md:w-48" /></FilterField>
              <FilterField label="Result">
                <Select value={form.decision} onValueChange={(decision) => set({ decision })}>
                  <SelectTrigger aria-label="Result"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all">Every result</SelectItem>
                    {Object.entries(RESULT).map(([id, r]) => <SelectItem key={id} value={id}>{r.label}</SelectItem>)}
                  </SelectContent>
                </Select>
              </FilterField>
              <FilterField label="From"><Input aria-label="From" type="datetime-local" value={form.since} onChange={(e) => set({ since: e.target.value })} className="md:w-48" /></FilterField>
              <FilterField label="Until"><Input aria-label="Until" type="datetime-local" value={form.until} onChange={(e) => set({ until: e.target.value })} className="md:w-48" /></FilterField>
            </>
          }
          actions={
            <>
              <Button type="submit" size="sm" loading={query.isFetching && !query.isFetchingNextPage}>Search</Button>
              <Button type="button" size="sm" variant="outline" loading={saving} disabled={!query.data?.pages[0].length} onClick={save}><Download />Export</Button>
            </>
          }
        />
      </form>
      <StaleNotice queries={[query]} />
      <DataTable
        caption="Access log"
        data={query.data?.pages.flat()}
        columns={columns}
        rowKey={(c) => String(c.access_log_id)}
        mobileFacts={3}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        empty={<EmptyState variant="plain" icon={<ScrollText />} title={active ? "No call matches" : "No call yet"} description={active ? "Change or clear the filters." : "Calls appear here a few seconds after an agent uses a gateway."} />}
      />
      {query.hasNextPage && <div className="flex justify-center"><Button size="sm" variant="outline" loading={query.isFetchingNextPage} onClick={() => query.fetchNextPage()}>Show older calls</Button></div>}
    </div>
  );
}
