import { ChevronDown, ChevronRight, Table2, Zap } from "lucide-react";
import { cn } from "@/lib/utils";
import { InlineAlert } from "@/components/ui/inline-alert";
import type { Connector } from "@/pages/connect/api";
import { CursorSelect } from "../components/CursorSelect";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { EmptyState } from "@/components/ui/empty-state";
import { SearchInput } from "@/components/ui/filter-bar";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { TableWarning } from "@/pages/platform/capture/TableWarning";
import { PreviewBar } from "@/pages/platform/connect/StepPreview";
import { ColumnTransformRow } from "../components/TransformEditor";
import { buildTransformSpec, countStreamTransforms, type ColumnMeta, type StepsRunBy } from "../components/transform-steps";
import { arriving, choicePayload, isCopied, type ChoiceRule } from "../components/column-choice";
import { ColumnChoicePanel } from "../components/ColumnChoicePanel";
import type { StreamConfig } from "./model";

interface StreamsStepProps {
  streams: StreamConfig[];
  onChange: (update: (streams: StreamConfig[]) => StreamConfig[]) => void;
  loading: boolean;
  search: string;
  onSearch: (search: string) => void;
  /** Set when the source or the destination is one of the connect service. */
  source?: Connector;
  destination?: Connector;
  /** Whether columns can be left out between this source and this destination. */
  choiceRule?: ChoiceRule;
  sourceId: string;
  destinationId: string;
  runBy: StepsRunBy;
  /** How many tables the source has, and how many of them the server returned. */
  found: { shown: number; total: number };
}

