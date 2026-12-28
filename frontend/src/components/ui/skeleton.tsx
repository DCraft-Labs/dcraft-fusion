import { cn } from "@/lib/utils";

/**
 * Skeleton: placeholder block shaped like the content it stands in for.
 * The shimmer is disabled under prefers-reduced-motion.
 */
export function Skeleton({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("skeleton-shimmer rounded-md", className)} aria-hidden="true" {...props} />;
}

/** A stack of skeleton text lines with decreasing widths. */
export function SkeletonText({ lines = 3, className }: { lines?: number; className?: string }) {
  return (
    <div className={cn("space-y-2", className)} aria-hidden="true">
      {Array.from({ length: lines }).map((_, i) => (
        <Skeleton key={i} className="h-3.5" style={{ width: `${Math.max(40, 92 - i * 14)}%` }} />
      ))}
    </div>
  );
}
