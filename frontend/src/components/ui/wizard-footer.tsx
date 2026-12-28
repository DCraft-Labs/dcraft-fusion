import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

interface WizardFooterProps {
  /** Left side (Back / Cancel). */
  start?: ReactNode;
  /** Right side (Next / Create). */
  children: ReactNode;
  /** Status text between the two sides on >=768px ("Draft saved", validation summary). */
  meta?: ReactNode;
  className?: string;
}

/**
 * Wizard / form action bar. Sticky to the bottom of the viewport on <768px
 * (full-bleed, buttons share the width); inline with a top hairline above.
 */
export function WizardFooter({ start, children, meta, className }: WizardFooterProps) {
  return (
    <div
      className={cn(
        "sticky bottom-0 z-[var(--z-sticky)] -mx-4 mt-2 flex items-center gap-2 border-t border-border bg-background px-4 pt-3 pb-safe",
        "md:static md:mx-0 md:mt-4 md:border-border-subtle md:bg-transparent md:px-0 md:pb-0 md:pt-5",
        className,
      )}
    >
      {start && <div className="flex min-w-0 flex-1 items-center gap-2 md:flex-none [&>*]:flex-1 md:[&>*]:flex-none">{start}</div>}
      {meta && <div className="hidden min-w-0 flex-1 truncate text-ui text-muted-foreground md:block">{meta}</div>}
      <div
        className={cn(
          "flex min-w-0 flex-1 items-center justify-end gap-2 [&>*]:flex-1 md:flex-none md:[&>*]:flex-none",
          !meta && "md:ml-auto",
        )}
      >
        {children}
      </div>
    </div>
  );
}
