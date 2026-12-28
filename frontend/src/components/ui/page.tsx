import * as React from "react";
import { cn } from "@/lib/utils";

interface PageProps extends React.HTMLAttributes<HTMLDivElement> {
  /**
   * `full` (default): uses the shell's content width (max 1440px).
   * `narrow`: ~768px reading/form width (settings, create/edit forms).
   * `medium`: ~1024px (wizards, detail pages with one main column).
   */
  width?: "full" | "medium" | "narrow";
  /**
   * The page is exactly one viewport tall: the shell stops scrolling and the
   * page's own panels scroll inside it (see MainLayout, `data-page-fit`).
   */
  fit?: boolean;
}

/** Page root: vertical rhythm between header, strips and sections. */
export function Page({ width = "full", fit = false, className, ...props }: PageProps) {
  return (
    <div
      data-page-fit={fit ? "" : undefined}
      className={cn(
        "flex min-w-0 flex-col gap-6 md:gap-8",
        fit && "min-h-0 flex-1 gap-2.5 md:gap-3",
        width === "narrow" && "mx-auto w-full max-w-3xl",
        width === "medium" && "mx-auto w-full max-w-5xl",
        className,
      )}
      {...props}
    />
  );
}
