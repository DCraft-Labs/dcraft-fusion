import { useEffect, useMemo, useRef, useState, type ReactNode, type MouseEvent, type KeyboardEvent } from "react";
import { Link, useNavigate } from "react-router-dom";
import { ArrowDown, ArrowUp, ChevronRight, ChevronsUpDown } from "lucide-react";
import { cn } from "@/lib/utils";
import { Skeleton } from "./skeleton";
import { EmptyState } from "./empty-state";
import { ErrorState } from "./error-state";
import { useBreakpoint } from "./use-media-query";

type SortValue = string | number | boolean | Date | null | undefined;

export interface DataTableColumn<T> {
  /** Stable id; also the sort key. */
  id: string;
  header: ReactNode;
  /** Cell renderer. */
  cell: (row: T, index: number) => ReactNode;
  /** Value used for client-side sorting. Required for `sortable`. */
  sortValue?: (row: T) => SortValue;
  sortable?: boolean;
  align?: "left" | "right" | "center";
  /** CSS width for the column (e.g. "28%", "120px"). */
  width?: string;
  /** Hide this column in the table below a breakpoint (the mobile list ignores it). */
  hideBelow?: "lg" | "xl";
  /**
   * Role in the stacked mobile list (<768px):
   * `primary` title line (default: first column), `status` right of the title,
   * `secondary` a fact under the title (default; first 3 shown), `hidden` omitted.
   */
  mobile?: "primary" | "status" | "secondary" | "hidden";
  /** Label used for this fact in the mobile list (defaults to `header` when it is a string). */
  mobileLabel?: string;
  /** Tabular numerals + right-friendly. */
  numeric?: boolean;
  mono?: boolean;
  className?: string;
  headerClassName?: string;
}

interface DataTableProps<T> {
  data: T[] | undefined | null;
  columns: DataTableColumn<T>[];
  rowKey: (row: T, index: number) => string;
  /** Row navigates here (whole row clickable; Cmd/Ctrl-click opens a new tab). */
  rowHref?: (row: T) => string | undefined;
  /** Row click handler (when not navigating). */
  onRowClick?: (row: T) => void;
  /** Trailing per-row controls (menus, buttons). Clicks inside never trigger the row. */
  rowActions?: (row: T) => ReactNode;
  loading?: boolean;
  /** Number of skeleton rows while loading (default 5). */
  skeletonRows?: number;
  /** Rendered when data is empty and not loading. Use <EmptyState variant="plain" />. */
  empty?: ReactNode;
  /** Set when the request failed: shown instead of `empty` while there are no rows. */
  error?: unknown;
  onRetry?: () => void;
  defaultSort?: { id: string; desc?: boolean };
  /** Controlled sort, for callers that sort before paginating. Requires `onSortChange`; rows are shown as given. */
  sort?: { id: string; desc: boolean } | null;
  onSortChange?: (sort: { id: string; desc: boolean } | null) => void;
  /** Sticky header against the page top bar (default true). */
  stickyHeader?: boolean;
  /** Scroll inside the table with this max height (CSS length); header sticks to the box. */
  maxHeight?: string;
  density?: "compact" | "comfortable";
  /** `panel` (default): bordered surface. `bare`: no outer chrome (inside a Section panel). */
  variant?: "panel" | "bare";
  /** Accessible table name. */
  caption?: string;
  /** Max facts per item in the mobile list (default 3). */
  mobileFacts?: number;
  rowClassName?: (row: T) => string | undefined;
  className?: string;
}

const HIDE: Record<NonNullable<DataTableColumn<unknown>["hideBelow"]>, string> = {
  lg: "hidden lg:table-cell",
  xl: "hidden xl:table-cell",
};

function compare(a: SortValue, b: SortValue): number {
  if (a === b) return 0;
  if (a === null || a === undefined || a === "") return 1;
  if (b === null || b === undefined || b === "") return -1;
  if (a instanceof Date || b instanceof Date) return new Date(a as Date).getTime() - new Date(b as Date).getTime();
  if (typeof a === "number" && typeof b === "number") return a - b;
  if (typeof a === "boolean" && typeof b === "boolean") return Number(a) - Number(b);
  return String(a).localeCompare(String(b), undefined, { numeric: true, sensitivity: "base" });
}

/**
 * Text cells are width-capped so that one long name or error message truncates
 * instead of pushing status and actions out of view.
 */
function capped<T>(c: DataTableColumn<T>, node: ReactNode) {
  if (c.numeric || c.align === "right" || c.align === "center") return node;
  return <div className="max-w-[14rem] break-words lg:max-w-[16rem] xl:max-w-[22rem] 2xl:max-w-[32rem]">{node}</div>;
}

