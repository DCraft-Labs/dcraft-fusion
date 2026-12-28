import { QueryClient } from "@tanstack/react-query";
import { errorStatus } from "./api-errors";

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 30 * 1000,
      // A 4xx will not change on a second try; other failures get one retry.
      retry: (failureCount, error) => {
        const status = errorStatus(error);
        return !(status && status >= 400 && status < 500) && failureCount < 1;
      },
      // "online" (the default) pauses queries while offline, which leaves pages
      // with no data and no error, i.e. looking empty. Let them fail instead.
      networkMode: "always",
      refetchOnWindowFocus: false,
      refetchOnMount: true,
    },
  },
});

interface QueryOutcome {
  data: unknown;
  isError: boolean;
  errorUpdateCount: number;
}

/**
 * Nothing to show because the request failed. Stays true while a poll retries
 * (React Query resets a data-less query to "pending" on every refetch).
 */
export function loadFailed(q: QueryOutcome): boolean {
  return q.data === undefined && (q.isError || q.errorUpdateCount > 0);
}
