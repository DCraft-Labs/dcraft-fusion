import { ChevronDown, ChevronRight, Zap } from "lucide-react";
import { cn } from "@/lib/utils";
import { Badge } from "@/components/ui/badge";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ColumnTransformRow } from "../components/TransformEditor";
import { PreviewBar } from "@/pages/platform/connect/StepPreview";
import { buildTransformSpec, countStreamTransforms, type ColumnMeta } from "../components/transform-steps";
import { CursorSelect } from "../components/CursorSelect";
import { arriving, choicePayload, isCopied } from "../components/column-choice";
import { ColumnChoicePanel } from "../components/ColumnChoicePanel";
import type { EditStreamState, TableRules } from "./model";

interface StreamCardProps {
  stream: EditStreamState;
  rules: TableRules;
  onChange: (patch: Partial<EditStreamState>) => void;
}

export function StreamCard({ stream, rules, onChange }: StreamCardProps) {
  const transformCount = countStreamTransforms(stream.columns);
  const updateColumn = (index: number, col: ColumnMeta) =>
    onChange({ columns: stream.columns.map((c, i) => (i === index ? col : c)) });

  return (
    <div
      className={cn(
        "overflow-hidden rounded-lg border bg-card transition-colors",
        stream.expanded ? "border-primary/60" : "border-border",
      )}
    >
      <div className="flex flex-wrap items-center gap-3 px-4 py-3">
        <input
          type="checkbox"
          checked={stream.is_enabled}
          aria-label={`Enable ${stream.stream_name}`}
          onChange={(e) => onChange({ is_enabled: e.target.checked })}
          className="size-4 rounded border-border-strong accent-primary"
        />
        <button
          type="button"
          aria-label={stream.expanded ? `Collapse ${stream.stream_name}` : `Expand ${stream.stream_name}`}
          aria-expanded={stream.expanded}
          className="flex items-center text-muted-foreground transition-colors hover:text-foreground"
          onClick={() => onChange({ expanded: !stream.expanded })}
        >
          {stream.expanded ? (
            <ChevronDown className="size-4" />
          ) : (
            <ChevronRight className="size-4" />
          )}
        </button>
        <span className="min-w-0 flex-1 basis-44 break-all font-mono text-ui font-medium text-foreground sm:basis-0 sm:truncate">
          {stream.source_schema_name ? (
            <span className="text-muted-foreground">{stream.source_schema_name}.</span>
          ) : null}
          {stream.stream_name}
        </span>
        {transformCount > 0 && (
          <Badge variant="default">
            <Zap />
            {transformCount}
          </Badge>
        )}
        <span className="hidden text-xs text-muted-foreground sm:inline">
          PK: <span className="font-mono text-foreground/90">{stream.primary_keys.join(", ") || "—"}</span>
        </span>
      </div>

      {stream.expanded && (
        <div className="border-t border-border-subtle">
          <div className="grid grid-cols-1 gap-3 border-b border-border-subtle bg-surface-1/60 px-4 py-3 sm:grid-cols-3">
            <div className="space-y-1">
              <Label htmlFor={`dest-${stream.stream_id}`} className="text-xs text-muted-foreground">Destination table</Label>
              <Input
                id={`dest-${stream.stream_id}`}
                className="h-8 font-mono text-xs"
                value={stream.destination_table_name}
                onChange={(e) =>
                  onChange({ destination_table_name: e.target.value })
                }
                placeholder={stream.stream_name}
              />
            </div>
            <div className="space-y-1">
              <Label htmlFor={`schema-${stream.stream_id}`} className="text-xs text-muted-foreground">Destination schema</Label>
              <Input
                id={`schema-${stream.stream_id}`}
                className="h-8 font-mono text-xs"
                value={stream.destination_schema_name}
                onChange={(e) =>
                  onChange({ destination_schema_name: e.target.value })
                }
                placeholder={stream.source_schema_name}
              />
            </div>
            <div className="space-y-1">
              <Label htmlFor={`pk-${stream.stream_id}`} className="text-xs text-muted-foreground">Primary keys</Label>
              <Input
                id={`pk-${stream.stream_id}`}
                className="h-8 font-mono text-xs"
                value={stream.primary_keys.join(", ")}
                onChange={(e) =>
                  onChange({
                    primary_keys: e.target.value
                      .split(",")
                      .map((k) => k.trim())
                      .filter(Boolean),
                  })
                }
                placeholder="id, uuid"
              />
            </div>
            {rules.cursor && (
              <CursorSelect
                id={`cursor-${stream.stream_id}`}
                columns={stream.columns}
                value={stream.cursor_field}
                required={rules.cursor === "required"}
                onChange={(cursor_field) => onChange({ cursor_field })}
              />
            )}
          </div>

          <ColumnChoicePanel
            id={stream.stream_id}
            columns={stream.columns}
            keys={[...stream.primary_keys, ...(stream.cursor_field ? [stream.cursor_field] : [])]}
            rule={rules.columns}
            value={stream.choice}
            saved={stream.saved_choice}
            copied
            onChange={(choice) => onChange({ choice })}
          />

          {stream.columns.length === 0 ? (
            <p className="px-4 py-3 text-xs text-muted-foreground">
              No column details. Run Discover tables on the source first.
            </p>
          ) : (
            <div>
              <div className="hidden border-b border-border-subtle bg-surface-1 px-4 py-1.5 md:grid md:grid-cols-[minmax(10rem,13rem)_minmax(6rem,8rem)_1fr] md:gap-3">
                <span className="type-label">Column</span>
                <span className="type-label">Type</span>
                <span className="type-label">Transforms</span>
              </div>
              {stream.columns.map((col, ci) => stream.choice && !isCopied(stream.choice, col.column_name) ? null : (
                <ColumnTransformRow
                  key={col.column_name}
                  col={col}
                  by={rules.runBy}
                  onUpdate={(updated) => updateColumn(ci, updated)}
                />
              ))}
              <PreviewBar
                table={stream.stream_name}
                toPostgres={rules.runBy === "postgres"}
                question={() => ({
                  connection_id: rules.connectionId,
                  stream_id: stream.stream_id,
                  primary_keys: stream.primary_keys,
                  cursor_field: stream.cursor_field || undefined,
                  transform_steps: buildTransformSpec(arriving(stream.columns, stream.choice), stream.orphan_steps) ?? {},
                  ...choicePayload(stream.choice),
                })}
              />
            </div>
          )}

          {(stream.orphan_steps?.length ?? 0) > 0 && (
            <p className="px-4 py-3 text-xs text-muted-foreground">
              {stream.orphan_steps!.length} saved transform(s) belong to columns not listed
              here. They are kept unchanged when you save.
            </p>
          )}

        </div>
      )}
    </div>
  );
}
