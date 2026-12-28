import { Link } from "react-router-dom";
import { AlertTriangle, GitCommitHorizontal, Minus, Pencil, Plus } from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { RelativeTime } from "@/components/ui/relative-time";
import { StatusBadge } from "@/components/ui/status-badge";
import { cn } from "@/lib/utils";
import { humanizeStatus } from "@/lib/status";

export interface SchemaChangeEvent {
  event_id: string;
  connection_id: string | null;
  connection_name: string | null;
  source_name: string | null;
  table_name: string;
  schema_name?: string | null;
  change_type: string;
  description?: string;
  old_schema?: Record<string, unknown> | null;
  new_schema?: Record<string, unknown> | null;
  schema_diff?: Record<string, unknown> | null;
  is_breaking: boolean;
  status: string;
  detected_at: string;
  review_notes?: string | null;
}

function changeMeta(changeType: string) {
  const t = changeType.toLowerCase();
  if (t.includes("add")) {
    return {
      label: changeType.replace(/_/g, " "),
      icon: Plus,
      color: "var(--op-insert)",
      bg: "var(--op-insert-soft)",
      sign: "+",
    };
  }
  if (t.includes("drop") || t.includes("remove")) {
    return {
      label: changeType.replace(/_/g, " "),
      icon: Minus,
      color: "var(--op-delete)",
      bg: "var(--op-delete-soft)",
      sign: "−",
    };
  }
  return {
    label: changeType.replace(/_/g, " "),
    icon: Pencil,
    color: "var(--op-update)",
    bg: "var(--op-update-soft)",
    sign: "~",
  };
}

function changeStatusKind(status: string) {
  return status === "pending" ? ("initial" as const) : ("neutral" as const);
}

export function SchemaDiffView({ event }: { event: SchemaChangeEvent }) {
  const meta = changeMeta(event.change_type);
  const diff = event.schema_diff ?? {};
  const text = (value: unknown) => (typeof value === "string" ? value : Array.isArray(value) ? value.join(", ") || null : null);
  const colName = text(diff.column) ?? text(diff.column_name) ?? text(diff.added) ?? text(diff.removed);
  const typeIn = (schema?: Record<string, unknown> | null) => (colName ? text(schema?.[colName]) : null);
  const oldType = text(diff.old_type) ?? typeIn(event.old_schema);
  const newType = text(diff.new_type) ?? typeIn(event.new_schema);

  const renamed = diff.renamed as { from?: string; to?: string } | undefined;
  const missing = text(diff.not_copied_by);
  const label = renamed?.from && renamed.to ? `${renamed.from} → ${renamed.to}` : colName;

  if (label) {
    return (
      <>
      <div
        className="flex flex-wrap items-center gap-2 rounded-md border border-border-subtle px-2.5 py-1.5 font-mono text-xs"
        style={{ backgroundColor: meta.bg }}
      >
        <span className="font-semibold" style={{ color: meta.color }}>
          {meta.sign}
        </span>
        <span className="min-w-0 break-all font-medium text-foreground">{label}</span>
        {oldType && newType && oldType !== newType ? (
          <span className="text-muted-foreground">
            {oldType} → <span className="text-foreground">{newType}</span>
          </span>
        ) : (newType ?? oldType) ? (
          <span className="text-muted-foreground">{newType ?? oldType}</span>
        ) : null}
      </div>
      {missing && (
        <p className="text-xs text-muted-foreground">
          Not copied by {missing}: only chosen columns are copied there. Add the column on the page Edit of the connection if you need it.
        </p>
      )}
      </>
    );
  }

  return null;
}

interface SchemaTimelineProps {
  events: SchemaChangeEvent[];
  showConnection?: boolean;
  onReview?: (event: SchemaChangeEvent) => void;
}

/** Vertical chronological timeline of schema changes with op-colored diffs. */
export function SchemaTimeline({ events, showConnection = false, onReview }: SchemaTimelineProps) {
  return (
    <ol className="relative space-y-4 pl-6 before:absolute before:bottom-3 before:left-[11px] before:top-3 before:w-px before:bg-border">
      {events.map((evt) => {
        const key = evt.event_id;
        const meta = changeMeta(evt.change_type);
        const Icon = meta.icon;
        return (
          <li key={key} className="relative">
            <span
              aria-hidden="true"
              className="absolute -left-6 top-3 flex size-6 items-center justify-center rounded-full border border-border bg-card"
              style={{ color: meta.color }}
            >
              <Icon className="size-3.5" />
            </span>

            <div className="rounded-lg border border-border bg-card p-4">
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="min-w-0 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="min-w-0 break-all font-mono text-sm font-medium text-foreground">
                      {evt.schema_name ? `${evt.schema_name}.${evt.table_name}` : evt.table_name}
                    </span>
                    <Badge variant="mono">{meta.label}</Badge>
                    {evt.is_breaking && (
                      <Badge variant="destructive" className="gap-1">
                        <AlertTriangle className="size-3" aria-hidden="true" />
                        Breaking
                      </Badge>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                    {showConnection &&
                      (evt.connection_id ? (
                        <Link to={`/schema-evolution/${evt.connection_id}`} className="min-w-0 break-all font-medium text-accent-text hover:underline">
                          {evt.connection_name ?? evt.connection_id}
                        </Link>
                      ) : (
                        <span className="min-w-0 break-all font-medium text-foreground">{evt.source_name ?? "Deleted source"}</span>
                      ))}
                    <span className="inline-flex items-center gap-1">
                      <GitCommitHorizontal className="size-3.5" aria-hidden="true" />
                      Detected <RelativeTime date={evt.detected_at} />
                    </span>
                  </div>
                </div>

                <div className="flex shrink-0 items-center gap-2">
                  <StatusBadge kind={changeStatusKind(evt.status)} label={evt.status === "pending" ? "Pending review" : humanizeStatus(evt.status)} size="sm" />
                  {evt.status === "pending" && onReview && (
                    <Button size="sm" variant="outline" onClick={() => onReview(evt)}>
                      Review
                    </Button>
                  )}
                </div>
              </div>

              <div className={cn("mt-3 space-y-2")}>
                <SchemaDiffView event={evt} />
                {evt.review_notes && <p className="text-xs text-muted-foreground">Note: {evt.review_notes}</p>}
              </div>
            </div>
          </li>
        );
      })}
    </ol>
  );
}
