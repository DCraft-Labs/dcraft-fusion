import { cn } from "@/lib/utils";

type Tone = "accent" | "healthy" | "lagging" | "failed" | "initial" | "flow";

const FILL: Record<Tone, string> = {
  accent: "var(--accent)",
  healthy: "var(--status-healthy)",
  lagging: "var(--status-lagging)",
  failed: "var(--status-failed)",
  initial: "var(--status-initial)",
  flow: "linear-gradient(90deg, var(--flow-1), var(--flow-2))",
};

interface ProgressProps {
  /** 0-100. Omit (or null) for an indeterminate bar. */
  value?: number | null;
  tone?: Tone;
  size?: "xs" | "sm" | "md";
  /** Accessible name, e.g. "Initial load progress". */
  label?: string;
  className?: string;
}

/** Determinate or indeterminate progress bar. */
export function Progress({ value, tone = "accent", size = "sm", label, className }: ProgressProps) {
  const indeterminate = value === undefined || value === null || !Number.isFinite(value);
  const pct = indeterminate ? 0 : Math.min(100, Math.max(0, value));
  return (
    <div
      role="progressbar"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={indeterminate ? undefined : Math.round(pct)}
      className={cn(
        "relative w-full overflow-hidden rounded-full bg-surface-3",
        size === "xs" ? "h-0.5" : size === "sm" ? "h-1" : "h-1.5",
        className,
      )}
    >
      {indeterminate ? (
        <div
          className="absolute inset-y-0 left-0 w-2/5 rounded-full"
          style={{ background: FILL[tone], animation: "fx-indeterminate 1.4s var(--ease-in-out) infinite" }}
        />
      ) : (
        <div
          className="h-full rounded-full transition-[width] duration-300 ease-out"
          style={{ width: `${pct}%`, background: FILL[tone] }}
        />
      )}
    </div>
  );
}
