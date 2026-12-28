import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { cn } from "@/lib/utils";
import { Stat, type DeltaTone } from "./stat";
import { Sparkline } from "./sparkline";
import { LiveDot } from "./live-dot";

export interface Metric {
  id?: string;
  label: ReactNode;
  value: ReactNode;
  unit?: ReactNode;
  hint?: ReactNode;
  delta?: ReactNode;
  deltaTone?: DeltaTone;
  trend?: "up" | "down";
  /** Series for an inline sparkline, or any node for the right-hand slot. */
  sparkline?: Array<number | null | undefined> | ReactNode;
  /** Flow color for the sparkline (1 cyan, 2 iris, 3 magenta). */
  sparklineColor?: 1 | 2 | 3;
  /** Live metric: flashes on change and shows a pulsing dot next to the label. */
  live?: boolean;
  icon?: ReactNode;
  mono?: boolean;
  loading?: boolean;
  /** Make the whole cell a link to the detail view for this metric. */
  href?: string;
}

interface MetricStripProps {
  metrics?: Metric[];
  /** Alternatively compose <MetricStripItem> children. */
  children?: ReactNode;
  /** `panel` (default): bordered band with hairline dividers. `bare`: no outer chrome. */
  variant?: "panel" | "bare";
  /** Show skeleton values for every metric. */
  loading?: boolean;
  size?: "sm" | "md";
  className?: string;
  "aria-label"?: string;
}

/**
 * Horizontal strip of metrics separated by hairlines. Replaces rows of stat
 * cards. Wraps to 2 columns under 768px (an odd last cell spans both).
 */
export function MetricStrip({
  metrics,
  children,
  variant = "panel",
  loading,
  size = "md",
  className,
  "aria-label": ariaLabel,
}: MetricStripProps) {
  return (
    <section
      aria-label={ariaLabel}
      className={cn(
        "grid min-w-0 grid-cols-2 overflow-hidden md:grid-cols-[repeat(auto-fit,minmax(8.5rem,1fr))]",
        "[&>*:last-child:nth-child(odd)]:col-span-2 md:[&>*:last-child:nth-child(odd)]:col-span-1",
        variant === "panel" ? "rounded-lg border border-border bg-card" : "bg-background",
        className,
      )}
    >
      {metrics?.map((m, i) => (
        <MetricStripItem key={m.id ?? i} {...m} loading={loading || m.loading} size={size} variant={variant} />
      ))}
      {children}
    </section>
  );
}

export function MetricStripItem({
  label,
  value,
  unit,
  hint,
  delta,
  deltaTone,
  trend,
  sparkline,
  sparklineColor = 1,
  live,
  icon,
  mono,
  loading,
  href,
  size = "md",
  variant = "panel",
}: Metric & { size?: "sm" | "md"; variant?: "panel" | "bare" }) {
  const slot = Array.isArray(sparkline) ? (
    <Sparkline data={sparkline} color={sparklineColor} className="h-8 w-full min-w-8 max-w-24 shrink" />
  ) : (
    sparkline
  );
  const body = (
    <Stat
      label={
        live ? (
          <span className="inline-flex items-center gap-1.5">
            {label}
            <LiveDot tone="flow" srLabel="Live" />
          </span>
        ) : (
          label
        )
      }
      value={value}
      unit={unit}
      hint={hint}
      delta={delta}
      deltaTone={deltaTone}
      trend={trend}
      icon={icon}
      mono={mono}
      loading={loading}
      flash={live}
      size={size}
    >
      {slot}
    </Stat>
  );
  /* Hairline dividers drawn per cell (left + top); the strip's overflow clips the outer ones. */
  const cell = cn(
    "min-w-0",
    variant === "panel"
      ? "bg-card shadow-[-1px_0_0_var(--border),0_-1px_0_var(--border)]"
      : "bg-background shadow-[-1px_0_0_var(--border-subtle),0_-1px_0_var(--border-subtle)]",
    size === "sm" ? "px-3.5 py-3" : "px-4 py-3.5 sm:px-5 sm:py-4",
  );
  if (href) {
    return (
      <Link to={href} className={cn(cell, "transition-colors hover:bg-surface-3 focus-visible:-outline-offset-2")}>
        {body}
      </Link>
    );
  }
  return <div className={cell}>{body}</div>;
}
