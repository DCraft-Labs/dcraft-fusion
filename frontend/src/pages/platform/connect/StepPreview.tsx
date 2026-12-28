import { useEffect, useState, type ReactNode } from "react";
import { useMutation } from "@tanstack/react-query";
import { Eye } from "lucide-react";
import { formatApiDetail } from "@/lib/api-errors";
import { cn, formatNumber } from "@/lib/utils";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetBody, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { SkeletonText } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { askPreview, type PreviewAnswer, type PreviewColumn, type PreviewQuestion, type PreviewRow } from "./api";

const TYPES = { same: null, type: "type changes", added: "new", removed: "removed" } as const;

function show(value: unknown): string {
  if (value === undefined) return "";
  if (value === null) return "empty";
  return typeof value === "object" ? JSON.stringify(value) : String(value);
}

function Value({ value, className }: { value: unknown; className?: string }) {
  const text = show(value);
  return (
    <span className={cn("block max-w-64 truncate", value === null && "italic text-faint", className)} title={text}>
      {text}
    </span>
  );
}

function Head({ column, isKey }: { column: PreviewColumn; isKey: boolean }) {
  const { type_before: before, type_after: after, change } = column;
  return (
    <th scope="col" className="border-b border-border px-3 py-2 text-left align-bottom font-normal">
      <span className="flex items-center gap-1.5 whitespace-nowrap font-mono text-xs font-semibold">
        {column.name}
        {isKey && <Badge variant="mono">key</Badge>}
        {TYPES[change] && <Badge variant={change === "removed" ? "warning" : "info"}>{TYPES[change]}</Badge>}
      </span>
      <span className="block whitespace-nowrap font-mono text-xs text-muted-foreground">
        {change === "type" ? `${before} → ${after}` : (after ?? before)}
      </span>
    </th>
  );
}

function Row({ row, number, columns, marked }: { row: PreviewRow; number: number; columns: PreviewColumn[]; marked: boolean }) {
  return (
    <>
      <tr className={cn("align-top", marked && "bg-[var(--status-lagging-soft)]")}>
        <th scope="row" className="num px-3 py-2 text-left font-normal text-muted-foreground">{number}</th>
        {columns.map(({ name }) => {
          const changed = !!row.after && (row.changed.includes(name) || !(name in row.after));
          return (
            <td key={name} className="border-t border-border-subtle px-3 py-2 font-mono text-xs">
              {changed ? (
                <>
                  {name in row.before && <Value value={row.before[name]} className="text-muted-foreground line-through" />}
                  {name in row.after! && <Value value={row.after![name]} className="font-semibold text-foreground" />}
                </>
              ) : (
                <Value value={row.before[name]} className={row.after ? undefined : "text-muted-foreground"} />
              )}
              {row.misfits.includes(name) && <span className="block font-sans text-[var(--status-lagging)]">does not fit the type</span>}
            </td>
          );
        })}
      </tr>
      {row.error && (
        <tr>
          <td />
          <td colSpan={columns.length} className="px-3 pb-2 text-xs text-[var(--status-failed)]">
            Not written: {row.error}
          </td>
        </tr>
      )}
    </>
  );
}

