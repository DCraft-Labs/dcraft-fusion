import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { ALL_COLUMNS, isCopied, type ChoiceRule, type ColumnChoice, type SavedChoice } from "./column-choice";
import type { ColumnMeta } from "./transform-steps";

interface ColumnChoicePanelProps {
  id: string;
  columns: ColumnMeta[];
  keys: string[];
  /** Undefined while it is not known yet. */
  rule?: ChoiceRule;
  value?: ColumnChoice;
  /** What the server has, for a table that exists already. */
  saved?: SavedChoice;
  /** The table was copied before, so a change loads it again. */
  copied?: boolean;
  onChange: (choice: ColumnChoice) => void;
}

/** Leaves columns out and renames them, before they leave the capture worker. */
export function ColumnChoicePanel({ id, columns, keys, rule, value = ALL_COLUMNS, saved, copied, onChange }: ColumnChoicePanelProps) {
  if (!rule || columns.length === 0) return null;
  if (!rule.possible) {
    return <p className="border-b border-border-subtle px-4 py-2.5 text-xs text-muted-foreground">{rule.reason}</p>;
  }
  const some = value.columns !== null;
  const chosen = value.columns ?? columns.map((c) => c.column_name);
  const copy = (column: string, on: boolean) =>
    onChange({ ...value, columns: on ? [...chosen, column] : chosen.filter((c) => c !== column) });
  const known = new Set(columns.map((c) => c.column_name));
  const unseen = value.columns?.filter((c) => !known.has(c)) ?? [];

  return (
    <fieldset className="space-y-3 border-b border-border-subtle px-4 py-3">
      <legend className="sr-only">Columns to copy</legend>
      {saved?.never_applied && (
        <InlineAlert tone="warning" title="The saved choice of columns was never applied">
          An older version stored it, but copied every column. Choose again and save to apply it.
        </InlineAlert>
      )}
      <div className="flex flex-wrap items-center gap-x-5 gap-y-2 text-ui">
        <label className="inline-flex items-center gap-2">
          <input type="radio" name={`columns-${id}`} className="accent-primary" checked={!some} onChange={() => onChange({ ...value, columns: null })} />
          Copy every column, also ones added later
        </label>
        <label className="inline-flex items-center gap-2">
          <input type="radio" name={`columns-${id}`} className="accent-primary" checked={some} onChange={() => onChange({ ...value, columns: chosen })} />
          Copy only the columns I choose
        </label>
      </div>
      <ul className="divide-y divide-border-subtle rounded-md border border-border-subtle">
        {columns.map(({ column_name: column, data_type }) => {
          const isKey = keys.includes(column);
          const on = isCopied(value, column);
          return (
            <li key={column} className="grid grid-cols-[1.25rem_minmax(0,1fr)] items-center gap-x-2 gap-y-1.5 px-3 py-1.5 sm:grid-cols-[1.25rem_minmax(0,1fr)_7rem_minmax(0,14rem)]">
              <input
                type="checkbox"
                id={`copy-${id}-${column}`}
                className="size-4 rounded border-border-strong accent-primary"
                checked={on}
                disabled={!some || (isKey && on)}
                onChange={(e) => copy(column, e.target.checked)}
              />
              <label htmlFor={`copy-${id}-${column}`} className="break-all font-mono text-xs">
                {column}
                {isKey && <span className="ml-2 font-sans text-muted-foreground">key</span>}
              </label>
              <span className="hidden truncate font-mono text-xs text-muted-foreground sm:block">{data_type}</span>
              {on && !isKey ? (
                <Input
                  aria-label={`Name of ${column} at the destination`}
                  className="col-span-2 h-7 font-mono text-xs sm:col-span-1"
                  value={value.renames[column] ?? ""}
                  placeholder={column}
                  onChange={(e) => onChange({ ...value, renames: { ...value.renames, [column]: e.target.value } })}
                />
              ) : (
                <span className="col-span-2 text-xs text-muted-foreground sm:col-span-1">{on ? "Keeps its name" : "Not copied"}</span>
              )}
            </li>
          );
        })}
      </ul>
      {unseen.length > 0 && (
        <p className="text-xs text-muted-foreground">
          Also chosen, but not seen at the source now: <span className="font-mono">{unseen.join(", ")}</span>
        </p>
      )}
      {some && (
        <p className="text-xs text-muted-foreground">
          A column that is left out never leaves the capture worker. A column added at the source later is not copied until you choose it here.
        </p>
      )}
      {copied && (
        <p className="text-xs text-muted-foreground">
          Saving another choice loads this table again. Columns you leave out now become empty in the destination; older
          snapshots, backups and unread dead letters keep their values until they expire.
        </p>
      )}
      {(saved?.emptied.length ?? 0) > 0 && (
        <p className="text-xs text-muted-foreground">
          Empty since an earlier change: <span className="font-mono">{saved!.emptied.join(", ")}</span>
        </p>
      )}
    </fieldset>
  );
}
