import { useId } from "react";
import { type PartitionField, type PartitionTransform } from "@/lib/iceberg-config";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import { X, Plus } from "lucide-react";

interface Props {
  partitionSpec: PartitionField[];
  setPartitionSpec: (spec: PartitionField[]) => void;
  identifierFields: string[];
  setIdentifierFields: (fields: string[]) => void;
  availableColumns: string[];
  sourcePrimaryKeys?: string[];
}

const TRANSFORMS: PartitionTransform[] = [
  "identity",
  "year",
  "month",
  "day",
  "hour",
  "bucket",
  "truncate",
];

export default function StreamIcebergPartitionEditor({
  partitionSpec,
  setPartitionSpec,
  identifierFields,
  setIdentifierFields,
  availableColumns,
  sourcePrimaryKeys = [],
}: Props) {
  const uid = useId();
  const addRow = () =>
    setPartitionSpec([
      ...partitionSpec,
      { source_column: availableColumns[0] ?? "", transform: "day", name: "" },
    ]);
  const updateRow = (i: number, patch: Partial<PartitionField>) =>
    setPartitionSpec(partitionSpec.map((p, idx) => (idx === i ? { ...p, ...patch } : p)));
  const removeRow = (i: number) =>
    setPartitionSpec(partitionSpec.filter((_, idx) => idx !== i));

  return (
    <div className="space-y-4 rounded-lg border border-border bg-surface-1 p-3.5">
      <div>
        <h4 className="text-ui font-semibold text-foreground">Iceberg partition spec</h4>
        <p className="mt-0.5 text-xs text-muted-foreground">
          Prefer <code className="font-mono text-foreground/90">day(event_ts)</code> or{" "}
          <code className="font-mono text-foreground/90">bucket(16-128, pk)</code>. Avoid{" "}
          <code className="font-mono text-foreground/90">hour</code> on high-volume CDC to prevent small files.
        </p>
      </div>

      {partitionSpec.length === 0 ? (
        <p className="text-xs text-muted-foreground">No partition fields (unpartitioned table).</p>
      ) : (
        <div className="space-y-2.5">
          {partitionSpec.map((p, i) => {
            const needsWidth = p.transform === "bucket" || p.transform === "truncate";
            return (
              <div
                key={i}
                className="grid grid-cols-1 gap-2 rounded-md border border-border-subtle bg-card p-2.5 sm:grid-cols-[1fr_1fr_auto_1fr_auto] sm:items-end sm:border-0 sm:bg-transparent sm:p-0"
              >
                <div className="space-y-1">
                  <Label htmlFor={`${uid}-col-${i}`} className="text-xs text-muted-foreground sm:sr-only">Column</Label>
                  <Select
                    value={p.source_column}
                    onValueChange={(v) => updateRow(i, { source_column: v })}
                  >
                    <SelectTrigger id={`${uid}-col-${i}`} className="h-8 text-xs">
                      <SelectValue placeholder="Column" />
                    </SelectTrigger>
                    <SelectContent>
                      {availableColumns.map((c) => (
                        <SelectItem key={c} value={c}>
                          {c}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>

                <div className="space-y-1">
                  <Label htmlFor={`${uid}-tf-${i}`} className="text-xs text-muted-foreground sm:sr-only">Transform</Label>
                  <Select
                    value={p.transform}
                    onValueChange={(v) => updateRow(i, { transform: v as PartitionTransform })}
                  >
                    <SelectTrigger id={`${uid}-tf-${i}`} className="h-8 text-xs">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {TRANSFORMS.map((t) => (
                        <SelectItem key={t} value={t}>
                          {t}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>

                {needsWidth ? (
                  <div className="space-y-1">
                    <Label htmlFor={`${uid}-w-${i}`} className="text-xs text-muted-foreground sm:sr-only">Width</Label>
                    <Input
                      id={`${uid}-w-${i}`}
                      type="number"
                      className="h-8 text-xs sm:w-20"
                      value={p.width ?? 16}
                      onChange={(e) => updateRow(i, { width: Number(e.target.value) })}
                      placeholder="Width"
                    />
                  </div>
                ) : (
                  <div className="hidden sm:block" />
                )}

                <div className="space-y-1">
                  <Label htmlFor={`${uid}-n-${i}`} className="text-xs text-muted-foreground sm:sr-only">Field name</Label>
                  <Input
                    id={`${uid}-n-${i}`}
                    className="h-8 font-mono text-xs"
                    value={p.name ?? ""}
                    onChange={(e) => updateRow(i, { name: e.target.value })}
                    placeholder="Optional name"
                  />
                </div>

                <Button
                  type="button"
                  size="icon-xs"
                  variant="ghost"
                  aria-label={`Remove partition field ${i + 1}`}
                  onClick={() => removeRow(i)}
                  className="justify-self-end"
                >
                  <X />
                </Button>
              </div>
            );
          })}
        </div>
      )}

      <Button type="button" size="xs" variant="outline" onClick={addRow}>
        <Plus />
        Add partition field
      </Button>

      <div className="space-y-2 border-t border-border-subtle pt-3">
        <h4 className="text-ui font-semibold text-foreground">Identifier fields (primary key for upsert)</h4>
        {availableColumns.length === 0 ? (
          <p className="text-xs text-muted-foreground">No columns discovered yet.</p>
        ) : (
          <div className="flex flex-wrap gap-2">
            {availableColumns.map((c) => {
              const checked = identifierFields.includes(c);
              return (
                <label
                  key={c}
                  className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-border bg-card px-2 py-1 text-xs text-foreground transition-colors hover:bg-surface-3"
                >
                  <input
                    type="checkbox"
                    checked={checked}
                    className="size-3.5 rounded border-border-strong accent-primary"
                    onChange={(e) =>
                      setIdentifierFields(
                        e.target.checked
                          ? [...identifierFields, c]
                          : identifierFields.filter((f) => f !== c),
                      )
                    }
                  />
                  <span className="font-mono">{c}</span>
                  {sourcePrimaryKeys.includes(c) && (
                    <span className="text-muted-foreground">(PK)</span>
                  )}
                </label>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
