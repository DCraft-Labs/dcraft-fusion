import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { loadFailed } from "@/lib/query-client";
import { notify } from "@/lib/toast";
import { formatBytes, formatNumber } from "@/lib/utils";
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
import { cost, type ColdEstimate, type ColdPreview, type TableStorage } from "./api";
import { ClassPricesDialog } from "./ClassPricesDialog";

const NONE = "-";

/** Only what the customer's own prices tell. */
function moneyText(e: ColdEstimate, currency: string): string {
  const share = e.worth_below === null ? null : Math.floor(e.worth_below * 100);
  return [
    e.saves_month !== null && (e.saves_month > 0 ? `Saves ${cost(e.saves_month, currency)} a month.` : "At your prices this class is not cheaper."),
    e.move_cost !== null && `Moving costs ${cost(e.move_cost, currency)} once.`,
    e.read_all_cost !== null && `Reading all of these files once costs ${cost(e.read_all_cost, currency)}.`,
    share !== null && share > 0 && share < 100 && `It pays as long as less than ${share}% of them are read in a month.`,
    e.saves_month === null && "Enter your prices to see what this saves.",
  ].filter(Boolean).join(" ");
}

function previewText(p: ColdPreview, minDays: number): string {
  return [
    p.by_column ? `Their age comes from ${p.by_column}.` : "Their age is the time since they were written.",
    p.old_versions && "Files that only old versions use are included.",
    p.small_files > 0 && `${formatNumber(p.small_files)} small files stay, because the provider charges them as larger ones.`,
    p.other_class_files > 0 && `${formatNumber(p.other_class_files)} files are in another cheap or automatic class and stay there.`,
    `The provider charges for at least ${minDays} days, also when a file is deleted or merged earlier.`,
    p.keeps_copies === true && "This bucket also keeps every file as it was before, so you pay for both until its own rules remove the old ones.",
    p.keeps_copies === null && "It is not known whether this bucket keeps old copies of moved files, because the storage keys may not ask for that.",
  ].filter(Boolean).join(" ");
}

function RuleForm({ url, storage, onDone }: { url: string; storage: TableStorage; onDone: () => void }) {
  const [days, setDays] = useState((storage.days ?? storage.proposal?.days)?.toString() ?? "");
  const [name, setName] = useState(storage.storage_class ?? storage.proposal?.storage_class ?? NONE);
  const save = useMutation({
    mutationFn: () => api.put(url, name === NONE ? { days: null, storage_class: null } : { days: Number(days), storage_class: name }),
    onSuccess: () => { notify.success("Rule saved", { description: "No file is moved by this." }); onDone(); },
    onError: (err) => notify.error("Couldn't save the rule", { description: formatApiDetail(err) }),
  });
  const n = Number(days);
  const error = name !== NONE && !(Number.isInteger(n) && n >= 1 && n <= 36500) ? "A whole number from 1 to 36500" : undefined;
  const changed = name === NONE ? storage.storage_class !== null : name !== storage.storage_class || n !== storage.days;
  return (
    <form className="space-y-3" onSubmit={(e) => { e.preventDefault(); if (changed && !error) save.mutate(); }}>
      <FieldGrid>
        <FormField label="Move files to">
          {(control) => (
            <Select value={name} onValueChange={(v) => v && setName(v)}>
              <SelectTrigger {...control}><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value={NONE}>Nowhere</SelectItem>
                {storage.choices.map((c) => <SelectItem key={c.name} value={c.name}>{c.name}, for at least {c.min_days} days</SelectItem>)}
              </SelectContent>
            </Select>
          )}
        </FormField>
        <FormField label="When older than (days)" error={error}>
          {(control) => <Input {...control} inputMode="numeric" disabled={name === NONE} value={days} onChange={(e) => setDays(e.target.value)} />}
        </FormField>
      </FieldGrid>
      <Button type="submit" size="sm" variant="outline" disabled={!changed || !!error} loading={save.isPending}>Save rule</Button>
    </form>
  );
}

