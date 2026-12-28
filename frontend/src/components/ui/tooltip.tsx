import * as React from "react";
import * as TooltipPrimitive from "@radix-ui/react-tooltip";
import { cn } from "@/lib/utils";

interface TooltipProps {
  content: React.ReactNode;
  children: React.ReactElement;
  side?: "top" | "right" | "bottom" | "left";
  align?: "start" | "center" | "end";
  delayDuration?: number;
  /** Render nothing extra when false (e.g. only show a label tooltip in the icon rail). */
  enabled?: boolean;
  className?: string;
}

/** Text tooltip for icon-only controls. Supplementary only: never the sole carrier of essential info. */
export function Tooltip({
  content,
  children,
  side = "top",
  align = "center",
  delayDuration = 300,
  enabled = true,
  className,
}: TooltipProps) {
  if (!enabled || content == null || content === "") return children;
  return (
    <TooltipPrimitive.Provider delayDuration={delayDuration} skipDelayDuration={200}>
      <TooltipPrimitive.Root>
        <TooltipPrimitive.Trigger asChild>{children}</TooltipPrimitive.Trigger>
        <TooltipPrimitive.Portal>
          <TooltipPrimitive.Content
            side={side}
            align={align}
            sideOffset={6}
            collisionPadding={8}
            className={cn(
              "fx-pop z-[var(--z-tooltip)] max-w-xs rounded-md border border-border bg-surface-4 px-2 py-1 text-xs font-medium text-foreground shadow-[var(--shadow-2)]",
              className,
            )}
          >
            {content}
          </TooltipPrimitive.Content>
        </TooltipPrimitive.Portal>
      </TooltipPrimitive.Root>
    </TooltipPrimitive.Provider>
  );
}
