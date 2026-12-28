import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { LiveDot } from "@/components/ui/live-dot";
import { Skeleton } from "@/components/ui/skeleton";
import { Sparkline } from "@/components/ui/sparkline";
import { cn } from "@/lib/utils";

export interface Kpi {
  id: string;
  label: string;
  value: ReactNode;
  hint?: ReactNode;
  live?: boolean;
  series?: Array<number | null>;
  seriesColor?: 1 | 2;
  href?: string;
  onClick?: () => void;
  className?: string;
}

export function KpiStrip({ items, loading }: { items: Kpi[]; loading: boolean }) {
  return (
    <ul
      aria-label="System pulse"
      className="grid shrink-0 grid-cols-3 gap-px overflow-hidden rounded-lg border border-border bg-border md:grid-cols-[repeat(4,minmax(0,1fr))_minmax(0,1.25fr)]"
    >
      {items.map((k) => {
        const body = (
          <>
            <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
              <span className="truncate">{k.label}</span>
              {k.live && <LiveDot tone="flow" />}
            </span>
            {loading ? (
              <Skeleton className="mt-1 h-5 w-16" />
            ) : (
              <span className="flex min-w-0 items-baseline gap-2">
                <span className={cn("num text-lg font-semibold leading-6", k.hint ? "shrink-0" : "min-w-0 truncate")}>{k.value}</span>
                {k.hint && <span className="min-w-0 break-words text-xs leading-tight text-faint">{k.hint}</span>}
              </span>
            )}
            {k.series && k.series.length > 1 && (
              <Sparkline data={k.series} color={k.seriesColor} className="absolute right-2 top-1.5 hidden h-4 w-14 xl:block" />
            )}
          </>
        );
        const cls = "relative block h-full w-full min-w-0 px-3.5 py-1.5 text-left";
        const interactive = "transition-colors hover:bg-surface-3 focus-visible:-outline-offset-2";
        return (
          <li key={k.id} className={cn("min-w-0 bg-card", k.className)}>
            {k.href ? (
              <Link to={k.href} className={cn(cls, interactive)}>
                {body}
              </Link>
            ) : k.onClick ? (
              <button type="button" onClick={k.onClick} className={cn(cls, interactive)}>
                {body}
              </button>
            ) : (
              <div className={cls}>{body}</div>
            )}
          </li>
        );
      })}
    </ul>
  );
}
