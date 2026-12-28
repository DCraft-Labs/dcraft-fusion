import { useState } from "react";
import { useMediaQuery } from "@/components/ui/use-media-query";
import { cn } from "@/lib/utils";

/**
 * Two panels stacked in a side column. On short desktop screens half a column
 * shows almost nothing, so they take turns instead, switched from the header.
 */
export function useSidePanels<K extends string>(keys: readonly [K, K], labels: readonly [string, string]) {
  const short = useMediaQuery("(min-width: 1024px) and (max-height: 660px)");
  const [active, setActive] = useState<K>(keys[0]);
  return {
    column: cn("grid min-h-0 gap-3 max-lg:contents", short ? "grid-rows-[minmax(0,1fr)]" : "grid-rows-[minmax(0,1fr)_minmax(0,1fr)]"),
    hidden: (key: K) => (short && active !== key ? "lg:hidden" : ""),
    toggle: short ? (
      <div role="group" aria-label="Side panel" className="flex gap-0.5">
        {keys.map((key, i) => (
          <button
            key={key}
            type="button"
            aria-pressed={active === key}
            onClick={() => setActive(key)}
            className={cn(
              "h-7 whitespace-nowrap rounded-md border px-2 text-xs font-medium",
              active === key ? "border-border-strong text-foreground" : "border-transparent text-muted-foreground",
            )}
          >
            {labels[i]}
          </button>
        ))}
      </div>
    ) : undefined,
  };
}
