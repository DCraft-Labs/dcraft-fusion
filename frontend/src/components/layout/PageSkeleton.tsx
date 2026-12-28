import { Skeleton } from "@/components/ui/skeleton";

/** Placeholder shown inside the shell while a page's code chunk loads. */
export function PageSkeleton() {
  return (
    <div className="flex min-w-0 flex-col gap-6 md:gap-8" aria-busy="true" aria-label="Loading page">
      <div className="space-y-2.5">
        <Skeleton className="h-6 w-48" />
        <Skeleton className="h-4 w-80 max-w-full" />
      </div>
      <Skeleton className="h-[92px] w-full rounded-lg" />
      <div className="overflow-hidden rounded-lg border border-border">
        <div className="h-9 border-b border-border bg-surface-1" />
        {Array.from({ length: 5 }).map((_, i) => (
          <div key={i} className="flex items-center gap-6 border-b border-border-subtle px-4 py-3.5 last:border-0">
            <Skeleton className="h-3.5" style={{ width: `${28 + ((i * 11) % 18)}%` }} />
            <Skeleton className="ml-auto h-3.5 w-16" />
            <Skeleton className="hidden h-3.5 w-24 md:block" />
          </div>
        ))}
      </div>
    </div>
  );
}
