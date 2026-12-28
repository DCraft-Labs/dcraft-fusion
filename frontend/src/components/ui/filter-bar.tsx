import { forwardRef, useState, type ReactNode } from "react";
import { Search, SlidersHorizontal, X } from "lucide-react";
import { cn } from "@/lib/utils";
import { FieldName } from "./field-name";
import { fieldClasses } from "./field-styles";
import { Button } from "./button";
import { Sheet, SheetBody, SheetContent, SheetFooter, SheetHeader, SheetTitle, SheetDescription } from "./sheet";
import { useBreakpoint } from "./use-media-query";

interface SearchInputProps extends Omit<React.InputHTMLAttributes<HTMLInputElement>, "onChange" | "value"> {
  value: string;
  onValueChange: (value: string) => void;
}

/** Search field with leading icon and a clear button. */
export const SearchInput = forwardRef<HTMLInputElement, SearchInputProps>(
  ({ value, onValueChange, className, placeholder = "Search", ...props }, ref) => (
    <div className={cn("relative min-w-0", className)}>
      <Search
        className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground"
        aria-hidden="true"
      />
      <input
        ref={ref}
        type="search"
        value={value}
        onChange={(e) => onValueChange(e.target.value)}
        placeholder={placeholder}
        aria-label={props["aria-label"] ?? placeholder}
        className={cn(
          fieldClasses,
          "flex h-9 py-1 pl-8 pr-8 pointer-coarse:h-11 [&::-webkit-search-cancel-button]:hidden",
        )}
        {...props}
      />
      {value && (
        <button
          type="button"
          onClick={() => onValueChange("")}
          aria-label="Clear search"
          className="absolute right-1 top-1/2 flex size-7 -translate-y-1/2 items-center justify-center rounded-[5px] text-muted-foreground transition-colors hover:bg-surface-3 hover:text-foreground"
        >
          <X className="size-3.5" />
        </button>
      )}
    </div>
  ),
);
SearchInput.displayName = "SearchInput";

interface FilterFieldProps {
  label: string;
  children: ReactNode;
  className?: string;
}

/**
 * Wraps one filter control. The label is visually hidden in the inline bar
 * (the control's placeholder carries it) and shown in the mobile sheet.
 */
export function FilterField({ label, children, className }: FilterFieldProps) {
  return (
    <div className={cn("flex min-w-0 flex-col gap-1.5", className)} role="group" aria-label={label}>
      <span className="text-ui font-medium text-foreground md:sr-only">{label}</span>
      <FieldName.Provider value={label}>{children}</FieldName.Provider>
    </div>
  );
}

interface FilterBarProps {
  search?: { value: string; onChange: (value: string) => void; placeholder?: string };
  /** Filter controls (Selects etc.), ideally each wrapped in <FilterField>. */
  filters?: ReactNode;
  /** Number of active (non-default) filters; drives the badge and the Clear button. */
  activeCount?: number;
  onClear?: () => void;
  /** Right-aligned controls that stay visible on mobile (view toggle, refresh). */
  actions?: ReactNode;
  /** e.g. "12 connections". Shown on the right on >=768px. */
  resultLabel?: ReactNode;
  className?: string;
}

/**
 * Search + filters. >=768px: one inline row. <768px: search stays visible and
 * filters move into a "Filters (n)" bottom sheet.
 */
export function FilterBar({
  search,
  filters,
  activeCount = 0,
  onClear,
  actions,
  resultLabel,
  className,
}: FilterBarProps) {
  const desktop = useBreakpoint("md");
  const [open, setOpen] = useState(false);

  const searchEl = search && (
    <SearchInput
      value={search.value}
      onValueChange={search.onChange}
      placeholder={search.placeholder ?? "Search"}
      className="flex-1 md:w-72 md:flex-none"
    />
  );

  if (desktop) {
    return (
      <div className={cn("flex min-w-0 flex-wrap items-center gap-2", className)}>
        {searchEl}
        {filters && (
          <div className="flex min-w-0 flex-wrap items-center gap-2 [&_[data-slot=select-trigger]]:w-auto [&_[data-slot=select-trigger]]:min-w-36">
            {filters}
          </div>
        )}
        {activeCount > 0 && onClear && (
          <Button variant="ghost" size="sm" onClick={onClear}>
            <X />
            Clear{activeCount > 1 ? ` (${activeCount})` : ""}
          </Button>
        )}
        {(resultLabel || actions) && (
          <div className="ml-auto flex items-center gap-2">
            {resultLabel && <span className="num text-ui text-muted-foreground">{resultLabel}</span>}
            {actions}
          </div>
        )}
      </div>
    );
  }

  return (
    <div className={cn("flex min-w-0 items-center gap-2", className)}>
      {searchEl}
      {filters && (
        <Sheet open={open} onOpenChange={setOpen}>
          <Button
            variant="outline"
            className={cn("shrink-0", activeCount > 0 && "border-primary/50 text-foreground")}
            onClick={() => setOpen(true)}
            aria-label={activeCount > 0 ? `Filters, ${activeCount} active` : "Filters"}
          >
            <SlidersHorizontal />
            Filters
            {activeCount > 0 && (
              <span className="num ml-0.5 inline-flex h-5 min-w-5 items-center justify-center rounded-full bg-accent-solid px-1 text-[11px] font-semibold text-primary-foreground">
                {activeCount}
              </span>
            )}
          </Button>
          <SheetContent side="bottom">
            <SheetHeader>
              <SheetTitle>Filters</SheetTitle>
              <SheetDescription className="sr-only">Narrow the list</SheetDescription>
            </SheetHeader>
            <SheetBody className="flex flex-col gap-4 pb-4 [&_[data-slot=select-trigger]]:w-full">{filters}</SheetBody>
            <SheetFooter>
              {onClear && (
                <Button variant="ghost" className="flex-1" onClick={onClear} disabled={activeCount === 0}>
                  Clear all
                </Button>
              )}
              <Button className="flex-1" onClick={() => setOpen(false)}>
                Show results
              </Button>
            </SheetFooter>
          </SheetContent>
        </Sheet>
      )}
      {actions && <div className="flex shrink-0 items-center gap-2">{actions}</div>}
    </div>
  );
}
