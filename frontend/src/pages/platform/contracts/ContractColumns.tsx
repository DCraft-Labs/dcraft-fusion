import { Trash2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { ACTION, EMPTY_TEXT, TYPES, type Column, type RowAction } from "./api";

interface Props {
  columns: Column[];
  keys: string[];
  readOnly: boolean;
  onColumns: (columns: Column[]) => void;
  onKeys: (keys: string[]) => void;
}

/** One block for each column the contract speaks about. */
export function ContractColumns({ columns, keys, readOnly, onColumns, onKeys }: Props) {
  const change = (i: number, part: Partial<Column>) => onColumns(columns.map((c, n) => (n === i ? { ...c, ...part } : c)));
  const isKey = (name: string) => keys.some((k) => k.toLowerCase() === name.toLowerCase());

  return (
    <ul className="space-y-3">
      {columns.map((c, i) => (
        <li key={c.name} className="space-y-2 rounded-lg border p-3">
          <div className="flex flex-wrap items-center gap-3">
            <span className="min-w-0 flex-1 break-all font-mono text-xs font-medium">{c.name}</span>
            <Select value={c.type ?? "any"} disabled={readOnly} onValueChange={(v) => change(i, { type: v === "any" ? null : v })}>
              <SelectTrigger aria-label={`Type of ${c.name}`} className="w-40"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="any">Any type</SelectItem>
                {TYPES.map((t) => <SelectItem key={t} value={t}>{t}</SelectItem>)}
              </SelectContent>
            </Select>
            <label className="flex items-center gap-2 text-ui">
              <Switch checked={c.required} disabled={readOnly} onCheckedChange={(v) => change(i, { required: v })} aria-label={`${c.name} must have a value`} />
              Must have a value
            </label>
            <label className="flex items-center gap-2 text-ui">
              <input type="checkbox" checked={isKey(c.name)} disabled={readOnly} onChange={(e) => onKeys(e.target.checked ? [...keys, c.name] : keys.filter((k) => k.toLowerCase() !== c.name.toLowerCase()))} />
              Key
            </label>
            {!readOnly && columns.length > 1 && (
              <Button type="button" size="icon" variant="ghost" aria-label={`Leave ${c.name} out of the contract`} onClick={() => { onColumns(columns.filter((_, n) => n !== i)); onKeys(keys.filter((k) => k.toLowerCase() !== c.name.toLowerCase())); }}>
                <Trash2 />
              </Button>
            )}
          </div>
          <div className="grid gap-2 md:grid-cols-4">
            <Textarea
              aria-label={`Allowed values of ${c.name}, one per line`}
              placeholder="Allowed values, one per line. Empty: every value"
              rows={2}
              disabled={readOnly || c.type === "struct" || c.type === "list" || c.type === "binary"}
              value={c.allowed?.join("\n") ?? ""}
              onChange={(e) => change(i, { allowed: e.target.value === "" ? null : e.target.value.split("\n") })}
            />
            <Textarea
              aria-label={`Values ${c.name} must not have, one per line`}
              placeholder={`Values it must not have, one per line. ${EMPTY_TEXT} stands for an empty text`}
              rows={2}
              disabled={readOnly || c.type === "struct" || c.type === "list" || c.type === "binary"}
              value={c.forbidden?.join("\n") ?? ""}
              onChange={(e) => change(i, { forbidden: e.target.value === "" ? null : e.target.value.split("\n") })}
            />
            <Input aria-label={`What ${c.name} means`} placeholder="What it means" maxLength={1000} disabled={readOnly} value={c.description} onChange={(e) => change(i, { description: e.target.value })} />
            <Select value={c.action ?? "table"} disabled={readOnly} onValueChange={(v) => change(i, { action: v === "table" ? null : (v as RowAction) })}>
              <SelectTrigger aria-label={`When a row breaks ${c.name}`}><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="table">As for the whole table</SelectItem>
                {(Object.keys(ACTION) as RowAction[]).map((a) => <SelectItem key={a} value={a}>{ACTION[a]}</SelectItem>)}
              </SelectContent>
            </Select>
          </div>
        </li>
      ))}
    </ul>
  );
}
