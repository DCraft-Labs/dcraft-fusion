import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Wrench } from "lucide-react";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import type { StatusKind } from "@/lib/status";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { DataTable, type DataTableColumn } from "@/components/ui/data-table";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { EmptyState } from "@/components/ui/empty-state";
import { StaleNotice } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { get } from "../api";
import { count } from "../labels";
import type { Check } from "./options";

interface Pin {
  tool_pin_id: string;
  tool: string;
  state: "approved" | "waiting" | "refused";
  /** Another text was approved before. */
  changed: boolean;
  why: string | null;
  seen_at: string | null;
  decided_by: string | null;
  decided_at: string | null;
  first_seen_at: string;
}
interface PinTexts {
  tool: string;
  state: Pin["state"];
  approved_text: string | null;
  seen_text: string | null;
  seen_hash: string | null;
  found: { why: string; passage: string } | null;
}

const KEY = ["platform", "access", "tools"];
const STATE: Record<Pin["state"], { kind: StatusKind; label: string }> = {
  waiting: { kind: "lagging", label: "Waits for a person" },
  refused: { kind: "failed", label: "Refused" },
  approved: { kind: "healthy", label: "Approved" },
};
const ORDER = Object.keys(STATE);

const columns: DataTableColumn<Pin>[] = [
  { id: "tool", header: "Tool", mobile: "primary", sortable: true, sortValue: (p) => p.tool, cell: (p) => <span className="break-all font-mono text-xs font-medium">{p.tool}</span> },
  {
    id: "state",
    header: "Its description",
    mobile: "status",
    sortable: true,
    sortValue: (p) => ORDER.indexOf(p.state),
    cell: (p) => (
      <div className="space-y-1 whitespace-normal">
        <StatusBadge kind={STATE[p.state].kind} label={STATE[p.state].label} size="sm" />
        {p.state !== "approved" && <p className="text-xs text-muted-foreground">{p.why ? `Gives orders to the model: ${p.why}.` : p.changed ? "The text was changed." : "New."}</p>}
      </div>
    ),
  },
  { id: "by", header: "Decided", cell: (p) => (p.decided_at ? <span className="text-muted-foreground">{p.decided_by ? <RelativeTime date={p.decided_at} /> : "When it was first seen"}</span> : <span className="text-faint">Not yet</span>) },
  { id: "first", header: "First seen", width: "130px", sortable: true, sortValue: (p) => p.first_seen_at, cell: (p) => <RelativeTime date={p.first_seen_at} className="text-muted-foreground" /> },
];

/** One entry per line, so that two versions can be compared by eye. */
function pretty(text: string): string {
  try {
    return JSON.stringify(JSON.parse(text), null, 2).replace(/\\n/g, "\n");
  } catch {
    return text; // it was too long and is cut
  }
}

/** The lines of a text, those that the other text does not have marked. */
function Lines({ title, text, other, tone }: { title: string; text: string; other: string | null; tone: string }) {
  const known = new Set(other === null ? [] : pretty(other).split("\n"));
  return (
    <section className="min-w-0 space-y-1" aria-label={title}>
      <h3 className="text-xs font-medium text-muted-foreground">{title}</h3>
      <pre className="max-h-80 overflow-auto whitespace-pre-wrap break-words rounded-md border bg-surface-2 p-2 text-xs">
        {pretty(text).split("\n").map((line, i) => (
          <div key={i} className={other !== null && !known.has(line) ? tone : undefined}>{line || " "}</div>
        ))}
      </pre>
    </section>
  );
}

