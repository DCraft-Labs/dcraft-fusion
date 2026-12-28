import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatNumber } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { get, useCan } from "../api";
import type { Retention } from "./api";

const NONE = "-";
const day = (at: string) => at.slice(0, 10);

function LimitForm({ url, retention, onDone }: { url: string; retention: Retention; onDone: () => void }) {
  const [days, setDays] = useState(retention.days?.toString() ?? "");
  const [column, setColumn] = useState(retention.time_column ?? NONE);
  const save = useMutation({
    mutationFn: () => api.put(url, { days: days.trim() ? Number(days) : null, time_column: column === NONE ? null : column }),
    onSuccess: () => { notify.success("Limit saved", { description: "Nothing is deleted by this." }); onDone(); },
    onError: (err) => notify.error("Couldn't save the limit", { description: formatApiDetail(err) }),
  });
  const n = Number(days);
  const error = days.trim() && !(Number.isInteger(n) && n >= 1 && n <= 36500) ? "A whole number of days, or nothing" : undefined;
  const changed = (days.trim() ? n : null) !== retention.days || (column === NONE ? null : column) !== retention.time_column;
  const options = [...new Set([...retention.columns, ...(retention.time_column ? [retention.time_column] : [])])];
  return (
    <form className="space-y-4" onSubmit={(e) => { e.preventDefault(); if (!error && changed) save.mutate(); }}>
      <FieldGrid>
        <FormField label="Keep rows for (days)" optional hint="Empty: rows stay for ever." error={error}>
          {(control) => <Input {...control} inputMode="numeric" value={days} onChange={(e) => setDays(e.target.value)} />}
        </FormField>
        <FormField
          label="Column that tells how old a row is"
          hint={options.length ? "A date or a time. Rows where it is empty stay." : "Measure the table first: its columns are not known yet, or none of them holds a date or a time."}
        >
          {(control) => (
            <Select value={column} onValueChange={(v) => v && setColumn(v)}>
              <SelectTrigger {...control}><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value={NONE}>None</SelectItem>
                {options.map((c) => <SelectItem key={c} value={c}>{c}</SelectItem>)}
              </SelectContent>
            </Select>
          )}
        </FormField>
      </FieldGrid>
      <Button type="submit" size="sm" variant="outline" disabled={!changed || !!error} loading={save.isPending}>Save limit</Button>
      {changed && retention.approved_at && <p className="text-xs text-muted-foreground">A new limit stops the deletion until you have looked at a new count.</p>}
    </form>
  );
}

/** Deleting rows by age: a limit, a count of what it means, then a person's yes. */
export function RetentionPanel({ tableRef }: { tableRef: string }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const [confirming, setConfirming] = useState(false);
  const url = `/upkeep/tables/${encodeURIComponent(tableRef)}/retention`;
  const query = useQuery({
    queryKey: ["platform", "upkeep", "tables", tableRef, "retention"],
    queryFn: () => get<Retention>(url),
    refetchInterval: (q) => (q.state.data?.state === "previewing" ? 4_000 : 30_000),
  });
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["platform"] });
  const act = useMutation({
    mutationFn: ({ step, body }: { step: "preview" | "approve" | "stop"; body?: object }) => api.post(`${url}/${step}`, body),
    onSuccess: refresh,
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });
  const r = query.data;
  if (loadFailed(query)) return <ErrorState title="Couldn't load the limit for old rows" error={query.error} onRetry={() => query.refetch()} />;
  if (!r) return <Skeleton className="h-32 w-full" />;

  const p = r.preview;
  const count = (label: string) => (
    <Button size="sm" variant="outline" loading={act.isPending} onClick={() => act.mutate({ step: "preview" })}>{label}</Button>
  );
  return (
    <Section
      variant="panel"
      title="Delete old rows"
      description="Rows older than the limit leave the table once a day. Their files leave the storage when the old versions of the table are removed."
    >
      <div className="space-y-4">
        {r.state === "no_column" && <InlineAlert tone="warning" title="Nothing will be deleted">A limit of {r.days} days is set, but no column tells how old a row is. Choose one below.</InlineAlert>}
        {r.state === "needs_preview" && (
          <InlineAlert tone={r.preview_error ? "error" : "info"} title={r.preview_error ? "The rows could not be counted" : "Nothing is deleted yet"} action={canWrite && count("Count the rows")}>
            {r.preview_error ?? "Count first how many rows are too old. Counting changes nothing."}
          </InlineAlert>
        )}
        {r.state === "previewing" && <InlineAlert tone="info" title="Counting the rows that are too old">Nothing is deleted.</InlineAlert>}
        {r.state === "ready" && p && (
          <InlineAlert
            tone="info"
            title={`${formatNumber(p.rows)} rows are older than ${day(p.before)}`}
            action={canWrite && (
              <div className="flex flex-wrap gap-2">
                {count("Count again")}
                <Button size="sm" disabled={r.holds > 0} onClick={() => setConfirming(true)}>Switch on deletion</Button>
              </div>
            )}
          >
            Counted <RelativeTime date={r.preview_at} />. {p.rows_without_date > 0 && `Rows without a date stay (about ${formatNumber(p.rows_without_date)}). `}
            {r.holds > 0 ? "A legal hold touches this table, so deletion cannot be switched on." : "Nothing is deleted until you switch it on."}
          </InlineAlert>
        )}
        {(r.state === "on" || r.state === "held") && (
          <InlineAlert
            tone={r.state === "on" ? "success" : "warning"}
            title={r.state === "on" ? `On: rows older than ${r.days} days are deleted` : "Paused by a legal hold"}
            action={canWrite && <Button size="sm" variant="outline" loading={act.isPending} onClick={() => act.mutate({ step: "stop" })}>Stop deleting</Button>}
          >
            {r.state === "held" ? "No row of this table is deleted while the hold lasts, also those of other people. " : ""}
            Switched on <RelativeTime date={r.approved_at} />.{" "}
            {r.last_run
              ? r.last_run.status === "failed"
                ? `The last run failed: ${r.last_run.error ?? "no reason was given"}.`
                : r.last_run.status === "succeeded"
                  ? `The last run deleted ${formatNumber(Number(r.last_run.result.rows ?? 0))} rows.`
                  : "A run is waiting or under way."
              : "There was no run yet."}{" "}
            Each run is in the evidence log.
          </InlineAlert>
        )}
        {canWrite && <LimitForm key={`${r.days} ${r.time_column} ${r.columns.length}`} url={url} retention={r} onDone={refresh} />}
        <p className="text-xs text-muted-foreground">
          When a table is loaded again from its source, rows that the source still has come back and stay until the next run.
        </p>
      </div>
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={`Delete old rows of ${tableRef}?`}
        description={p ? `${formatNumber(p.rows)} rows with ${p.time_column} before ${day(p.before)} are deleted within a few minutes, and more every day as rows get older than ${p.days} days. This cannot be undone.` : undefined}
        confirmLabel="Switch on deletion"
        confirmText={tableRef}
        loading={act.isPending}
        onConfirm={() => act.mutateAsync({ step: "approve", body: { rows: p?.rows } })}
      />
    </Section>
  );
}