function Answer({ answer }: { answer: PreviewAnswer }) {
  const [onlyChanged, setOnlyChanged] = useState(false);
  const touched = new Set(answer.rows.flatMap((r) => [...r.changed, ...r.misfits]));
  const columns = onlyChanged ? answer.columns.filter((c) => c.change !== "same" || touched.has(c.name) || answer.keys.includes(c.name)) : answer.columns;
  const marked = new Set(answer.findings.flatMap((f) => f.rows));
  const { read, stored, changed } = answer.counts;

  if (!read) {
    return (
      <InlineAlert tone="neutral" title={answer.complete ? "There are no rows to try the steps on" : "The source gave no rows in time"}>
        Sources that only send, such as webhooks, have no rows to show either.
      </InlineAlert>
    );
  }
  return (
    <div className="space-y-3">
      {answer.refused ? (
        <InlineAlert tone="error" title="These steps cannot run. A connection with them would stop">
          {answer.refused}
        </InlineAlert>
      ) : (
        <InlineAlert tone={answer.findings.some((f) => f.kind !== "child_table") ? "warning" : "success"} title={`${formatNumber(stored)} of ${formatNumber(read)} rows would be at the destination`}>
          {changed ? `The steps change ${formatNumber(changed)} of them.` : "The steps change none of them."}
          {answer.findings.length > 0 && (
            <ul className="mt-1.5 list-disc space-y-1 pl-5">
              {answer.findings.map((f) => (
                <li key={`${f.kind}-${f.text}`}>{f.text}</li>
              ))}
            </ul>
          )}
        </InlineAlert>
      )}
      <label className="flex w-fit items-center gap-2 text-ui">
        <Switch checked={onlyChanged} onCheckedChange={setOnlyChanged} aria-label="Only changed columns" />
        Only changed columns
      </label>
      <div className="overflow-auto rounded-lg border border-border bg-card" tabIndex={0} role="group" aria-label="Rows before and after">
        <table className="min-w-full border-collapse text-ui">
          <caption className="sr-only">Sample rows before and after the transform steps</caption>
          <thead>
            <tr>
              <th scope="col" className="border-b border-border px-3 py-2 text-left align-bottom text-xs font-normal text-muted-foreground">Row</th>
              {columns.map((c) => (
                <Head key={c.name} column={c} isKey={answer.keys.includes(c.name)} />
              ))}
            </tr>
          </thead>
          <tbody>
            {answer.rows.map((row, i) => (
              <Row key={i} row={row} number={i + 1} columns={columns} marked={marked.has(i)} />
            ))}
          </tbody>
        </table>
      </div>
      {!answer.complete && <p className="text-xs text-muted-foreground">The source was slow, so these are fewer rows than asked for.</p>}
    </div>
  );
}

interface StepPreviewProps {
  /** Asked when the preview runs, so it always uses what is on the screen now. */
  question: () => PreviewQuestion;
  table: string;
  /** While the preview is open, another subject runs it again. */
  subject?: string;
  /** PostgreSQL decides only while writing whether a value fits a column that exists. */
  toPostgres?: boolean;
  disabled?: boolean;
  /** Something above the result, for example a choice of the table. */
  children?: ReactNode;
}

/** A button that tries the transform steps on some rows of the source and shows them before and after. */
export function StepPreview({ question, table, subject, toPostgres, disabled, children }: StepPreviewProps) {
  const [open, setOpen] = useState(false);
  const [limit, setLimit] = useState("20");
  const run = useMutation({ mutationFn: (rows: string) => askPreview(question(), Number(rows)), gcTime: 0 });

  useEffect(() => {
    if (open) run.mutate(limit);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [subject]);

  const close = (next: boolean) => {
    setOpen(next);
    if (next) run.mutate(limit);
    else run.reset(); // rows of the source must not stay in memory
  };

  return (
    <>
      <Button type="button" size="sm" variant="outline" disabled={disabled} onClick={() => close(true)}>
        <Eye />
        Preview
      </Button>
      <Sheet open={open} onOpenChange={close}>
        <SheetContent side="right" className="w-[min(72rem,100vw)]">
          <SheetHeader className="border-b border-border-subtle">
            <SheetTitle className="[overflow-wrap:anywhere]">Preview of {table}</SheetTitle>
            <SheetDescription>
              Some rows of the source, sent through the program that writes this destination. Nothing is written.
              {toPostgres && " Whether a value fits a column that exists already is only seen when it is written."}
            </SheetDescription>
          </SheetHeader>
          <SheetBody className="relative space-y-4 py-4">
            <div className="flex flex-wrap items-center gap-2">
              {children}
              <Select
                value={limit}
                onValueChange={(rows) => {
                  setLimit(rows);
                  run.mutate(rows);
                }}
              >
                <SelectTrigger className="h-9 w-32" aria-label="Rows to try">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {["20", "50", "100"].map((n) => (
                    <SelectItem key={n} value={n}>{n} rows</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <Button size="sm" variant="outline" loading={run.isPending} onClick={() => run.mutate(limit)}>
                Run again
              </Button>
            </div>
            {run.isPending ? (
              <SkeletonText lines={8} />
            ) : run.isError ? (
              <InlineAlert tone="error" title="No preview">
                {formatApiDetail(run.error)}
              </InlineAlert>
            ) : (
              run.data && <Answer answer={run.data} />
            )}
          </SheetBody>
        </SheetContent>
      </Sheet>
    </>
  );
}

/** Under the columns of a table in the wizard and on the edit page. */
export function PreviewBar(props: StepPreviewProps) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle bg-surface-1/60 px-4 py-2.5">
      <span className="text-xs text-muted-foreground">See some rows before and after the transforms. Nothing is written.</span>
      <StepPreview {...props} />
    </div>
  );
}
