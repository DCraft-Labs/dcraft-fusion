import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, UserPlus } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { EmptyState } from "@/components/ui/empty-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { get, useCan } from "../api";
import { count } from "../labels";
import { LetDialog, TurnBackDialog, ValuesDialog, type Values } from "./TokenDialogs";

interface Opening {
  token_opening_id: string;
  who: string;
  own: boolean;
  reason: string;
  count: number;
  state: "waiting" | "approved" | "refused" | "opened" | "expired";
  decided_by: string | null;
  created_at: string;
  opened_at: string | null;
}
interface Reader {
  user_id: string;
  name: string;
  alone: boolean;
  let_by: string;
}
interface Tokens {
  /** Whether this installation has keys to make tokens with. */
  available: boolean;
  may_open: boolean;
  alone: boolean;
  columns: { table_ref: string; column: string; destination: string }[];
  people: Reader[];
  openings: Opening[];
}

const KEY = ["platform", "access", "tokens"];
const STATE: Record<Opening["state"], { kind: StatusKind; label: string }> = {
  waiting: { kind: "lagging", label: "Waits for another person" },
  approved: { kind: "healthy", label: "Approved, not shown yet" },
  refused: { kind: "failed", label: "Refused" },
  opened: { kind: "healthy", label: "Shown" },
  expired: { kind: "paused", label: "Too old" },
};

export function TokensPanel() {
  const canWrite = useCan("platform:write");
  const queryClient = useQueryClient();
  const query = useQuery({ queryKey: KEY, queryFn: () => get<Tokens>("/access/tokens") });
  const [open, setOpen] = useState<"back" | "let" | null>(null);
  const [values, setValues] = useState<Values | null>(null);
  const refresh = () => queryClient.invalidateQueries({ queryKey: KEY });
  const failed = (error: unknown) => notify.error(formatApiDetail(error));
  const decide = useMutation({
    mutationFn: ({ id, approve }: { id: string; approve: boolean }) => api.post(`/access/tokens/openings/${id}/decision`, { approve }),
    onSuccess: refresh,
    onError: failed,
  });
  const show = useMutation({
    mutationFn: (id: string) => api.post<{ values: Values }>(`/access/tokens/openings/${id}/open`).then((r) => r.data.values),
    onSuccess: (v) => { setValues(v); refresh(); },
    onError: failed,
    gcTime: 0, // the values must not stay in memory
  });
  const end = useMutation({ mutationFn: (id: string) => api.delete(`/access/tokens/people/${id}`), onSuccess: refresh, onError: failed });
  const t = query.data;

  const openings: DataTableColumn<Opening>[] = [
    { id: "reason", header: "Why", mobile: "primary", cell: (o) => <span className="whitespace-normal font-medium [overflow-wrap:anywhere]">{o.reason}</span> },
    { id: "who", header: "Who", cell: (o) => o.who },
    { id: "count", header: "Values", numeric: true, cell: (o) => formatNumber(o.count) },
    { id: "state", header: "State", mobile: "status", cell: (o) => <StatusBadge kind={STATE[o.state].kind} label={STATE[o.state].label} size="sm" /> },
    { id: "by", header: "Decided by", cell: (o) => o.decided_by ?? <span className="text-faint">Nobody</span> },
    { id: "at", header: "Asked", sortable: true, sortValue: (o) => o.created_at, cell: (o) => <RelativeTime date={o.created_at} /> },
  ];
  const readers: DataTableColumn<Reader>[] = [
    { id: "name", header: "Person", mobile: "primary", cell: (p) => <span className="font-medium">{p.name}</span> },
    { id: "alone", header: "Another person must approve", mobile: "status", cell: (p) => (p.alone ? "No" : "Each time") },
    { id: "by", header: "Let by", cell: (p) => p.let_by },
  ];

  return (
    <div className="space-y-4">
      <p className="text-ui text-muted-foreground">
        A column with the mask Token stores a token in the place of each value. The same value always gives the same token, so joins, counts and = work without anybody seeing the values.
        Sums, ranges, sorting and searching inside the text do not work on tokens. Tokenised data is still personal data, because it can be turned back.
      </p>
      {t && !t.available && <InlineAlert tone="warning" title="There are no keys to make tokens with">This installation does not have the module for keys. A connection with the mask Token writes nothing until it has.</InlineAlert>}
      {t && (
        <p className="text-ui">
          {t.columns.length === 0 ? "No column is stored as tokens yet. Choose the mask Token in the steps of a connection." : `${count(t.columns.length, "column")} stored as tokens: `}
          {t.columns.slice(0, 20).map((c, i) => (
            <span key={`${c.destination}:${c.table_ref}:${c.column}`} title={c.destination}>{i > 0 && ", "}<span className="font-mono text-xs">{c.table_ref}.{c.column}</span></span>
          ))}
          {t.columns.length > 20 && ` and ${t.columns.length - 20} more`}
        </p>
      )}
      <div className="flex flex-wrap justify-end gap-2">
        {canWrite && <Button size="sm" variant="outline" disabled={!t} onClick={() => setOpen("let")}><UserPlus />Let somebody turn tokens back</Button>}
        {t?.may_open && t.available && <Button size="sm" onClick={() => setOpen("back")}><KeyRound />Turn tokens back</Button>}
      </div>
      <DataTable
        caption="When tokens were turned back"
        data={t?.openings}
        columns={openings}
        rowKey={(o) => o.token_opening_id}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(o) =>
          o.own && o.state === "approved" ? <Button size="xs" loading={show.isPending} onClick={() => show.mutate(o.token_opening_id)}>Show once</Button> :
          !o.own && canWrite && o.state === "waiting" ? (
            <div className="flex gap-1">
              <Button size="xs" variant="outline" disabled={decide.isPending} onClick={() => decide.mutate({ id: o.token_opening_id, approve: false })}>Refuse</Button>
              <Button size="xs" disabled={decide.isPending} onClick={() => decide.mutate({ id: o.token_opening_id, approve: true })}>Approve</Button>
            </div>
          ) : null}
        empty={<EmptyState variant="plain" icon={<KeyRound />} title="No token was turned back" description="Every time somebody asks, it is listed here and in the ledger, with the reason and how many values." />}
      />
      {canWrite && t && t.people.length > 0 && (
        <DataTable
          caption="Who may turn tokens back"
          data={t.people}
          columns={readers}
          rowKey={(p) => p.user_id}
          rowActions={(p) => <Button size="xs" variant="outline" disabled={end.isPending} aria-label={`${p.name} may no longer turn tokens back`} onClick={() => end.mutate(p.user_id)}>End</Button>}
        />
      )}
      {open === "let" && <LetDialog onClose={() => setOpen(null)} onDone={refresh} />}
      {open === "back" && t && <TurnBackDialog alone={t.alone} onClose={() => setOpen(null)} onDone={(v) => { setOpen(null); setValues(v); refresh(); }} />}
      {values && <ValuesDialog values={values} onClose={() => { setValues(null); show.reset(); }} />}
    </div>
  );
}
