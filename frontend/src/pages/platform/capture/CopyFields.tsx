import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import type { CopySettings, CopyWay } from "./api";
import { copyProblem, UNITS, unitOf, WAYS, type Unit } from "./copy-ways";

/** For an input of the type datetime-local, which has no time zone. */
function localTime(iso: string | null): string {
  if (!iso) return "";
  const at = new Date(iso);
  return new Date(at.getTime() - at.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
}

/** What a breaking change is, and what this kind of source can tell about it. */
function waitText(sourceType: string | undefined): string {
  const type = (sourceType ?? "").toLowerCase();
  if (type.startsWith("mongo")) return "MongoDB has no fixed columns: a field only ever comes along, so nothing here can break. A renamed field looks like a new one.";
  const breaking = "A column was removed or renamed, has a type that does not fit, or the key changed.";
  return type.startsWith("oracle") ? `${breaking} Oracle does not say that a column was renamed: it looks like one that was removed and one that is new.` : breaking;
}

interface CopyFieldsProps {
  value: CopySettings;
  onChange: (value: CopySettings) => void;
  notPossible?: Partial<Record<CopyWay, string>>;
  sourceType?: string;
}

export function CopyFields({ value, onChange, notPossible = {}, sourceType }: CopyFieldsProps) {
  const set = (patch: Partial<CopySettings>) => onChange({ ...value, ...patch });
  const minutes = value.repeat_minutes;
  const unit = minutes ? unitOf(minutes) : "days";
  const problem = copyProblem(value);
  const mongo = (sourceType ?? "").toLowerCase().startsWith("mongo");

  return (
    <div className="space-y-5">
      <fieldset className="space-y-2.5">
        <legend className="mb-2 text-ui font-medium text-foreground">What to copy</legend>
        {WAYS.map(({ way, label, text }) => (
          <label key={way} className="flex items-start gap-2.5 text-ui">
            <input
              type="radio"
              name="copy-way"
              className="mt-0.5 size-4 shrink-0 accent-primary"
              checked={value.copy_mode === way}
              disabled={!!notPossible[way] && value.copy_mode !== way}
              onChange={() => set({ copy_mode: way, ...(way !== "once" && { repeat_minutes: null, next_copy_at: null }) })}
            />
            <span className="min-w-0">
              <span className="text-foreground">{label}</span>
              <span className="block text-xs text-muted-foreground">{notPossible[way] || text}</span>
            </span>
          </label>
        ))}
      </fieldset>

      {value.copy_mode === "changes" && (
        <InlineAlert tone="warning" title="Rows that exist now will be missing">
          A row appears at the destination when it changes the next time, so counts and sums will not match the source. Changes made while the
          connection is paused are missing too.
        </InlineAlert>
      )}

      {value.copy_mode === "once" && (
        <div className="space-y-3">
          <label className="flex items-center gap-2.5 text-ui">
            <input
              type="checkbox"
              className="size-4 rounded border-border-strong accent-primary"
              checked={minutes !== null}
              onChange={(e) => set({ repeat_minutes: e.target.checked ? UNITS.days : null, next_copy_at: null })}
            />
            Repeat the copy
          </label>
          {minutes !== null && (
            <div className="grid gap-3 sm:grid-cols-[7rem_9rem_minmax(0,16rem)]">
              <div className="space-y-1.5">
                <Label htmlFor="copy-every">Every</Label>
                <Input
                  id="copy-every"
                  type="number"
                  min={1}
                  aria-invalid={!!problem}
                  value={minutes ? minutes / UNITS[unit] : ""}
                  onChange={(e) => set({ repeat_minutes: Math.round(Number(e.target.value) * UNITS[unit]), next_copy_at: null })}
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="copy-unit">Unit</Label>
                <Select value={unit} onValueChange={(to) => set({ repeat_minutes: Math.max(1, Math.round((minutes || 0) / UNITS[unit])) * UNITS[to as Unit], next_copy_at: null })}>
                  <SelectTrigger id="copy-unit"><SelectValue /></SelectTrigger>
                  <SelectContent>{Object.keys(UNITS).map((u) => <SelectItem key={u} value={u}>{u}</SelectItem>)}</SelectContent>
                </Select>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="copy-next" optional>Next copy</Label>
                <Input
                  id="copy-next"
                  type="datetime-local"
                  value={localTime(value.next_copy_at)}
                  onChange={(e) => set({ next_copy_at: e.target.value ? new Date(e.target.value).toISOString() : null })}
                />
              </div>
            </div>
          )}
          {problem && <p className="text-xs text-destructive">{problem}</p>}
        </div>
      )}

      <fieldset className="space-y-2.5">
        <legend className="mb-1 text-ui font-medium text-foreground">When a table changes in a way that can break its readers</legend>
        <p className="text-xs text-muted-foreground">{waitText(sourceType)}</p>
        <label className="flex items-start gap-2.5 text-ui">
          <input type="radio" name="copy-breaking" className="mt-0.5 size-4 shrink-0 accent-primary" checked={value.on_breaking_change === "continue"} onChange={() => set({ on_breaking_change: "continue" })} />
          <span>Go on, and tell me</span>
        </label>
        <label className="flex items-start gap-2.5 text-ui">
          <input type="radio" name="copy-breaking" className="mt-0.5 size-4 shrink-0 accent-primary" checked={value.on_breaking_change === "hold"} disabled={mongo && value.on_breaking_change !== "hold"} onChange={() => set({ on_breaking_change: "hold" })} />
          <span className="min-w-0">
            Wait until I decide
            <span className="block text-xs text-muted-foreground">
              Every connection of the same source waits too, because they share one log. The place in the log is kept, but only as long as the source keeps its log.
            </span>
          </span>
        </label>
      </fieldset>
    </div>
  );
}
