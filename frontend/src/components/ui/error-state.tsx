import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { CircleAlert, RefreshCw, SearchX } from "lucide-react";
import { formatApiDetail, isNotFound } from "@/lib/api-errors";
import { Button } from "./button";
import { EmptyState } from "./empty-state";
import { InlineAlert } from "./inline-alert";
import { RelativeTime } from "./relative-time";

interface ErrorStateProps {
  error?: unknown;
  title?: ReactNode;
  onRetry?: () => void;
  retrying?: boolean;
  secondaryAction?: ReactNode;
  titleAs?: "p" | "h1";
  variant?: "dashed" | "plain";
  size?: "sm" | "md";
  className?: string;
}

function describe(error: unknown): string {
  // `true`/null: a retry is in flight and the previous error object is gone.
  return error && error !== true ? formatApiDetail(error) : "The request to the server failed.";
}

/** "We couldn't load this", never to be confused with "there is nothing here". */
export function ErrorState({ error, title = "Couldn't load this", onRetry, retrying, secondaryAction, ...rest }: ErrorStateProps) {
  return (
    <div role="alert">
      <EmptyState
        {...rest}
        icon={<CircleAlert />}
        title={title}
        description={describe(error)}
        action={
          onRetry && (
            <Button variant="outline" size="sm" onClick={() => onRetry()} loading={retrying}>
              <RefreshCw />
              Retry
            </Button>
          )
        }
        secondaryAction={secondaryAction}
      />
    </div>
  );
}

interface DetailLoadErrorProps {
  error: unknown;
  /** "Connection", "Source", ... */
  what: string;
  backTo: string;
  backLabel: string;
  onRetry: () => void;
}

/** For a detail page with no record: a 404 is "not found", anything else is an error. */
export function DetailLoadError({ error, what, backTo, backLabel, onRetry }: DetailLoadErrorProps) {
  const back = (
    <Button asChild variant="outline" size="sm">
      <Link to={backTo}>{backLabel}</Link>
    </Button>
  );
  if (isNotFound(error)) {
    return (
      <EmptyState
        icon={<SearchX />}
        titleAs="h1"
        title={`${what} not found`}
        description="It may have been deleted, or you may not have access to it."
        action={back}
      />
    );
  }
  return <ErrorState titleAs="h1" error={error} title={`Couldn't load this ${what.toLowerCase()}`} onRetry={onRetry} secondaryAction={back} />;
}

interface StaleQuery {
  data: unknown;
  isError: boolean;
  isFetching: boolean;
  error: unknown;
  dataUpdatedAt: number;
  refetch: () => unknown;
}

/** A refresh failed while older data is still on screen: say so. */
export function StaleNotice({ queries }: { queries: StaleQuery[] }) {
  const stale = queries.filter((q) => q.isError && q.data !== undefined);
  if (stale.length === 0) return null;
  return (
    <InlineAlert
      tone="warning"
      title="Couldn't refresh. What you see may be out of date."
      action={
        <Button size="sm" variant="outline" loading={stale.some((q) => q.isFetching)} onClick={() => stale.forEach((q) => q.refetch())}>
          <RefreshCw />
          Retry
        </Button>
      }
    >
      Last received <RelativeTime date={Math.min(...stale.map((q) => q.dataUpdatedAt))} />. {describe(stale[0].error)}
    </InlineAlert>
  );
}
