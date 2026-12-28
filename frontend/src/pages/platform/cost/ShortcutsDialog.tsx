import { useState } from "react";
import { notify } from "@/lib/toast";
import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useSaveModule } from "../api";
import type { CostOptions } from "./api";

type Move = "off" | "watch" | "on";
const MOVES: [Move, string][] = [["off", "Off"], ["watch", "Watch only"], ["on", "Move after a week"]];

/** Mount it only while it is open. */
export function ShortcutsDialog({ options, onClose }: { options: CostOptions; onClose: () => void }) {
  const save = useSaveModule("cost");
  const { reuse, move } = options.shortcuts ?? {};
  const [f, setF] = useState({
    on: reuse?.on ?? false, minutes: String(reuse?.minutes ?? 10), shared: reuse?.shared ?? false,
    mode: (move?.mode ?? "off") as Move, gb: String((move?.max_bytes ?? 1_000_000_000) / 1e9),
  });
  const set = (change: Partial<typeof f>) => setF({ ...f, ...change });
  const minutesOk = Number.isInteger(Number(f.minutes)) && Number(f.minutes) >= 1 && Number(f.minutes) <= 60;
  const gbOk = Number(f.gb) > 0 && Number(f.gb) <= 1000;
  const unpriced = ["trino", "duckdb"].filter((e) => options.engines?.[e]?.usd_per_tb === undefined);

  const submit = () => save.mutate(
    { options: { ...options, shortcuts: { reuse: { on: f.on, minutes: Number(f.minutes), shared: f.shared }, move: { mode: f.mode, max_bytes: Math.round(Number(f.gb) * 1e9) } } } },
    { onSuccess: () => { notify.success("Settings saved"); onClose(); } },
  );
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Reuse and move queries</DialogTitle>
          <DialogDescription>Both are for queries through the SQL gateway that only read lake tables. All rules are applied first.</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={(e) => { e.preventDefault(); if (minutesOk && gbOk) submit(); }}>
          <DialogBody className="space-y-5">
            {save.isError && <InlineAlert tone="error" title="Couldn't save the settings">{formatApiDetail(save.error)}</InlineAlert>}
            <section className="space-y-3">
              <h3 className="text-ui font-medium">Use earlier results again</h3>
              <div className="flex items-start gap-3">
                <Switch id="reuse-on" checked={f.on} onCheckedChange={(on) => set({ on })} />
                <div>
                  <Label htmlFor="reuse-on">Answer the same query from memory</Label>
                  <p className="text-xs text-muted-foreground">Only while no table has changed, and only with the same masks and row filters. Results are never written to disk.</p>
                </div>
              </div>
              {f.on && (
                <>
                  <FormField label="Keep for (minutes)" error={minutesOk ? undefined : "Enter 1 to 60"}>
                    {(control) => <Input {...control} inputMode="numeric" value={f.minutes} onChange={(e) => set({ minutes: e.target.value })} />}
                  </FormField>
                  <div className="flex items-start gap-3">
                    <Switch id="reuse-shared" checked={f.shared} onCheckedChange={(shared) => set({ shared })} />
                    <div>
                      <Label htmlFor="reuse-shared">Also between people</Label>
                      <p className="text-xs text-muted-foreground">Two people get the same result only when their masks and row filters are the same. Leave this off if Trino itself has access rules.</p>
                    </div>
                  </div>
                </>
              )}
            </section>
            <section className="space-y-3 border-t border-border pt-4">
              <h3 className="text-ui font-medium">Move queries from Trino to DuckDB</h3>
              <FieldGrid>
                <FormField label="Queries that DuckDB can answer for less">
                  {(control) => (
                    <Select value={f.mode} onValueChange={(v) => set({ mode: v as Move })}>
                      <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                      <SelectContent>{MOVES.map(([id, label]) => <SelectItem key={id} value={id}>{label}</SelectItem>)}</SelectContent>
                    </Select>
                  )}
                </FormField>
                <FormField label="Largest query (GB read)" error={gbOk ? undefined : "Enter more than 0, up to 1000"}>
                  {(control) => <Input {...control} inputMode="decimal" value={f.gb} onChange={(e) => set({ gb: e.target.value })} />}
                </FormField>
              </FieldGrid>
              {f.mode !== "off" && unpriced.length > 0 && <InlineAlert tone="warning">Set a price per TB for {unpriced.map((e) => (e === "trino" ? "Trino" : "DuckDB")).join(" and ")}. Without it nothing is moved.</InlineAlert>}
              <ul className="list-disc space-y-1 pl-5 text-xs text-muted-foreground">
                <li>Each query is watched for seven days first. It moves when at least five runs on both engines gave the same result, and none another one.</li>
                <li>After that, one run in twenty stays on Trino and is compared again.</li>
                <li>A comparison runs the query on DuckDB once more, at most once an hour for each query that is watched.</li>
                <li>Queries with functions that may differ between the two engines stay on Trino.</li>
                <li>If DuckDB fails or gives a value that cannot be passed on exactly, Trino answers.</li>
              </ul>
            </section>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!minutesOk || !gbOk}>Save</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
