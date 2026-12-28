import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { ErrorState } from "@/components/ui/error-state";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { listStreams } from "@/pages/connections/components/drafts";
import { useReloadTables } from "./api";

type KeyKind = "number" | "text";

/** A whole number as the server wants it, or null when it is none that JavaScript can hold. */
const wholeNumber = (text: string) => (/^-?\d+$/.test(text) && Number.isSafeInteger(Number(text)) ? Number(text) : null);

export function ReloadTables({ connectionId, wholeOnly }: { connectionId: string; wholeOnly: boolean }) {
  const streams = useQuery({ queryKey: ["connections", connectionId, "streams-all"], queryFn: () => listStreams(connectionId) });
  const reload = useReloadTables(connectionId);
  const [chosen, setChosen] = useState<string[]>([]);
  const [part, setPart] = useState(false);
  const [kind, setKind] = useState<KeyKind>("number");
  const [range, setRange] = useState({ from: "", to: "" });

  const tables = (streams.data ?? []).filter((s) => s.is_enabled);
  const one = tables.find((s) => chosen.length === 1 && s.stream_id === chosen[0]);
  const ranged = part && !!one && !wholeOnly;
  const ends = [range.from.trim(), range.to.trim()];
  const problem = !ranged ? null
    : !ends[0] && !ends[1] ? "Enter the first or the last key."
    : kind === "number" && ends.some((e) => e && wholeNumber(e) === null) ? "Enter whole numbers, or choose text."
    : null;
  const asKey = (text: string) => (text ? (kind === "number" ? wholeNumber(text)! : text) : undefined);
  const toggle = (id: string, on: boolean) => setChosen(on ? [...chosen, id] : chosen.filter((c) => c !== id));

  return (
    <Section
      variant="panel"
      title="Load tables again"
      description="Copies the rows of these tables once more. Changes keep arriving meanwhile, and the other tables are not touched."
      actions={
        <Button
          size="sm"
          loading={reload.isPending}
          disabled={chosen.length === 0 || !!problem}
          onClick={() => reload.mutate({ stream_ids: chosen, ...(ranged && { key_from: asKey(ends[0]), key_to: asKey(ends[1]) }) }, { onSuccess: () => setChosen([]) })}
        >
          {ranged ? "Load these rows again" : `Load ${chosen.length || ""} ${chosen.length === 1 ? "table" : "tables"} again`}
        </Button>
      }
    >
      <div className="space-y-4">
        {reload.isSuccess && <InlineAlert tone="success" title="Asked for">{reload.data.message}</InlineAlert>}
        {reload.isError && <InlineAlert tone="error" title="Nothing is loaded again">{formatApiDetail(reload.error)}</InlineAlert>}
        {streams.isError ? (
          <ErrorState size="sm" title="Couldn't load the tables" error={streams.error} onRetry={() => streams.refetch()} />
        ) : !streams.data ? (
          <Skeleton className="h-24 w-full" />
        ) : (
          <ul className="max-h-60 divide-y divide-border-subtle overflow-auto rounded-md border border-border-subtle">
            {tables.length > 1 && (
              <li>
                <label className="flex items-center gap-2.5 px-3 py-2 text-ui">
                  <input type="checkbox" className="size-4 rounded border-border-strong accent-primary" checked={chosen.length === tables.length} onChange={(e) => setChosen(e.target.checked ? tables.map((s) => s.stream_id) : [])} />
                  All {tables.length} tables
                </label>
              </li>
            )}
            {tables.map((s) => (
              <li key={s.stream_id}>
                <label className="flex items-center gap-2.5 px-3 py-2 font-mono text-xs">
                  <input type="checkbox" className="size-4 rounded border-border-strong accent-primary" checked={chosen.includes(s.stream_id)} onChange={(e) => toggle(s.stream_id, e.target.checked)} />
                  <span className="min-w-0 break-all">{[s.source_schema_name, s.source_table_name].filter(Boolean).join(".")}</span>
                </label>
              </li>
            ))}
          </ul>
        )}

        {one && !wholeOnly && (
          <div className="space-y-3">
            <label className="flex items-center gap-2.5 text-ui">
              <input type="checkbox" className="size-4 rounded border-border-strong accent-primary" checked={part} onChange={(e) => setPart(e.target.checked)} />
              Only rows with their key in a range
            </label>
            {part && (
              <>
                <div className="grid gap-3 sm:grid-cols-[9rem_minmax(0,14rem)_minmax(0,14rem)]">
                  <div className="space-y-1.5">
                    <Label htmlFor="key-kind">The key is</Label>
                    <Select value={kind} onValueChange={(v) => setKind(v as KeyKind)}>
                      <SelectTrigger id="key-kind"><SelectValue /></SelectTrigger>
                      <SelectContent><SelectItem value="number">a number</SelectItem><SelectItem value="text">text</SelectItem></SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="key-from">First key</Label>
                    <Input id="key-from" value={range.from} onChange={(e) => setRange({ ...range, from: e.target.value })} placeholder="From the start" />
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor="key-to">Last key</Label>
                    <Input id="key-to" value={range.to} onChange={(e) => setRange({ ...range, to: e.target.value })} placeholder="To the end" />
                  </div>
                </div>
                <p className="text-xs text-muted-foreground">
                  {problem ?? "Both ends are included. Rows in this range that were deleted at the source stay in the copy; only loading the whole table again removes them. With several key columns the first one counts."}
                </p>
              </>
            )}
          </div>
        )}
      </div>
    </Section>
  );
}
