import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { formatApiDetail } from "@/lib/api-errors";

interface QueryErrorProps {
  /** What failed to load, e.g. "alert rules". */
  what: string;
  error: unknown;
  onRetry: () => void;
  /** Older data is still on screen. */
  stale?: boolean;
  className?: string;
}

/** A failed request, so it never reads as an empty list. */
export function QueryError({ what, error, onRetry, stale, className }: QueryErrorProps) {
  return (
    <InlineAlert
      tone="error"
      className={className}
      title={`Couldn't ${stale ? "refresh" : "load"} ${what}`}
      action={
        <Button type="button" size="sm" variant="outline" onClick={onRetry}>
          Retry
        </Button>
      }
    >
      {formatApiDetail(error)}
      {stale && " Showing the last data received."}
    </InlineAlert>
  );
}
