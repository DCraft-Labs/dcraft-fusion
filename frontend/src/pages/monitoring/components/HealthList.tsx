import { Link } from "react-router-dom";
import { ChevronRight } from "lucide-react";
import { StatusBadge } from "@/components/ui/status-badge";
import { Skeleton } from "@/components/ui/skeleton";
import { cn } from "@/lib/utils";
import type { HealthRow } from "./health-rows";

interface HealthListProps {
  rows: HealthRow[];
  loading?: boolean;
  className?: string;
}

/** Hairline-divided list of platform components with an icon + text status. */
export function HealthList({ rows, loading, className }: HealthListProps) {
  if (loading) {
    return (
      <ul className={cn("divide-y divide-border-subtle", className)} aria-busy="true">
        {Array.from({ length: 4 }).map((_, i) => (
          <li key={i} className="flex items-center justify-between gap-4 px-4 py-3 sm:px-5">
            <div className="space-y-1.5">
              <Skeleton className="h-3.5 w-32" />
              <Skeleton className="h-3 w-44" />
            </div>
            <Skeleton className="h-5 w-16 rounded-full" />
          </li>
        ))}
      </ul>
    );
  }

  return (
    <ul className={cn("divide-y divide-border-subtle", className)}>
      {rows.map((r) => {
        const body = (
          <>
            <div className="min-w-0 flex-1">
              <p className="truncate text-ui font-medium text-foreground">{r.name}</p>
              <p className="truncate text-xs text-muted-foreground">{r.detail}</p>
            </div>
            <StatusBadge kind={r.kind} label={r.label} size="sm" />
            {r.href && <ChevronRight className="size-4 shrink-0 text-faint" aria-hidden="true" />}
          </>
        );
        return (
          <li key={r.id}>
            {r.href ? (
              <Link
                to={r.href}
                className="flex min-h-14 items-center gap-3 px-4 py-2.5 transition-colors duration-150 hover:bg-surface-3 focus-visible:-outline-offset-2 sm:px-5"
              >
                {body}
              </Link>
            ) : (
              <div className="flex min-h-14 items-center gap-3 px-4 py-2.5 sm:px-5">{body}</div>
            )}
          </li>
        );
      })}
    </ul>
  );
}
