import type { ReactNode } from "react";
import { cn } from "@/lib/utils";
import { CopyButton } from "./copy-button";

export interface KeyValueItem {
  label: ReactNode;
  /** null/undefined/"" render `emptyText` in a faint tone. */
  value: ReactNode;
  /** Monospace value (ids, hosts, offsets, SQL). */
  mono?: boolean;
  /** Adds a copy button; pass the raw string to copy. */
  copy?: string;
  /** Short helper under the value. */
  hint?: ReactNode;
  /** Span multiple columns in the grid layout. */
  span?: 1 | 2 | 3 | "full";
}

interface KeyValueProps {
  items: KeyValueItem[];
  /** Grid columns at full width: 1 always 1; 2 = 1 -> 2 at sm; 3 = 1 -> 2 at sm -> 3 at lg. Default 3. */
  columns?: 1 | 2 | 3;
  /** `grid` (default): label above value. `rows`: label left, value right, hairline rows. */
  layout?: "grid" | "rows";
  emptyText?: ReactNode;
  className?: string;
}

const COLS = {
  1: "grid-cols-1",
  2: "grid-cols-1 sm:grid-cols-2",
  3: "grid-cols-1 sm:grid-cols-2 lg:grid-cols-3",
} as const;

const SPAN = {
  1: "",
  2: "sm:col-span-2",
  3: "sm:col-span-2 lg:col-span-3",
  full: "col-span-full",
} as const;

function isEmpty(v: ReactNode) {
  return v === null || v === undefined || v === "" || v === false;
}

/** Definition list of facts. Responsive 1/2/3 columns, optional mono + copy. */
export function KeyValue({ items, columns = 3, layout = "grid", emptyText = "Not set", className }: KeyValueProps) {
  if (layout === "rows") {
    return (
      <dl className={cn("min-w-0 divide-y divide-border-subtle", className)}>
        {items.map((it, i) => (
          <div key={i} className="grid min-w-0 grid-cols-1 gap-1 py-2.5 first:pt-0 last:pb-0 sm:grid-cols-[minmax(8rem,14rem)_1fr] sm:gap-4">
            <dt className="text-ui text-muted-foreground">{it.label}</dt>
            <Value item={it} emptyText={emptyText} />
          </div>
        ))}
      </dl>
    );
  }
  return (
    <dl className={cn("grid min-w-0 gap-x-6 gap-y-4", COLS[columns], className)}>
      {items.map((it, i) => (
        <div key={i} className={cn("min-w-0", it.span ? SPAN[it.span] : "")}>
          <dt className="type-label">{it.label}</dt>
          <Value item={it} emptyText={emptyText} className="mt-1" />
        </div>
      ))}
    </dl>
  );
}

function Value({ item, emptyText, className }: { item: KeyValueItem; emptyText: ReactNode; className?: string }) {
  const empty = isEmpty(item.value);
  return (
    <dd className={cn("min-w-0", className)}>
      <div className="flex min-w-0 items-center gap-1">
        <span
          className={cn(
            "min-w-0 break-words text-sm text-foreground",
            item.mono && "font-mono text-ui [overflow-wrap:anywhere]",
            empty && "text-faint",
          )}
        >
          {empty ? emptyText : item.value}
        </span>
        {item.copy && !empty && <CopyButton value={item.copy} label={typeof item.label === "string" ? item.label : "value"} className="-my-1 shrink-0" />}
      </div>
      {item.hint && <p className="mt-0.5 text-xs text-muted-foreground">{item.hint}</p>}
    </dd>
  );
}
