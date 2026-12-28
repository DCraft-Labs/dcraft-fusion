import { useState } from "react";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { FieldGrid, FormField } from "@/pages/connectors/components/FormField";
import { useSaveTableRule } from "../api";
import type { UpkeepSettings } from "../types";
import type { UpkeepTableDetail } from "./api";

const DEFAULTS: UpkeepSettings = { enabled: false, target_file_mb: 256, keep_snapshots: 20, keep_days: 5, interval_minutes: 60, max_snapshots: 2000, sort_by: [] };

type NumberKey = Exclude<keyof UpkeepSettings, "enabled" | "sort_by">;
const NONE = "-";

const FIELDS: { key: NumberKey; label: string; hint: string; min: number; max?: number }[] = [
  { key: "interval_minutes", label: "Look every (minutes)", hint: "How often the table is measured and small files are merged.", min: 5 },
  { key: "target_file_mb", label: "File size (MB)", hint: "Small files are merged to about this size.", min: 16, max: 2048 },
  { key: "keep_days", label: "Keep old versions for (days)", hint: "Queries can go back this far in time.", min: 1 },
  { key: "keep_snapshots", label: "Always keep (versions)", hint: "The newest versions stay, however old they are.", min: 1 },
  { key: "max_snapshots", label: "At most (versions)", hint: "All versions are listed in a file that every commit writes again. Above this number the oldest go, however young they are. 0: no limit.", min: 0 },
];

/** Mounted again, with a key, when other settings arrive. */
export function UpkeepSettingsForm({ tableRef, settings, columns, proposal, limited }: {
  tableRef: string;
  settings: UpkeepSettings | null;
  /** By which files can be sorted. */
  columns: string[];
  proposal: UpkeepTableDetail["sort_proposal"];
  /** False where a limit of versions has no meaning (Nessie lists one version per file). */
  limited: boolean;
}) {
  const saved = { ...DEFAULTS, ...settings };
  const fields = FIELDS.filter((f) => limited || f.key !== "max_snapshots");
  const [sortBy, setSortBy] = useState<string[]>(saved.sort_by ?? []);
  const [enabled, setEnabled] = useState(saved.enabled);
  const [text, setText] = useState(() => Object.fromEntries(FIELDS.map((f) => [f.key, String(saved[f.key])])) as Record<NumberKey, string>);
  const [confirming, setConfirming] = useState(false);
  const save = useSaveTableRule();

  const next = { ...saved, enabled, sort_by: sortBy, ...Object.fromEntries(FIELDS.map((f) => [f.key, Number(text[f.key])])) } as UpkeepSettings;
  const errorOf = ({ key, min, max }: (typeof FIELDS)[number]) => {
    const n = next[key];
    if (!text[key].trim() || !Number.isInteger(n)) return "Enter a whole number";
    if (n === undefined || n < min) return `At least ${min}`;
    if (max !== undefined && n > max) return `At most ${max}`;
    return undefined;
  };
  const invalid = FIELDS.some(errorOf);
  const changed = JSON.stringify(next) !== JSON.stringify(saved);
  /** Shorter history deletes versions for good. */
  const deletesMore = enabled && (!saved.enabled || next.keep_days < saved.keep_days || next.keep_snapshots < saved.keep_snapshots
    || (limited && !!next.max_snapshots && (!saved.max_snapshots || next.max_snapshots < saved.max_snapshots)));
  const pick = (at: number, column: string) => setSortBy(column === NONE ? sortBy.slice(0, at) : [...sortBy.slice(0, at), column, ...sortBy.slice(at + 1).filter((c) => c !== column)]);

  const submit = () =>
    save.mutateAsync({ tableRef, change: { upkeep: next } }).then(() => notify.success("Upkeep settings saved"));

  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault();
        if (invalid) return;
        if (deletesMore) setConfirming(true);
        else submit().catch(() => undefined);
      }}
    >
      {save.isError && <InlineAlert tone="error" title="Couldn't save">{formatApiDetail(save.error)}</InlineAlert>}
      <div className="flex items-center gap-3">
        <Switch id="upkeep-enabled" checked={enabled} onCheckedChange={setEnabled} />
        <Label htmlFor="upkeep-enabled">Automatic upkeep</Label>
      </div>
      <FieldGrid>
        {fields.map((f) => (
          <FormField key={f.key} label={f.label} hint={f.hint} error={errorOf(f)}>
            {(control) => (
              <Input {...control} inputMode="numeric" value={text[f.key]} onChange={(e) => setText({ ...text, [f.key]: e.target.value })} />
            )}
          </FormField>
        ))}
      </FieldGrid>
      <div className="space-y-3">
        <FieldGrid>
          {[0, 1].slice(0, sortBy.length + 1).map((at) => (
            <FormField key={at} label={at ? "Then by" : "Sort files by"} optional
              hint={at ? undefined : "Queries that filter on this column read fewer files. It takes effect in partitions that had no new rows for a day, or, where rows always arrive, only inside each merged file."}>
              {(control) => (
                <Select value={sortBy[at] ?? NONE} onValueChange={(v) => v && pick(at, v)}>
                  <SelectTrigger {...control}><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value={NONE}>None</SelectItem>
                    {[...new Set([...columns, ...sortBy])].filter((c) => c === sortBy[at] || !sortBy.slice(0, at).includes(c)).map((c) => <SelectItem key={c} value={c}>{c}</SelectItem>)}
                  </SelectContent>
                </Select>
              )}
            </FormField>
          ))}
        </FieldGrid>
        {proposal && proposal.columns.join() !== sortBy.join() && (
          <p className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
            <span>Suggested: {proposal.columns.join(", ")}. {proposal.reason}.</span>
            <Button type="button" size="sm" variant="outline" onClick={() => setSortBy(proposal.columns)}>Use it</Button>
          </p>
        )}
      </div>
      <Button type="submit" size="sm" disabled={!changed || invalid} loading={save.isPending}>Save settings</Button>
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={saved.enabled ? "Keep fewer old versions?" : "Switch on automatic upkeep?"}
        description={`Versions of ${tableRef} older than ${next.keep_days} days are deleted, except the newest ${next.keep_snapshots}.${limited && next.max_snapshots ? ` At most ${next.max_snapshots} versions stay, however young they are.` : ""} Queries can no longer go back to them. This cannot be undone.`}
        confirmLabel={saved.enabled ? "Keep fewer" : "Switch on"}
        loading={save.isPending}
        onConfirm={submit}
      />
    </form>
  );
}
