import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import type { ColumnMeta } from "./transform-steps";

const NONE = "__none__";

interface CursorSelectProps {
  id: string;
  columns: ColumnMeta[];
  value: string;
  required: boolean;
  onChange: (column: string) => void;
}

/** The column that new and changed rows are found by, for sources without a change log. */
export function CursorSelect({ id, columns, value, required, onChange }: CursorSelectProps) {
  const known = columns.some((c) => c.column_name === value);
  return (
    <div className="space-y-1">
      <Label htmlFor={id} className="text-xs text-muted-foreground" required={required}>
        Cursor column
      </Label>
      <Select value={value || (required ? "" : NONE)} onValueChange={(v) => onChange(v === NONE ? "" : v)}>
        <SelectTrigger id={id} className="h-8 font-mono text-xs" aria-describedby={`${id}-hint`}>
          <SelectValue placeholder="Choose a column" />
        </SelectTrigger>
        <SelectContent>
          {!required && <SelectItem value={NONE}>None</SelectItem>}
          {value && !known && <SelectItem value={value}>{value}</SelectItem>}
          {columns.map((c) => (
            <SelectItem key={c.column_name} value={c.column_name}>
              {c.column_name}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <p id={`${id}-hint`} className="text-xs text-muted-foreground">
        Must grow with every change, such as an update time.
      </p>
    </div>
  );
}
