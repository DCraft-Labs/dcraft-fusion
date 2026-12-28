import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import type { HistoryMode, TableHistory } from "./api";

const MODES: Record<HistoryMode, string> = {
  off: "Only the newest state",
  beside: "The newest state, and every version in a second table",
  instead: "Every version only",
};

/** What changing the mode does, when a person has to agree first. */
function question(tableRef: string, from: HistoryMode, to: HistoryMode) {
  if (to === "instead")
    return `${tableRef} stands still from now on and only ${tableRef}_history gets new rows. Queries and reports that read ${tableRef} see old data. To go back, the whole table is loaded again from the source.`;
  if (from === "instead") return `${tableRef} stood still meanwhile, so the whole table is loaded again from the source. That puts load on the source database.`;
  return null;
}

function State({ h, tableRef }: { h: TableHistory; tableRef: string }) {
  const run = h.last_run;
  if (h.reload_due)
    return <InlineAlert tone="warning" title={`${tableRef} is out of date`}>It is loaded again from the source as soon as the connection is active and the lake writer knows of the change.</InlineAlert>;
  if (h.mode === "off") return null;
  if (!h.taken) return <InlineAlert tone="info" title="The lake writer takes this over within about a minute" />;
  if (run?.status === "failed")
    return <InlineAlert tone="error" title="The history is not up to date">{run.error ?? "The last job failed."} The changes are kept and written once a job succeeds.</InlineAlert>;
  if (h.begins) return <InlineAlert tone="info" title="The history begins">The rows the table had at that moment are being copied into it.</InlineAlert>;
  const upTo = typeof run?.result.up_to_ms === "number" ? new Date(run.result.up_to_ms).toISOString() : null;
  const rows = typeof run?.result.current_rows === "number" ? run.result.current_rows : null;
  return (
    <InlineAlert tone="success" title="Every version is kept">
      {rows !== null && `${formatNumber(rows)} rows are current. `}
      {upTo && <>The newest change in the history is from <RelativeTime date={upTo} />. </>}
      Changes are added every five minutes, a little later on a busy table.
    </InlineAlert>
  );
}

/** Keeping every version of a row, beside or instead of the newest state. */
export function HistoryPanel({ tableRef }: { tableRef: string }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const [chosen, setChosen] = useState<HistoryMode | null>(null);
  const [asking, setAsking] = useState(false);
  const url = `/upkeep/tables/${encodeURIComponent(tableRef)}/history`;
  const query = useQuery({
    queryKey: ["platform", "upkeep", "tables", tableRef, "history"],
    queryFn: () => get<TableHistory>(url),
    refetchInterval: (q) => (q.state.data && (!q.state.data.taken || q.state.data.begins) ? 10_000 : 30_000),
  });
  const save = useMutation({
    mutationFn: (mode: HistoryMode) => api.put(url, { mode, confirm: true }),
    onSuccess: () => { setChosen(null); notify.success("Saved"); queryClient.invalidateQueries({ queryKey: ["platform"] }); },
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });
  const h = query.data;
  if (loadFailed(query)) return <ErrorState title="Couldn't load how versions are kept" error={query.error} onRetry={() => query.refetch()} />;
  if (!h) return <Skeleton className="h-24 w-full" />;

  const mode = chosen ?? h.mode;
  const text = question(tableRef, h.mode, mode);
  const refused = [...new Set(Object.values(h.refused))];
  if (h.mode === "off" && !h.since && h.refused.beside && h.refused.instead)
    return <Section variant="panel" title="Versions of rows" description={`${h.refused.beside}.`} />;
  return (
    <Section
      variant="panel"
      title="Versions of rows"
      description="Keeps what each row looked like and from when to when. Each version is stored, so a table that changes much needs much more storage."
    >
      <div className="space-y-4">
        <State h={h} tableRef={tableRef} />
        {canWrite && (
          <form
            className="space-y-3"
            onSubmit={(e) => {
              e.preventDefault();
              if (text) setAsking(true);
              else save.mutate(mode);
            }}
          >
            <FormField label="What is kept" hint={refused.length ? `${refused.join(". ")}.` : undefined}>
              {(control) => (
                <Select value={mode} onValueChange={(v) => v && setChosen(v as HistoryMode)}>
                  <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {(Object.keys(MODES) as HistoryMode[]).map((m) => (
                      <SelectItem key={m} value={m} disabled={m !== "off" && m !== h.mode && !!h.refused[m]}>{MODES[m]}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
            </FormField>
            <Button type="submit" size="sm" variant="outline" disabled={mode === h.mode} loading={save.isPending}>Save</Button>
          </form>
        )}
        {(h.mode !== "off" || h.since) && (
          <p className="text-xs text-muted-foreground">
            The versions are in{" "}
            <Link className="font-mono underline underline-offset-2" to={`/upkeep/${encodeURIComponent(h.history_table)}`}>{h.history_table}</Link>, with the columns _valid_from, _valid_to and _is_current.
            Erasing a person, access rules and the age limit of this table hold there too.
            {h.mode === "off" && " It is no longer written, and it stays until you delete it."}
          </p>
        )}
      </div>
      <ConfirmDialog
        open={asking}
        onOpenChange={setAsking}
        title={mode === "instead" ? `Stop updating ${tableRef}?` : `Load ${tableRef} again?`}
        description={text}
        confirmLabel={mode === "instead" ? "Keep versions only" : "Change and load again"}
        loading={save.isPending}
        onConfirm={() => save.mutateAsync(mode)}
      />
    </Section>
  );
}
