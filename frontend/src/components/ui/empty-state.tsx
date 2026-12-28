import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

/**
 * EmptyState: teach what this area is, why it is empty and the one action
 * to take. Use instead of a bare "No data" row.
 */
interface EmptyStateProps {
  icon?: ReactNode;
  /** Larger visual above the title (e.g. a <FlowPath> preview). Replaces the icon. */
  illustration?: ReactNode;
  title: ReactNode;
  /** "h1" when this is all there is on the screen, so that the screen has a heading. */
  titleAs?: "p" | "h1";
  description?: ReactNode;
  /** Primary call to action (a Button). */
  action?: ReactNode;
  /** Secondary action (a ghost/link Button, docs link). */
  secondaryAction?: ReactNode;
  /** `dashed` (default): dashed outline. `plain`: no border (inside a panel or table). */
  variant?: "dashed" | "plain";
  size?: "sm" | "md";
  className?: string;
}

export function EmptyState({
  icon,
  illustration,
  title,
  titleAs: Title = "p",
  description,
  action,
  secondaryAction,
  variant = "dashed",
  size = "md",
  className,
}: EmptyStateProps) {
  return (
    <div
      className={cn(
        "flex min-w-0 flex-col items-center justify-center text-center",
        variant === "dashed" && "rounded-lg border border-dashed border-border-strong",
        size === "md" ? "gap-4 px-6 py-12 sm:py-16" : "gap-3 px-4 py-8",
        className,
      )}
    >
      {illustration ??
        (icon && (
          <div
            className={cn(
              "flex items-center justify-center rounded-lg border border-border bg-surface-2 text-muted-foreground",
              size === "md" ? "size-11 [&_svg]:size-5" : "size-9 [&_svg]:size-4",
            )}
            aria-hidden="true"
          >
            {icon}
          </div>
        ))}
      <div className="max-w-md space-y-1.5">
        <Title className={cn("font-semibold text-foreground", size === "md" ? "text-base" : "text-sm")}>{title}</Title>
        {description && <div className="text-ui text-muted-foreground">{description}</div>}
      </div>
      {(action || secondaryAction) && (
        <div className="flex flex-wrap items-center justify-center gap-2 pt-1">
          {action}
          {secondaryAction}
        </div>
      )}
    </div>
  );
}
