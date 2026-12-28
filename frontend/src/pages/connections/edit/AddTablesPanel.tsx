import { formatApiDetail } from "@/lib/api-errors";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import { TableWarning } from "@/pages/platform/capture/TableWarning";
import { NewTableRow } from "./NewTableRow";
import type { NewTable, SourceTable, TableRules } from "./model";

interface AddTablesPanelProps {
  /** Tables of the source that are not in the connection yet. */
  tables: SourceTable[];
  rules: TableRules;
  /** The destination table used when none is entered. */
  destTableFor: (table: SourceTable) => string;
  /** False when the source has no list of tables at all. */
  discovered: boolean;
  selected: Record<string, boolean>;
  onSelect: (selected: Record<string, boolean>) => void;
  settings: Record<string, NewTable>;
  onSettings: (key: string, settings: NewTable) => void;
  onAdd: () => void;
  adding: boolean;
  sourceId?: string;
  error: unknown;
}

export function AddTablesPanel(props: AddTablesPanelProps) {
  const { tables, rules, destTableFor, discovered, selected, onSelect, settings, onSettings, onAdd, adding, sourceId, error } = props;
  const count = Object.values(selected).filter(Boolean).length;
  const open = rules.cursor === "required" ? tables.find((t) => selected[t.key] && !settings[t.key]?.cursor_field) : undefined;

  return (
    <Section
      variant="panel"
      flush
      title="Add tables from source"
      actions={
        <div className="flex flex-wrap items-center gap-2">
          <span className="num text-xs text-muted-foreground">{count} selected</span>
          <Button
            size="sm"
            disabled={count === 0 || !!open}
            aria-describedby={open ? "add-blocked" : undefined}
            loading={adding}
            onClick={() => onAdd()}
          >
            Add {count} {count === 1 ? "table" : "tables"}
          </Button>
        </div>
      }
    >
      {error != null && (
        <div className="p-4">
          <InlineAlert tone="error" title="Could not add tables">
            {formatApiDetail(error)}
          </InlineAlert>
        </div>
      )}

      {count > 0 && (
        <div className="p-4 empty:hidden">
          <TableWarning sourceId={sourceId} tables={tables.filter((t) => selected[t.key]).map((t) => ({ schema: t.schema, name: t.table }))} />
        </div>
      )}

      {open && (
        <p id="add-blocked" className="px-4 pt-3 text-ui text-muted-foreground">
          Expand {open.key} and choose its cursor column to continue.
        </p>
      )}

      {!discovered ? (
        <p className="p-6 text-center text-ui text-muted-foreground">
          No tables discovered. Run Discover tables on the source first.
        </p>
      ) : tables.length === 0 ? (
        <p className="p-6 text-center text-ui text-muted-foreground">
          All discovered tables are already added.
        </p>
      ) : (
        <div>
          <div className="flex items-center gap-2.5 border-b border-border-subtle px-4 py-2.5">
            <input
              type="checkbox"
              id="select-all-new"
              className="size-4 rounded border-border-strong accent-primary"
              checked={tables.every((t) => selected[t.key])}
              onChange={(e) => {
                const next: Record<string, boolean> = {};
                if (e.target.checked) tables.forEach((t) => { next[t.key] = true; });
                onSelect(next);
              }}
            />
            <Label htmlFor="select-all-new">Select all ({tables.length})</Label>
          </div>
          <div className="divide-y divide-border-subtle">
            {tables.map((t) => (
              <NewTableRow
                key={t.key}
                table={t}
                rules={rules}
                destTable={destTableFor(t)}
                checked={!!selected[t.key]}
                cfg={settings[t.key] ?? { dest_table: "", dest_schema: "", primary_keys: [], columns: t.columns, expanded: false }}
                onCheck={(checked) => onSelect({ ...selected, [t.key]: checked })}
                onChange={(cfg) => onSettings(t.key, cfg)}
              />
            ))}
          </div>
        </div>
      )}
    </Section>
  );
}
