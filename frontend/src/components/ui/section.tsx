import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

interface SectionProps {
  title?: ReactNode;
  description?: ReactNode;
  /** Right-aligned header actions (small buttons, links). */
  actions?: ReactNode;
  /** `plain` (default): no chrome. `panel`: bordered surface. Never nest panels. */
  variant?: "plain" | "panel";
  /** Panel only: drop body padding so a table/list can run edge to edge. */
  flush?: boolean;
  id?: string;
  /** Heading level for the title (default 2). */
  as?: "h2" | "h3";
  children?: ReactNode;
  className?: string;
  contentClassName?: string;
}

/** Titled content section. Use instead of a Card when grouping page content. */
export function Section({
  title,
  description,
  actions,
  variant = "plain",
  flush = false,
  id,
  as: Heading = "h2",
  children,
  className,
  contentClassName,
}: SectionProps) {
  const panel = variant === "panel";
  const hasHeader = title || description || actions;
  const headingId = id ? `${id}-title` : undefined;

  return (
    <section
      id={id}
      aria-labelledby={title ? headingId : undefined}
      className={cn("min-w-0", panel && "overflow-clip rounded-lg border border-border bg-card", className)}
    >
      {hasHeader && (
        <div
          className={cn(
            "flex min-w-0 flex-wrap items-start justify-between gap-x-4 gap-y-2",
            panel ? "px-4 pt-4 sm:px-5" : "mb-3",
            panel && (flush ? "pb-3 border-b border-border-subtle" : "pb-0"),
          )}
        >
          <div className="min-w-0 flex-[1_1_14rem]">
            {title && (
              <Heading id={headingId} className="break-words text-sm font-semibold leading-6 text-foreground">
                {title}
              </Heading>
            )}
            {description && <p className="mt-0.5 max-w-[72ch] text-ui text-muted-foreground">{description}</p>}
          </div>
          {actions && <div className="flex shrink-0 items-center gap-2">{actions}</div>}
        </div>
      )}
      <div
        className={cn(
          "min-w-0",
          panel && !flush && (hasHeader ? "px-4 pb-4 pt-3 sm:px-5 sm:pb-5" : "p-4 sm:p-5"),
          contentClassName,
        )}
      >
        {children}
      </div>
    </section>
  );
}
