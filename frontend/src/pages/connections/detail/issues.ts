import { formatApiDetail } from "@/lib/api-errors";
import type { StatusKind } from "@/lib/status";
import { formatCompact } from "@/lib/utils";
import type { WorkerHeartbeat } from "@/pages/monitoring/components/live";
import type { LiveStats } from "./live-data";
import type { Issue } from "./PipelinePosition";
import type { RetryMessage } from "./use-connection-mutations";
import type { LoadProgress } from "@/lib/records";
import { formatExact } from "@/lib/relative";

export function describeLoadError(loadProgress: LoadProgress | undefined): string {
  const partitions = loadProgress?.partitions ?? [];
  const failedPartitions = partitions.filter((p) => p.status === "failed");
  const loadErrorText =
    loadProgress?.error_message ||
    loadProgress?.error ||
    (failedPartitions.length > 0
      ? `${failedPartitions.length} of ${loadProgress?.partitions_total ?? partitions.length} initial-load partition(s) failed.`
      : "Initial load failed before completing.");

  return loadErrorText;
}

interface QueryLike {
  data: unknown;
  error: unknown;
  isError: boolean;
  isFetching: boolean;
  refetch: () => unknown;
}

interface IssueInput {
  kind: StatusKind;
  isDraftOrInactive: boolean;
  phase: string | undefined;
  loadErrorText: string;
  stats: LiveStats | undefined;
  statsFailed: boolean;
  statsQuery: QueryLike;
  connectionQuery: QueryLike;
  loadStatusFailed: boolean;
  loadQuery: QueryLike;
  stopsQuery: QueryLike;
  worker: WorkerHeartbeat | undefined;
  retryMsg: RetryMessage | null;
  dismissRetry: () => void;
  retryAction: Issue["action"];
}

/** Everything wrong with a connection, most pressing first: the band shows one, the drawer all of them. */
export function buildIssues({
  kind,
  isDraftOrInactive,
  phase,
  loadErrorText,
  stats,
  statsFailed,
  statsQuery,
  connectionQuery,
  loadStatusFailed,
  loadQuery,
  stopsQuery,
  worker,
  retryMsg,
  dismissRetry,
  retryAction,
}: IssueInput): Issue[] {
  const stale = [connectionQuery, statsQuery].filter((q) => q.isError && q.data !== undefined);
  const lastCommit = stats?.last_commit_at ?? stats?.last_sync_at;

  // Most pressing first: the band shows one, the drawer all of them.
  const issues: Issue[] = [];
  if (retryMsg)
    issues.push({
      id: "retry",
      tone: retryMsg.kind === "success" ? "healthy" : "failed",
      title: retryMsg.kind === "success" ? "Initial load enqueued" : "Could not retry initial load",
      text: retryMsg.text,
      onDismiss: dismissRetry,
    });
  if (phase === "failed")
    issues.push({ id: "load", tone: "failed", title: "Initial load failed", text: loadErrorText, action: retryAction });
  else if (stats?.initial_load_failed)
    issues.push({ id: "load", tone: "failed", title: "Initial load failed", text: "It has not completed since.", action: retryAction });
  if (statsFailed || stale.length > 0)
    issues.push({
      id: "stale",
      tone: "lagging",
      title: stale.length ? "Couldn't refresh" : "Couldn't load live stats",
      text: stale.length ? "What you see may be out of date." : formatApiDetail(statsQuery.error ?? "The request failed."),
      action: {
        label: "Retry",
        loading: statsQuery.isFetching || connectionQuery.isFetching,
        onClick: () => void (connectionQuery.refetch(), statsQuery.refetch()),
      },
    });
  if (loadStatusFailed)
    issues.push({
      id: "load-status",
      tone: "lagging",
      title: "Initial load status unavailable",
      text: formatApiDetail(loadQuery.error ?? "The request failed."),
      action: { label: "Retry", loading: loadQuery.isFetching, onClick: () => void loadQuery.refetch() },
    });
  if (stopsQuery.isError)
    issues.push({
      id: "capture",
      tone: "lagging",
      title: "Couldn't check whether copying stopped",
      text: formatApiDetail(stopsQuery.error ?? "The request failed."),
      action: { label: "Retry", loading: stopsQuery.isFetching, onClick: () => void stopsQuery.refetch() },
    });
  if (kind === "failed" && stats?.sink_last_error)
    issues.push({ id: "error", tone: "failed", title: "Connection error", text: stats.sink_last_error });
  if (kind === "paused" && !isDraftOrInactive)
    issues.push({ id: "paused", tone: "paused", title: "Paused", text: "Resume continues from where it stopped." });
  if (kind === "lagging")
    issues.push({
      id: "lag",
      tone: "lagging",
      title: "Behind the source",
      text:
        stats?.sink_errors && stats.sink_last_error
          ? `${formatCompact(stats.sink_errors)} sink errors, last: ${stats.sink_last_error}`
          : lastCommit
            ? `last commit ${formatExact(lastCommit)}`
            : "The writer has not reported why.",
    });
  if (worker?.last_error && /fail|error/i.test(worker.status ?? ""))
    issues.push({ id: "worker", tone: "failed", title: "Capture worker error", text: worker.last_error });

  return issues;
}