const INTERACTIVE = 'a,button,input,select,textarea,label,[role="menuitem"],[role="checkbox"],[role="switch"],[data-no-row-click]';

function isInteractiveTarget(e: MouseEvent<HTMLElement>): boolean {
  const target = e.target as HTMLElement | null;
  const hit = target?.closest(INTERACTIVE);
  return Boolean(hit && hit !== e.currentTarget && e.currentTarget.contains(hit));
}

/**
 * Generic responsive table. >=768px: real table with sortable sticky header,
 * hover and row click. <768px: stacked list (title + status + facts + chevron).
 */
export function DataTable<T>({
  data,
  columns,
  rowKey,
  rowHref,
  onRowClick,
  rowActions,
  loading = false,
  skeletonRows = 5,
  empty,
  error,
  onRetry,
  defaultSort,
  sort: controlledSort,
  onSortChange,
  stickyHeader = true,
  maxHeight,
  density = "comfortable",
  variant = "panel",
  caption,
  mobileFacts = 3,
  rowClassName,
  className,
}: DataTableProps<T>) {
  const desktop = useBreakpoint("md");
  const navigate = useNavigate();
  const wrapRef = useRef<HTMLDivElement>(null);
  const tableRef = useRef<HTMLTableElement>(null);
  /* Clip (so the header can stick to the page) unless the table is wider than
   * its box; then scroll horizontally rather than hide columns. */
  const [scrollX, setScrollX] = useState(false);
  useEffect(() => {
    const wrap = wrapRef.current;
    const table = tableRef.current;
    if (!wrap || !table || maxHeight) return;
    const check = () => setScrollX(table.scrollWidth > wrap.clientWidth + 1);
    check();
    const ro = new ResizeObserver(check);
    ro.observe(wrap);
    ro.observe(table);
    return () => ro.disconnect();
  }, [desktop, maxHeight]);
  const [ownSort, setOwnSort] = useState<{ id: string; desc: boolean } | null>(
    defaultSort ? { id: defaultSort.id, desc: Boolean(defaultSort.desc) } : null,
  );
  const manualSort = onSortChange !== undefined;
  const sort = manualSort ? (controlledSort ?? null) : ownSort;

  const rows = useMemo(() => {
    const list = data ?? [];
    if (!sort || manualSort) return list;
    const col = columns.find((c) => c.id === sort.id);
    if (!col?.sortValue) return list;
    const get = col.sortValue;
    const blank = (v: SortValue) => v === null || v === undefined || v === "";
    return [...list].sort((a, b) => {
      const va = get(a);
      const vb = get(b);
      if (blank(va) || blank(vb)) return blank(va) === blank(vb) ? 0 : blank(va) ? 1 : -1;
      const r = compare(va, vb);
      return sort.desc ? -r : r;
    });
  }, [data, sort, columns, manualSort]);

  const clickable = Boolean(rowHref || onRowClick);
  const failed = Boolean(error) && rows.length === 0;
  if (failed) loading = false;
  const isEmpty = !loading && rows.length === 0;
  const emptyNode = failed ? (
    <ErrorState variant="plain" size="sm" error={error} onRetry={onRetry} />
  ) : (
    (empty ?? <EmptyState variant="plain" size="sm" title="Nothing here yet" />)
  );

  const activate = (row: T, e?: MouseEvent | KeyboardEvent) => {
    const href = rowHref?.(row);
    if (href) {
      if (e && "metaKey" in e && (e.metaKey || e.ctrlKey)) window.open(href, "_blank", "noopener");
      else navigate(href);
      return;
    }
    onRowClick?.(row);
  };

  const toggleSort = (id: string) => {
    const next = sort?.id !== id ? { id, desc: false } : !sort.desc ? { id, desc: true } : null;
    if (onSortChange) onSortChange(next);
    else setOwnSort(next);
  };

  /* `relative` keeps absolutely positioned cell content (sr-only text) inside the scroll box. */
  const shell = cn(
    "relative min-w-0",
    variant === "panel" && "rounded-lg border border-border bg-card",
    maxHeight ? "overflow-auto overscroll-contain" : scrollX ? "overflow-x-auto" : "overflow-clip",
    className,
  );
  const stickyTop = maxHeight ? "sticky top-0" : scrollX ? "" : "sticky top-[var(--topbar-h)]";

  /* ---------- mobile: stacked list ---------- */
  if (!desktop) {
    const primary = columns.find((c) => c.mobile === "primary") ?? columns[0];
    const status = columns.find((c) => c.mobile === "status");
    const facts = columns
      .filter((c) => c !== primary && c !== status && (c.mobile ?? "secondary") === "secondary")
      .slice(0, mobileFacts);

    if (isEmpty) return <div className={shell}>{emptyNode}</div>;

    return (
      <ul role="list" aria-label={caption} className={cn(shell, "divide-y divide-border-subtle")} style={maxHeight ? { maxHeight } : undefined}>
        {loading
          ? Array.from({ length: skeletonRows }).map((_, i) => (
              <li key={i} className="space-y-2.5 px-4 py-3.5">
                <div className="flex items-center justify-between gap-3">
                  <Skeleton className="h-4 w-2/5" />
                  <Skeleton className="h-5 w-16 rounded-full" />
                </div>
                <Skeleton className="h-3 w-3/4" />
              </li>
            ))
          : rows.map((row, i) => {
              const href = rowHref?.(row);
              const actions = rowActions?.(row);
              return (
                <li key={rowKey(row, i)} className={cn("relative flex items-center gap-3 px-4 py-3", clickable && "active:bg-surface-3", rowClassName?.(row))}>
                  <div className="min-w-0 flex-1">
                    <div className="flex min-w-0 items-center justify-between gap-3">
                      <div className="min-w-0 flex-1 truncate text-sm font-medium text-foreground">
                        {href ? (
                          <Link to={href} className="outline-none after:absolute after:inset-0 after:content-[''] focus-visible:after:rounded-md focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-ring">
                            {primary.cell(row, i)}
                          </Link>
                        ) : onRowClick ? (
                          <button type="button" onClick={() => onRowClick(row)} className="max-w-full truncate text-left outline-none after:absolute after:inset-0 after:content-[''] focus-visible:after:rounded-md focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-ring">
                            {primary.cell(row, i)}
                          </button>
                        ) : (
                          primary.cell(row, i)
                        )}
                      </div>
                      {status && <div className="shrink-0">{status.cell(row, i)}</div>}
                    </div>
                    {facts.length > 0 && (
                      <dl className="mt-1.5 flex min-w-0 flex-wrap gap-x-4 gap-y-1 text-ui">
                        {facts.map((c) => {
                          const label = c.mobileLabel ?? (typeof c.header === "string" ? c.header : null);
                          return (
                            <div key={c.id} className="flex min-w-0 max-w-full items-center gap-1.5">
                              {label && <dt className="shrink-0 text-muted-foreground">{label}</dt>}
                              <dd className={cn("min-w-0 truncate text-foreground/90", c.numeric && "num", c.mono && "font-mono text-xs")}>
                                {c.cell(row, i)}
                              </dd>
                            </div>
                          );
                        })}
                      </dl>
                    )}
                  </div>
                  {actions && (
                    <div className="relative z-[var(--z-raised)] shrink-0" data-no-row-click="">
                      {actions}
                    </div>
                  )}
                  {clickable && <ChevronRight className="size-4 shrink-0 text-faint" aria-hidden="true" />}
                </li>
              );
            })}
      </ul>
    );
  }

  /* ---------- desktop: table ---------- */
  const cellPad = density === "compact" ? "py-2" : "py-2.5";
  const allColumns = rowActions ? [...columns, null] : columns;

  return (
    <div ref={wrapRef} className={shell} style={maxHeight ? { maxHeight } : undefined} aria-busy={loading || undefined}>
      <table ref={tableRef} className="w-full border-separate border-spacing-0 text-ui">
        {caption && <caption className="sr-only">{caption}</caption>}
        <thead>
          <tr>
            {columns.map((c) => {
              const sorted = sort?.id === c.id ? (sort.desc ? "descending" : "ascending") : undefined;
              const canSort = c.sortable && c.sortValue;
              return (
                <th
                  key={c.id}
                  scope="col"
                  style={c.width ? { width: c.width } : undefined}
                  aria-sort={canSort ? (sorted ?? "none") : undefined}
                  className={cn(
                    "h-9 whitespace-nowrap border-b border-border bg-surface-1 px-3 type-label first:pl-4 last:pr-4",
                    stickyHeader && stickyTop && `${stickyTop} z-[var(--z-raised)]`,
                    variant === "panel" && "first:rounded-tl-lg last:rounded-tr-lg",
                    c.align === "right" || c.numeric ? "text-right" : c.align === "center" ? "text-center" : "text-left",
                    c.hideBelow && HIDE[c.hideBelow],
                    c.headerClassName,
                  )}
                >
                  {canSort ? (
                    <button
                      type="button"
                      onClick={() => toggleSort(c.id)}
                      className={cn(
                        "group -mx-1 inline-flex items-center gap-1 rounded-[5px] px-1 py-0.5 transition-colors hover:text-foreground",
                        sorted && "text-foreground",
                        (c.align === "right" || c.numeric) && "flex-row-reverse",
                      )}
                    >
                      {c.header}
                      {sorted === "ascending" ? (
                        <ArrowUp className="size-3.5" aria-hidden="true" />
                      ) : sorted === "descending" ? (
                        <ArrowDown className="size-3.5" aria-hidden="true" />
                      ) : (
                        <ChevronsUpDown className="size-3.5 opacity-0 transition-opacity group-hover:opacity-70 group-focus-visible:opacity-70" aria-hidden="true" />
                      )}
                    </button>
                  ) : (
                    c.header
                  )}
                </th>
              );
            })}
            {rowActions && (
              <th
                scope="col"
                className={cn(
                  "h-9 w-px border-b border-border bg-surface-1 pr-3",
                  stickyHeader && stickyTop && `${stickyTop} z-[var(--z-raised)]`,
                  variant === "panel" && "rounded-tr-lg",
                )}
              >
                <span className="sr-only">Actions</span>
              </th>
            )}
          </tr>
        </thead>
        <tbody className="[&>tr:last-child>td]:border-b-0">
          {loading ? (
            Array.from({ length: skeletonRows }).map((_, r) => (
              <tr key={r}>
                {columns.map((c, ci) => (
                  <td key={c.id} className={cn("border-b border-border-subtle px-3 first:pl-4 last:pr-4", cellPad, c.hideBelow && HIDE[c.hideBelow])}>
                    <Skeleton
                      className={cn("h-3.5", (c.align === "right" || c.numeric) && "ml-auto")}
                      style={{ width: ci === 0 ? `${55 + ((r * 13) % 30)}%` : `${35 + ((r * 7 + ci * 11) % 40)}%` }}
                    />
                  </td>
                ))}
                {rowActions && <td className="border-b border-border-subtle pr-3" />}
              </tr>
            ))
          ) : isEmpty ? (
            <tr>
              <td colSpan={allColumns.length} className="p-0">
                {emptyNode}
              </td>
            </tr>
          ) : (
            rows.map((row, i) => {
              const href = rowHref?.(row);
              return (
                <tr
                  key={rowKey(row, i)}
                  onClick={clickable ? (e) => !isInteractiveTarget(e) && activate(row, e) : undefined}
                  onAuxClick={href ? (e) => e.button === 1 && !isInteractiveTarget(e) && window.open(href, "_blank", "noopener") : undefined}
                  tabIndex={clickable && !href ? 0 : undefined}
                  onKeyDown={
                    clickable && !href
                      ? (e) => {
                          if (e.target === e.currentTarget && (e.key === "Enter" || e.key === " ")) {
                            e.preventDefault();
                            activate(row, e);
                          }
                        }
                      : undefined
                  }
                  className={cn(
                    "group/row transition-colors duration-100",
                    clickable && "cursor-pointer hover:bg-surface-1 focus-visible:bg-surface-1 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
                    rowClassName?.(row),
                  )}
                >
                  {columns.map((c, ci) => (
                    <td
                      key={c.id}
                      className={cn(
                        "border-b border-border-subtle px-3 align-middle first:pl-4 last:pr-4",
                        cellPad,
                        (c.align === "right" || c.numeric) && "text-right",
                        c.align === "center" && "text-center",
                        c.numeric && "num",
                        c.mono && "font-mono text-xs",
                        c.hideBelow && HIDE[c.hideBelow],
                        c.className,
                      )}
                    >
                      {capped(
                        c,
                        ci === 0 && href ? (
                          <Link to={href} className="rounded-[4px] outline-offset-2 hover:underline hover:underline-offset-4">
                            {c.cell(row, i)}
                          </Link>
                        ) : (
                          c.cell(row, i)
                        ),
                      )}
                    </td>
                  ))}
                  {rowActions && (
                    <td className="w-px whitespace-nowrap border-b border-border-subtle pr-3 text-right align-middle" data-no-row-click="">
                      <div className="flex items-center justify-end gap-1">{rowActions(row)}</div>
                    </td>
                  )}
                </tr>
              );
            })
          )}
        </tbody>
      </table>
    </div>
  );
}
