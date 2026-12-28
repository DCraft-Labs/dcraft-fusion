import { useId, useState } from "react";
import { Plus, X, KeyRound } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Badge } from "@/components/ui/badge";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import { cn } from "@/lib/utils";
import {
  COLUMN_TYPES,
  textOperations,
  makeStepId,
  MASKS,
  TRANSFORM_LABEL,
  type ColumnMeta,
  type JsonField,
  type StepsRunBy,
  type TransformStep,
  type TransformType,
} from "./transform-steps";

/** A saved value that is not offered any more must still be shown. */
const offered = (options: string[], saved?: string) => (saved && !options.includes(saved) ? [...options, saved] : options);

function Hint({ children }: { children: string }) {
  return <p className="text-xs text-muted-foreground sm:col-span-2">{children}</p>;
}

function JsonFields({ fields, onChange }: { fields: JsonField[]; onChange: (fields: JsonField[]) => void }) {
  const replace = (index: number, patch: Partial<JsonField>) =>
    onChange(fields.map((f, i) => (i === index ? { ...f, ...patch } : f)));
  return (
    <div className="space-y-2 sm:col-span-2">
      {fields.map((field, i) => (
        <div key={i} className="flex items-center gap-2">
          <Input
            className="h-8 min-w-0 flex-1 font-mono text-xs"
            value={field.name}
            aria-label={`Field ${i + 1}`}
            placeholder="amount"
            onChange={(e) => replace(i, { name: e.target.value })}
          />
          <Select value={field.type} onValueChange={(type) => replace(i, { type })}>
            <SelectTrigger className="h-8 w-28 text-xs" aria-label={`Type of field ${i + 1}`}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {offered(COLUMN_TYPES, field.type).map((t) => (
                <SelectItem key={t} value={t}>{t}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button
            type="button"
            variant="ghost"
            size="icon-xs"
            aria-label={`Remove field ${i + 1}`}
            onClick={() => onChange(fields.filter((_, at) => at !== i))}
          >
            <X />
          </Button>
        </div>
      ))}
      <Button type="button" size="xs" variant="outline" onClick={() => onChange([...fields, { name: "", type: "string" }])}>
        <Plus />
        Add field
      </Button>
    </div>
  );
}

function TransformStepEditor({
  step,
  col,
  by,
  onChange,
  onRemove,
}: {
  step: TransformStep;
  col: ColumnMeta;
  by: StepsRunBy;
  onChange: (updated: TransformStep) => void;
  onRemove: () => void;
}) {
  const set = (patch: Partial<TransformStep>) => onChange({ ...step, ...patch });
  const param = (key: string, otherwise = "") => String(step.params?.[key] ?? otherwise);
  const uid = useId();

  return (
    <div className="space-y-2.5 rounded-md border border-border bg-surface-1 p-3 text-xs">
      <div className="flex items-center justify-between gap-2">
        <Badge variant="secondary">{TRANSFORM_LABEL[step.type] ?? step.type}</Badge>
        <Button
          type="button"
          variant="ghost"
          size="icon-xs"
          onClick={onRemove}
          aria-label={`Remove ${TRANSFORM_LABEL[step.type] ?? step.type}`}
        >
          <X />
        </Button>
      </div>

      <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
        {step.type !== "json_flatten_child" && step.type !== "json_flatten_inline" && (
          <div className="space-y-1">
            <Label htmlFor={`out-${uid}`} className="text-xs text-muted-foreground">Output column</Label>
            <Input id={`out-${uid}`}
              className="h-8 font-mono text-xs"
              value={step.output_column}
              onChange={(e) => set({ output_column: e.target.value })}
              placeholder={col.column_name}
            />
          </div>
        )}

        {step.type === "cast" && (
          <div className="space-y-1">
            <Label htmlFor={`cast-${uid}`} className="text-xs text-muted-foreground">Cast to</Label>
            <Select value={step.to_type || "string"} onValueChange={(v) => set({ to_type: v })}>
              <SelectTrigger id={`cast-${uid}`} className="h-8 text-xs">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {offered(COLUMN_TYPES, step.to_type).map((t) => (
                  <SelectItem key={t} value={t}>
                    {t}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        )}

        {step.type === "string_op" && (
          <div className="space-y-1">
            <Label htmlFor={`op-${uid}`} className="text-xs text-muted-foreground">Operation</Label>
            <Select value={step.op || "upper"} onValueChange={(v) => set({ op: v })}>
              <SelectTrigger id={`op-${uid}`} className="h-8 text-xs">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {offered(textOperations(by), step.op).map((o) => (
                  <SelectItem key={o} value={o}>
                    {o}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        )}

        {step.type === "string_op" && step.op === "substring" && (
          <>
            <div className="space-y-1">
              <Label htmlFor={`start-${uid}`} className="text-xs text-muted-foreground">Start</Label>
              <Input id={`start-${uid}`}
                className="h-8 text-xs"
                type="number"
                min="1"
                value={param("start", "1")}
                onChange={(e) =>
                  set({ params: { ...step.params, start: parseInt(e.target.value, 10) || 1 } })
                }
              />
            </div>
            <div className="space-y-1">
              <Label htmlFor={`length-${uid}`} className="text-xs text-muted-foreground">Length</Label>
              <Input id={`length-${uid}`}
                className="h-8 text-xs"
                type="number"
                value={param("length")}
                onChange={(e) =>
                  set({
                    params: { ...step.params, length: parseInt(e.target.value, 10) || undefined },
                  })
                }
              />
            </div>
          </>
        )}

        {step.type === "string_op" && step.op === "replace" && (
          <>
            <div className="space-y-1">
              <Label htmlFor={`from-${uid}`} className="text-xs text-muted-foreground">Text to replace</Label>
              <Input id={`from-${uid}`}
                className="h-8 text-xs"
                value={param("from")}
                onChange={(e) => set({ params: { ...step.params, from: e.target.value } })}
              />
            </div>
            <div className="space-y-1">
              <Label htmlFor={`to-${uid}`} className="text-xs text-muted-foreground">Replace with</Label>
              <Input id={`to-${uid}`}
                className="h-8 text-xs"
                value={param("to")}
                onChange={(e) => set({ params: { ...step.params, to: e.target.value } })}
                placeholder="Nothing"
              />
            </div>
          </>
        )}

        {step.type === "math_op" && (
          <div className="space-y-1">
            <Label htmlFor={`math-${uid}`} className="text-xs text-muted-foreground">Expression</Label>
            <Input id={`math-${uid}`}
              className="h-8 font-mono text-xs"
              value={step.expression || ""}
              onChange={(e) => set({ expression: e.target.value })}
              placeholder="amount * 1.18"
            />
          </div>
        )}

        {step.type === "mask" && (
          <div className="space-y-1">
            <Label htmlFor={`mask-${uid}`} className="text-xs text-muted-foreground">Strategy</Label>
            <Select value={step.strategy || "last4"} onValueChange={(v) => set({ strategy: v })}>
              <SelectTrigger id={`mask-${uid}`} className="h-8 text-xs">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {MASKS.map((m) => (
                  <SelectItem key={m.value} value={m.value}>{m.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        )}

        {step.type === "mask" && <Hint>{`${MASKS.find((m) => m.value === (step.strategy || "last4"))?.detail}.`}</Hint>}
        {step.type === "math_op" && <Hint>The result is stored as a decimal number (double).</Hint>}

        {step.type === "expression" && (
            <div className="space-y-1 sm:col-span-2">
              <Label htmlFor={`sql-${uid}`} className="text-xs text-muted-foreground">SQL expression</Label>
              <Input id={`sql-${uid}`}
                className="h-8 font-mono text-xs"
                value={step.expression || ""}
                onChange={(e) => set({ expression: e.target.value })}
                placeholder="CASE WHEN amount > 0 THEN 'pos' ELSE 'neg' END"
              />
              <p className="text-xs text-muted-foreground">
                {by === "connect" ? "CASE, COALESCE, CONCAT, SUBSTRING, ROUND and similar functions work. The preview tells you when one does not." : "Written in DuckDB SQL."}
              </p>
            </div>
        )}

        {step.type === "json_extract" && (
          <div className="space-y-1">
            <Label htmlFor={`path-${uid}`} className="text-xs text-muted-foreground">JSON path</Label>
            <Input id={`path-${uid}`}
              className="h-8 font-mono text-xs"
              value={param("json_path") || "$"}
              onChange={(e) => set({ params: { ...step.params, json_path: e.target.value } })}
              placeholder="$.amount"
            />
          </div>
        )}

        {step.type === "json_flatten_inline" && (
          <>
            <JsonFields fields={step.fields ?? []} onChange={(fields) => set({ fields })} />
            <Hint>{`Each field becomes a column named ${col.column_name}_<field>. ${col.column_name} itself stays.`}</Hint>
          </>
        )}

        {step.type === "json_flatten_child" && (
          <>
            <div className="space-y-1">
              <Label htmlFor={`child-${uid}`} className="text-xs text-muted-foreground">Child table</Label>
              <Input id={`child-${uid}`}
                className="h-8 font-mono text-xs"
                value={step.child_table || ""}
                onChange={(e) => set({ child_table: e.target.value })}
                placeholder={`${col.column_name}_items`}
              />
            </div>
            <div className="space-y-1">
              <Label htmlFor={`parent-${uid}`} className="text-xs text-muted-foreground">Key of the parent row</Label>
              <Input id={`parent-${uid}`}
                className="h-8 font-mono text-xs"
                value={step.parent_pk || ""}
                onChange={(e) => set({ parent_pk: e.target.value })}
                placeholder="The table's primary key"
              />
            </div>
            <Hint>The column must hold a JSON list. Each item becomes one row of the child table.</Hint>
          </>
        )}
      </div>
    </div>
  );
}

export function ColumnTransformRow({
  col,
  by = "lake",
  onUpdate,
}: {
  col: ColumnMeta;
  by?: StepsRunBy;
  onUpdate: (updated: ColumnMeta) => void;
}) {
  const [addingType, setAddingType] = useState<TransformType | "">("");

  const addTransform = () => {
    if (!addingType) return;
    const step: TransformStep = {
      id: makeStepId(),
      type: addingType,
      output_column: col.column_name,
      ...(addingType === "json_flatten_inline" ? { fields: [{ name: "", type: "string" }] } : {}),
    };
    onUpdate({ ...col, transforms: [...col.transforms, step] });
    setAddingType("");
  };

  return (
    <div
      className={cn(
        "border-b border-border-subtle px-4 py-2.5 last:border-b-0",
        col.transforms.length > 0 && "bg-surface-1/60",
      )}
    >
      <div className="grid grid-cols-1 gap-2 md:grid-cols-[minmax(10rem,13rem)_minmax(6rem,8rem)_1fr] md:items-start md:gap-3">
        <div className="flex min-w-0 items-center gap-1.5 pt-0.5">
          {col.is_primary_key && (
            <KeyRound className="size-3.5 shrink-0 text-warning" aria-label="Primary key" />
          )}
          <span className="truncate font-mono text-ui font-medium text-foreground" title={col.column_name}>
            {col.column_name}
          </span>
          <Badge variant={col.is_json_candidate ? "info" : "mono"} className="ml-auto min-w-0 shrink overflow-hidden md:hidden">
            <span className="truncate" title={col.data_type}>{col.data_type}</span>
          </Badge>
        </div>

        <div className="hidden pt-0.5 md:block">
          <Badge variant={col.is_json_candidate ? "info" : "mono"}>
            <span className="truncate" title={col.data_type}>{col.data_type}</span>
          </Badge>
        </div>

        <div className="min-w-0 space-y-2">
          {col.transforms.map((step, si) => (
            <TransformStepEditor
              key={step.id}
              step={step}
              col={col}
              by={by}
              onChange={(updated) => {
                const next = [...col.transforms];
                next[si] = updated;
                onUpdate({ ...col, transforms: next });
              }}
              onRemove={() =>
                onUpdate({ ...col, transforms: col.transforms.filter((_, i) => i !== si) })
              }
            />
          ))}

          <div className="flex flex-wrap items-center gap-2">
            <Select value={addingType} onValueChange={(v) => setAddingType(v as TransformType)}>
              <SelectTrigger className="h-8 w-full text-xs sm:w-56" aria-label={`Add a transform to ${col.column_name}`}>
                <SelectValue placeholder="Add transform" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="cast">Cast type</SelectItem>
                <SelectItem value="string_op">String operation</SelectItem>
                <SelectItem value="math_op">Math expression</SelectItem>
                <SelectItem value="mask">Mask</SelectItem>
                {col.is_json_candidate && <SelectItem value="json_extract">JSON extract</SelectItem>}
                {col.is_json_candidate && (
                  <SelectItem value="json_flatten_inline">Flatten JSON (inline)</SelectItem>
                )}
                {col.is_json_candidate && by === "lake" && (
                  <SelectItem value="json_flatten_child">Flatten JSON (child table)</SelectItem>
                )}
                <SelectItem value="expression">SQL expression</SelectItem>
              </SelectContent>
            </Select>
            {addingType && (
              <Button type="button" size="sm" variant="outline" onClick={addTransform}>
                <Plus />
                Add
              </Button>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
