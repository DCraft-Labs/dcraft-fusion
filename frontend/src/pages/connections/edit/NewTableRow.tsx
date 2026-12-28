import { ChevronDown, ChevronRight } from "lucide-react";
import { cn } from "@/lib/utils";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ColumnTransformRow } from "../components/TransformEditor";
import { buildTransformSpec } from "../components/transform-steps";
import { PreviewBar } from "@/pages/platform/connect/StepPreview";
import { CursorSelect } from "../components/CursorSelect";
import { arriving, choicePayload, isCopied } from "../components/column-choice";
import { ColumnChoicePanel } from "../components/ColumnChoicePanel";
import { keyColumns, type NewTable, type SourceTable, type TableRules } from "./model";

interface NewTableRowProps {
  table: SourceTable;
  rules: TableRules;
  destTable: string;
  checked: boolean;
  cfg: NewTable;
  onCheck: (checked: boolean) => void;
  onChange: (cfg: NewTable) => void;
}

export function NewTableRow({ table, rules, destTable, checked, cfg, onCheck, onChange: save }: NewTableRowProps) {
  const keys = keyColumns(table.columns);
  const onChange = (patch: Partial<NewTable>) => save({ ...cfg, ...patch });

  return (
    <div>
      <div
        className={cn(
          "flex cursor-pointer items-center gap-3 px-4 py-2.5 transition-colors hover:bg-surface-1",
          checked && "bg-surface-1/60",
        )}
        onClick={() => onCheck(!checked)}
      >
        <input
          type="checkbox"
          checked={checked}
          aria-label={`Add ${table.key}`}
          onChange={(e) => onCheck(e.target.checked)}
          className="size-4 rounded border-border-strong accent-primary"
          onClick={(e) => e.stopPropagation()}
        />
        <button
          type="button"
          className="flex items-center text-muted-foreground hover:text-foreground disabled:opacity-30"
          disabled={!checked}
          aria-label={cfg.expanded ? `Collapse ${table.key}` : `Expand ${table.key}`}
          aria-expanded={checked && cfg.expanded}
          onClick={(e) => {
            e.stopPropagation();
            onChange({ expanded: !cfg.expanded });
          }}
        >
          {cfg.expanded ? (
            <ChevronDown className="size-4" />
          ) : (
            <ChevronRight className="size-4" />
          )}
        </button>
        <span className="min-w-0 flex-1 basis-44 break-all font-mono text-ui font-medium text-foreground sm:basis-0 sm:truncate">
          {table.schema ? <span className="text-muted-foreground">{table.schema}.</span> : null}
          {table.table}
        </span>
        <span className="text-xs text-muted-foreground">
          PK: <span className="font-mono text-foreground/90">{keyColumns(table.columns).join(", ") || "—"}</span>
        </span>
      </div>

      {checked && cfg.expanded && (
        <div className="border-t border-border-subtle bg-surface-1/40">
          <div className="grid grid-cols-1 gap-3 border-b border-border-subtle px-4 py-3 sm:grid-cols-2">
            <div className="space-y-1">
              <Label htmlFor={`new-dest-${table.key}`} className="text-xs text-muted-foreground">Destination table</Label>
              <Input
                id={`new-dest-${table.key}`}
                className="h-8 font-mono text-xs"
                value={cfg.dest_table}
                onChange={(e) => onChange({ dest_table: e.target.value })}
                placeholder={destTable}
              />
            </div>
            <div className="space-y-1">
              <Label htmlFor={`new-schema-${table.key}`} className="text-xs text-muted-foreground">Destination schema</Label>
              <Input
                id={`new-schema-${table.key}`}
                className="h-8 font-mono text-xs"
                value={cfg.dest_schema}
                onChange={(e) => onChange({ dest_schema: e.target.value })}
                placeholder={table.schema || "From the destination"}
              />
            </div>
            {rules.cursor && (
              <CursorSelect
                id={`new-cursor-${table.key}`}
                columns={table.columns}
                value={cfg.cursor_field ?? ""}
                required={rules.cursor === "required"}
                onChange={(cursor_field) => onChange({ cursor_field })}
              />
            )}
          </div>

          {keys.length > 0 && (
            <div className="flex flex-wrap items-center gap-2 border-b border-border-subtle px-4 py-2.5 text-xs">
              <span className="text-muted-foreground">Primary keys:</span>
              {table.columns.map((col) => {
                const curPKs =
                  cfg.primary_keys.length > 0
                    ? cfg.primary_keys
                    : keys;
                return (
                  <label
                    key={col.column_name}
                    className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-border bg-card px-2 py-0.5 hover:bg-surface-3"
                  >
                    <input
                      type="checkbox"
                      className="size-3.5 rounded accent-primary"
                      checked={curPKs.includes(col.column_name)}
                      onChange={(e) => {
                        const cur =
                          cfg.primary_keys.length > 0
                            ? cfg.primary_keys
                            : keys;
                        onChange({
                          primary_keys: e.target.checked
                            ? [...cur, col.column_name]
                            : cur.filter((k) => k !== col.column_name),
                        });
                      }}
                    />
                    <code className="font-mono">{col.column_name}</code>
                  </label>
                );
              })}
            </div>
          )}

          <ColumnChoicePanel
            id={`new-${table.key}`}
            columns={table.columns}
            keys={[...(cfg.primary_keys.length > 0 ? cfg.primary_keys : keys), ...(cfg.cursor_field ? [cfg.cursor_field] : [])]}
            rule={rules.columns}
            value={cfg.choice}
            onChange={(choice) => onChange({ choice })}
          />

          {cfg.columns.length > 0 && (
            <div>
              {cfg.columns.map((col, ci) => cfg.choice && !isCopied(cfg.choice, col.column_name) ? null : (
                <ColumnTransformRow
                  key={col.column_name}
                  col={col}
                  by={rules.runBy}
                  onUpdate={(updated) => {
                    const cols = [...cfg.columns];
                    cols[ci] = updated;
                    onChange({ columns: cols });
                  }}
                />
              ))}
              <PreviewBar
                table={table.table}
                toPostgres={rules.runBy === "postgres"}
                question={() => ({
                  connection_id: rules.connectionId,
                  source_schema_name: table.schema || undefined,
                  source_table_name: table.table,
                  primary_keys: cfg.primary_keys.length ? cfg.primary_keys : keys,
                  cursor_field: cfg.cursor_field || undefined,
                  transform_steps: buildTransformSpec(arriving(cfg.columns, cfg.choice)) ?? {},
                  ...choicePayload(cfg.choice),
                })}
              />
            </div>
          )}

        </div>
      )}
    </div>
  );
}