function ToolDialog({ pin, onClose }: { pin: Pin; onClose: () => void }) {
  const queryClient = useQueryClient();
  const query = useQuery({ queryKey: [...KEY, pin.tool_pin_id], queryFn: () => get<PinTexts>(`/access/tools/${pin.tool_pin_id}`) });
  const t = query.data;
  const done = (text: string) => {
    queryClient.invalidateQueries({ queryKey: KEY });
    notify.success(text);
    onClose();
  };
  const decide = useMutation({
    mutationFn: (decision: "approve" | "refuse") => api.post(`/access/tools/${pin.tool_pin_id}/decision`, { decision, seen_hash: t?.seen_hash }),
    onSuccess: (_, decision) => done(decision === "approve" ? "The text is approved" : "The text is refused"),
    onError: () => query.refetch(),
  });
  const forget = useMutation({
    mutationFn: () => api.delete(`/access/tools/${pin.tool_pin_id}`),
    onSuccess: () => done("The tool was taken off the list"),
  });
  const failed = decide.error ?? forget.error;
  const busy = decide.isPending || forget.isPending;

  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      <DialogContent className="max-w-4xl">
        <DialogHeader>
          <DialogTitle className="break-all font-mono text-base">{pin.tool}</DialogTitle>
          <DialogDescription>What the tool says about itself. The model reads this text and follows it.</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4">
          {failed && <InlineAlert tone="error" title="Couldn't save that">{formatApiDetail(failed)}</InlineAlert>}
          {query.isError && <InlineAlert tone="error" title="Couldn't load the text">{formatApiDetail(query.error)}</InlineAlert>}
          {t?.found && (
            <InlineAlert tone="warning" title={`This text gives orders to the model: ${t.found.why}`}>
              <span className="whitespace-pre-wrap break-words font-mono text-xs">{t.found.passage}</span>
            </InlineAlert>
          )}
          {t && (
            <div className={t.approved_text !== null && t.seen_text !== null ? "grid gap-4 md:grid-cols-2" : undefined}>
              {t.approved_text !== null && <Lines title="Approved" text={t.approved_text} other={t.seen_text} tone="bg-destructive/15" />}
              {t.seen_text !== null && <Lines title={t.approved_text === null ? "New" : "Now"} text={t.seen_text} other={t.approved_text} tone="bg-success/15" />}
            </div>
          )}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="ghost" className="sm:mr-auto" disabled={busy} loading={forget.isPending} onClick={() => forget.mutate()} title="For a tool that is gone. When it is seen again, it counts as new.">Take off the list</Button>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>Close</Button>
          {t?.seen_hash && t.state !== "refused" && <Button type="button" variant="outline" disabled={busy} loading={decide.isPending && decide.variables === "refuse"} onClick={() => decide.mutate("refuse")}>Refuse</Button>}
          {t?.seen_hash && <Button type="button" disabled={busy} loading={decide.isPending && decide.variables === "approve"} onClick={() => decide.mutate("approve")}>Approve the text</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Tools change under their old name. This shows what they said when they were approved, and what they say now. */
export function ToolsTable({ check }: { check: Check }) {
  const [open, setOpen] = useState<Pin | null>(null);
  const query = useQuery({ queryKey: KEY, queryFn: () => get<Pin[]>("/access/tools"), refetchInterval: 60_000 });
  const waiting = query.data?.filter((p) => p.state === "waiting").length ?? 0;

  return (
    <div className="space-y-3">
      <p className="text-ui text-muted-foreground">
        Every tool, prompt and greeting that the tool gateway showed to an agent. The first text counts as approved, unless it gives orders to the model. A later change waits for a person.
      </p>
      <StaleNotice queries={[query]} />
      {check === "off" && <InlineAlert tone="info" title="Tools are not checked">A server can change what a tool says without anybody noticing. Switch the check on under Settings.</InlineAlert>}
      {check === "watch" && waiting > 0 && <InlineAlert tone="warning">{count(waiting, "tool")} changed, and agents can still use {waiting === 1 ? "it" : "them"}, because changes only alert.</InlineAlert>}
      <DataTable
        caption="AI tools and their descriptions"
        data={query.data}
        columns={columns}
        rowKey={(p) => p.tool_pin_id}
        defaultSort={{ id: "state" }}
        loading={query.isLoading}
        error={loadFailed(query) ? query.error ?? true : undefined}
        onRetry={() => query.refetch()}
        rowActions={(p) => <Button size="xs" variant="outline" aria-label={`Look at ${p.tool}`} onClick={() => setOpen(p)}>{p.state === "waiting" ? "Compare" : "Look"}</Button>}
        empty={<EmptyState variant="plain" icon={<Wrench />} title="No tool was seen yet" description="Tools appear here when an agent lists them through the tool gateway while the check is on." />}
      />
      {open && <ToolDialog pin={open} onClose={() => setOpen(null)} />}
    </div>
  );
}
