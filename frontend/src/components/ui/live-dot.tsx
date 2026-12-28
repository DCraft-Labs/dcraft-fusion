import { cn } from "@/lib/utils";

type Tone = "healthy" | "lagging" | "degraded" | "failed" | "paused" | "initial" | "accent" | "flow";

const COLOR: Record<Tone, string> = {
  healthy: "var(--status-healthy)",
  lagging: "var(--status-lagging)",
  degraded: "var(--status-degraded)",
  failed: "var(--status-failed)",
  paused: "var(--status-paused)",
  initial: "var(--status-initial)",
  accent: "var(--accent)",
  flow: "var(--flow-1)",
};

interface LiveDotProps {
  tone?: Tone;
  /** Pulse while data is flowing. Static under reduced motion or when false. Default true. */
  live?: boolean;
  size?: "sm" | "md";
  /** Visible text next to the dot (e.g. "Live"). Use `srLabel` for screen-reader-only text. */
  label?: React.ReactNode;
  srLabel?: string;
  className?: string;
}

/** Pulsing status dot for live state. Pair with text; never the only signal. */
export function LiveDot({ tone = "healthy", live = true, size = "sm", label, srLabel, className }: LiveDotProps) {
  const color = COLOR[tone];
  const dim = size === "sm" ? "size-2" : "size-2.5";
  return (
    <span className={cn("inline-flex items-center gap-1.5", className)}>
      <span className={cn("relative inline-flex shrink-0", dim)} aria-hidden="true">
        {live && (
          <span
            className="motion-ping absolute inset-0 rounded-full"
            style={{ backgroundColor: color, animation: "fx-ping 1.8s var(--ease-out) infinite" }}
          />
        )}
        <span className={cn("relative rounded-full", dim)} style={{ backgroundColor: color }} />
      </span>
      {label && <span className="text-ui font-medium text-foreground">{label}</span>}
      {srLabel && <span className="sr-only">{srLabel}</span>}
    </span>
  );
}