export function StreamsStep({ streams, onChange, loading, search, onSearch, source, destination, sourceId, destinationId, runBy, choiceRule, found }: StreamsStepProps) {
  const updateStream = (idx: number, patch: Partial<StreamConfig>) =>
    onChange((all) => all.map((s, i) => (i === idx ? { ...s, ...patch } : s)));
  const updateColumn = (streamIdx: number, colIdx: number, col: ColumnMeta) =>
    onChange((all) =>
      all.map((s, i) => (i === streamIdx ? { ...s, columns: s.columns.map((c, at) => (at === colIdx ? col : c)) } : s)),
    );
  const transformCountTotal = streams
    .filter((s) => s.selected)
    .reduce((sum, s) => sum + countStreamTransforms(s.columns), 0);
  const cursor = source?.cursor && source.cursor !== "none" ? source.cursor : null;

  return (
    <Section
      title="Tables and transforms"
      description="Select tables to sync. Expand any selected table to set its destination name or column transforms."
      actions={
        <div className="flex flex-wrap items-center gap-2">
          {transformCountTotal > 0 && (
            <Badge variant="default">
              <Zap />
              {transformCountTotal} transform{transformCountTotal === 1 ? "" : "s"}
            </Badge>
          )}
          <span className="num text-ui text-muted-foreground">
            {streams.filter((s) => s.selected).length} selected
          </span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={streams.length === 0}
            onClick={() => onChange((all) => all.map((s) => ({ ...s, selected: true })))}
          >
            Select all
          </Button>
        </div>
      }
    >
      <div className="space-y-4">
        {source && !source.live_changes && (
          <InlineAlert tone="warning" title={`${source.name} does not report deletes live`}>
            Rows that are deleted there can stay in the destination.
          </InlineAlert>
        )}
        <TableWarning sourceId={sourceId} tables={streams.filter((s) => s.selected).map((s) => ({ schema: s.schema_name, name: s.name }))} />
        <div className="flex flex-wrap items-center gap-3">
          <SearchInput
            value={search}
            onValueChange={onSearch}
            placeholder="Search tables"
            className="w-full sm:w-72"
          />
          {found.total > found.shown && (
            <span className="num text-xs text-muted-foreground">
              Showing {found.shown} of {found.total} tables. Search to narrow them down.
            </span>
          )}
        </div>

        {loading ? (
          <div className="space-y-2.5">
            <Skeleton className="h-12 w-full rounded-lg" />
            <Skeleton className="h-12 w-full rounded-lg" />
            <Skeleton className="h-12 w-full rounded-lg" />
          </div>
        ) : streams.length === 0 ? (
          <EmptyState
            icon={<Table2 />}
            size="sm"
            title="No tables discovered"
            description="Run Discover tables on the source first."
          />
        ) : (
          <div className="space-y-2">
            {streams.map((stream, idx) => {
              const transformCount = countStreamTransforms(stream.columns);
              return (
                <div
                  key={`${stream.schema_name ?? ""}.${stream.name}`}
                  className={cn(
                    "overflow-hidden rounded-lg border bg-card transition-colors",
                    stream.selected ? "border-primary/60" : "border-border",
                  )}
                >
                  <div className="flex flex-wrap items-center gap-3 px-4 py-3">
                    <input
                      type="checkbox"
                      checked={stream.selected}
                      aria-label={`Select ${stream.name}`}
                      onChange={(e) =>
                        updateStream(idx, {
                          selected: e.target.checked,
                          expanded: e.target.checked && (stream.expanded || (cursor === "required" && !stream.cursor_field)),
                        })
                      }
                      className="size-4 rounded border-border-strong accent-primary"
                    />
                    <button
                      type="button"
                      aria-label={stream.expanded ? `Collapse ${stream.name}` : `Expand ${stream.name}`}
                      aria-expanded={stream.expanded}
                      className="flex items-center text-muted-foreground transition-colors hover:text-foreground disabled:opacity-30"
                      disabled={!stream.selected}
                      onClick={() => updateStream(idx, { expanded: !stream.expanded })}
                    >
                      {stream.expanded ? (
                        <ChevronDown className="size-4" />
                      ) : (
                        <ChevronRight className="size-4" />
                      )}
                    </button>
                    <span className="min-w-0 flex-1 basis-44 break-all font-mono text-ui font-medium text-foreground sm:basis-0 sm:truncate">
                      {stream.schema_name ? (
                        <span className="text-muted-foreground">{stream.schema_name}.</span>
                      ) : null}
                      {stream.name}
                    </span>
                    {stream.selected && transformCount > 0 && (
                      <Badge variant="default">
                        <Zap />
                        {transformCount}
                      </Badge>
                    )}
                    <span className="hidden text-xs text-muted-foreground sm:inline">
                      PK: <span className="font-mono text-foreground/90">{stream.primary_keys.join(", ") || "—"}</span>
                    </span>
                  </div>

                  {stream.selected && stream.expanded && (
                    <div className="border-t border-border-subtle">
                      <div className="grid grid-cols-1 gap-3 border-b border-border-subtle bg-surface-1/60 px-4 py-3 sm:grid-cols-2">
                        <div className="space-y-1">
                          <Label htmlFor={`stream-dest-${idx}`} className="text-xs text-muted-foreground">Destination table</Label>
                          <Input
                            id={`stream-dest-${idx}`}
                            className="h-8 font-mono text-xs"
                            value={stream.dest_table_name ?? stream.name}
                            onChange={(e) =>
                              updateStream(idx, { dest_table_name: e.target.value })
                            }
                          />
                        </div>
                        {destination && (
                          <div className="space-y-1">
                            <Label htmlFor={`stream-schema-${idx}`} className="text-xs text-muted-foreground">Destination schema</Label>
                            <Input
                              id={`stream-schema-${idx}`}
                              className="h-8 font-mono text-xs"
                              value={stream.dest_schema ?? ""}
                              onChange={(e) => updateStream(idx, { dest_schema: e.target.value })}
                              placeholder="public"
                            />
                          </div>
                        )}
                        {cursor && (
                          <CursorSelect
                            id={`stream-cursor-${idx}`}
                            columns={stream.columns}
                            value={stream.cursor_field ?? ""}
                            required={cursor === "required"}
                            onChange={(cursor_field) => updateStream(idx, { cursor_field })}
                          />
                        )}
                      </div>

                      <ColumnChoicePanel
                        id={`stream-${idx}`}
                        columns={stream.columns}
                        keys={[...stream.primary_keys, ...(stream.cursor_field ? [stream.cursor_field] : [])]}
                        rule={choiceRule}
                        value={stream.choice}
                        onChange={(choice) => updateStream(idx, { choice })}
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
                              by={runBy}
                              onUpdate={(updated) => updateColumn(idx, ci, updated)}
                            />
                          ))}
                          <PreviewBar
                            table={stream.name}
                            toPostgres={runBy === "postgres"}
                            question={() => ({
                              source_id: sourceId,
                              destination_id: destinationId,
                              source_schema_name: stream.schema_name || undefined,
                              source_table_name: stream.name,
                              primary_keys: stream.primary_keys,
                              cursor_field: stream.cursor_field || undefined,
                              transform_steps: buildTransformSpec(arriving(stream.columns, stream.choice)) ?? {},
                              ...choicePayload(stream.choice),
                            })}
                          />
                        </div>
                      )}

                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    </Section>
  );
}
