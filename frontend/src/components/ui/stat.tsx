import type { ReactNode } from "react";
import { ArrowDownRight, ArrowUpRight } from "lucide-react";
import { cn } from "@/lib/utils";
import { Skeleton } from "./skeleton";
import { useFlashKey } from "./use-flash";

export type DeltaTone = "positive" | "negative" | "neutral";

/**
 * Stat: one inline metric (label, value, unit, delta). No card chrome; place
 * several in a <MetricStrip> or inline in a header/section. Only render a Stat
 * when the metric is actually fed by data.
 */
interface StatProps {
  label: ReactNode;
  value: ReactNode;
  unit?: ReactNode;
  icon?: ReactNode;
  /** Secondary line under the value (context, comparison window). */
  hint?: ReactNode;
  /** e.g. "+12%" or "-3 s". Colored by deltaTone, with a direction arrow when `trend` is set. */
  delta?: ReactNode;
  deltaTone?: DeltaTone;
  trend?: "up" | "down";
  /** Slot to the right of the value (e.g. a <Sparkline>). */
  children?: ReactNode;
  /** Monospace value (ids, offsets). Numbers are tabular by default. */
  mono?: boolean;
  size?: "sm" | "md" | "lg";
  /** Briefly highlight the value when it changes (live data). */
  flash?: boolean;
  loading?: boolean;
  className?: string;
}

const VALUE_SIZE = {
  sm: "text-sm font-semibold",
  md: "text-xl font-semibold tracking-[-0.01em]",
  lg: "text-2xl font-semibold tracking-[-0.02em]",
} as const;

export function Stat({
  label,
  value,
  unit,
  icon,
  hint,
  delta,
  deltaTone = "neutral",
  trend,
  children,
  mono,
  size = "md",
  flash = false,
  loading = false,
  className,
}: StatProps) {
  const flashKey = useFlashKey(typeof value === "string" || typeof value === "number" ? value : null, flash);
  const TrendIcon = trend === "up" ? ArrowUpRight : trend === "down" ? ArrowDownRight : null;

  return (
    <div className={cn("flex min-w-0 flex-col gap-1", className)}>
      <div className="flex min-w-0 items-center gap-1.5 type-label [&_svg]:size-3.5 [&_svg]:shrink-0">
        {icon}
        <span className="truncate">{label}</span>
      </div>
      <div className="flex min-w-0 items-end justify-between gap-3">
        {loading ? (
          <Skeleton className={cn("my-1 w-20", size === "sm" ? "h-4" : size === "md" ? "h-6" : "h-7")} />
        ) : (
          <div className="flex shrink-0 items-baseline gap-1">
            <span
              key={flashKey}
              className={cn(
                "num -mx-1 whitespace-nowrap rounded-[5px] px-1 text-foreground",
                VALUE_SIZE[size],
                mono && "font-mono font-medium tracking-normal",
                flashKey > 0 && "fx-flash",
              )}
            >
              {value}
            </span>
            {unit && <span className="shrink-0 text-ui text-muted-foreground">{unit}</span>}
          </div>
        )}
        {children && <div className="flex min-w-0 flex-1 items-end justify-end">{children}</div>}
      </div>
      {(delta || hint) && !loading && (
        <div className="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
          {delta && (
            <span
              className={cn(
                "num inline-flex shrink-0 items-center gap-0.5 font-medium",
                deltaTone === "positive" && "text-[var(--status-healthy)]",
                deltaTone === "negative" && "text-[var(--status-failed)]",
                deltaTone === "neutral" && "text-muted-foreground",
              )}
            >
              {TrendIcon && <TrendIcon className="size-3.5" aria-hidden="true" />}
              {delta}
            </span>
          )}
          {hint && <span className="min-w-0 break-words">{hint}</span>}
        </div>
      )}
    </div>
  );
}