/** What a table's files cost by storage class, and moving old ones to a cheaper class after a person's yes. */
export function ColdPanel({ tableRef }: { tableRef: string }) {
  const queryClient = useQueryClient();
  const canWrite = useCan("platform:write");
  const [confirming, setConfirming] = useState(false);
  const [pricing, setPricing] = useState(false);
  const url = `/upkeep/tables/${encodeURIComponent(tableRef)}/storage`;
  const query = useQuery({
    queryKey: ["platform", "upkeep", "tables", tableRef, "storage"],
    queryFn: () => get<TableStorage>(url),
    refetchInterval: (q) => (q.state.data?.state === "previewing" ? 4_000 : 30_000),
  });
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["platform"] });
  const act = useMutation({
    mutationFn: ({ step, body }: { step: "preview" | "approve" | "stop"; body?: object }) => api.post(`${url}/${step}`, body),
    onSuccess: refresh,
    onError: (err) => notify.error("That did not work", { description: formatApiDetail(err) }),
  });
  const s = query.data;
  if (loadFailed(query)) return <ErrorState title="Couldn't load the storage classes" error={query.error} onRetry={() => query.refetch()} />;
  if (!s) return <Skeleton className="h-32 w-full" />;
  const title = "Cheaper storage for old files";
  if (s.refused) return <Section variant="panel" title={title} description={`${s.refused}.`} />;
  if (!s.measured_at) return <Section variant="panel" title={title} description="The files were not counted yet. Start the job Count files above." />;

  const p = s.preview;
  const minDays = s.choices.find((c) => c.name === s.storage_class)?.min_days ?? 0;
  const count = (label: string) => (
    <Button size="sm" variant="outline" loading={act.isPending} onClick={() => act.mutate({ step: "preview" })}>{label}</Button>
  );
  const run = s.last_run;
  return (
    <Section
      variant="panel"
      title={title}
      description="Cheaper classes cost less to keep and more to read. Files keep their names, and queries go on working."
      actions={canWrite && s.choices.length > 0 && <Button size="sm" variant="outline" onClick={() => setPricing(true)}>Set prices</Button>}
    >
      <div className="space-y-4">
        <ul className="divide-y divide-border-subtle text-ui">
          {s.classes.map((c) => (
            <li key={c.name} className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 py-2 first:pt-0">
              <span className="font-mono text-xs font-medium">{c.name}</span>
              <span className="text-muted-foreground">
                {[formatBytes(c.bytes), `${formatNumber(c.files)} files`, c.cost_month !== null && `${cost(c.cost_month, s.currency)} a month`,
                  c.read_all_cost !== null && `${cost(c.read_all_cost, s.currency)} to read once`, c.offline && "cannot be read"].filter(Boolean).join(" · ")}
              </span>
            </li>
          ))}
        </ul>
        {s.classes.some((c) => c.offline && c.current_bytes > 0) && (
          <InlineAlert tone="error" title="Some files of this table cannot be read">They are in an archive class. Queries that need them fail until you bring them back at your provider.</InlineAlert>
        )}
        {s.proposal && (
          <InlineAlert tone="info" title={`${formatBytes(s.proposal.bytes)} in ${formatNumber(s.proposal.files)} files are older than ${s.proposal.days} days`}>
            {`They could move to ${s.proposal.storage_class}. ${moneyText(s.proposal, s.currency)}`}
          </InlineAlert>
        )}
        {s.state === "needs_preview" && (
          <InlineAlert tone={s.preview_error ? "error" : "info"} title={s.preview_error ? "The files could not be counted" : "Nothing is moved yet"} action={canWrite && count("Count the files")}>
            {s.preview_error ?? "Count first how many files are old enough. Counting moves nothing."}
          </InlineAlert>
        )}
        {s.state === "previewing" && <InlineAlert tone="info" title="Counting the files that are old enough">Nothing is moved.</InlineAlert>}
        {s.state === "ready" && p && (
          <InlineAlert
            tone="info"
            title={`${formatNumber(p.files)} files (${formatBytes(p.bytes)}) would move to ${s.storage_class}`}
            action={canWrite && (
              <div className="flex flex-wrap gap-2">
                {count("Count again")}
                <Button size="sm" onClick={() => setConfirming(true)}>Switch on moving</Button>
              </div>
            )}
          >
            Counted <RelativeTime date={s.preview_at} />. {moneyText(p, s.currency)} {previewText(p, minDays)}
          </InlineAlert>
        )}
        {s.state === "on" && (
          <InlineAlert
            tone={run?.status === "failed" ? "error" : "success"}
            title={run?.status === "failed" ? "The last files did not move" : `On: files older than ${s.days} days move to ${s.storage_class}`}
            action={canWrite && <Button size="sm" variant="outline" loading={act.isPending} onClick={() => act.mutate({ step: "stop" })}>Stop moving</Button>}
          >
            Switched on <RelativeTime date={s.approved_at} />.{" "}
            {!run ? "There was no run yet." : run.status === "failed" ? `${run.error ?? "No reason was given"}.` : run.status === "succeeded"
              ? `The last run moved ${formatNumber(Number(run.result.files ?? 0))} files.` : "A run is waiting or under way."}{" "}
            Files that have moved stay there when you stop.
          </InlineAlert>
        )}
        {canWrite && s.choices.length > 0 && <RuleForm key={`${s.days} ${s.storage_class} ${s.proposal?.days}`} url={url} storage={s} onDone={refresh} />}
        <p className="text-xs text-muted-foreground">
          Merging leaves files in a cheap class alone. Erasing a person and deleting old rows still rewrite or delete them, and comparisons read them. Your provider charges for that.
          On S3 and Google Cloud a query that is reading a file while it moves can fail once.
        </p>
      </div>
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={`Move old files of ${tableRef}?`}
        description={p ? `${formatNumber(p.files)} files move to ${s.storage_class} within a few minutes, and more every day as files get older than ${s.days} days. ${moneyText(p, s.currency)} ${previewText(p, minDays)}` : undefined}
        confirmLabel="Switch on moving"
        destructive={false}
        loading={act.isPending}
        onConfirm={() => act.mutateAsync({ step: "approve", body: { files: p?.files } })}
      />
      {pricing && <ClassPricesDialog storage={s} onClose={() => setPricing(false)} />}
    </Section>
  );
}
