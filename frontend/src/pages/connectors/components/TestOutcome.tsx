import { Check, X } from "lucide-react";
import { InlineAlert } from "@/components/ui/inline-alert";
import { formatApiDetail } from "@/lib/api-errors";
import type { TestAnswer } from "@/lib/records";
import { LinesToRun } from "@/pages/platform/capture/TableWarning";

interface TestOutcomeProps {
  /** Response body of POST .../test-connection. */
  data?: TestAnswer | null;
  /** Request error (network / HTTP failure). */
  error?: unknown;
  /** What was tested, used in the headline ("Source", "Destination"). */
  subject: string;
  onDismiss?: () => void;
}

/** Result of a connection test as an inline alert, with per-check rows when the API returns them. */
export function TestOutcome({ data, error, subject, onDismiss }: TestOutcomeProps) {
  if (error) {
    return (
      <InlineAlert tone="error" title={`${subject} test could not run`} onDismiss={onDismiss}>
        {formatApiDetail(error)}
      </InlineAlert>
    );
  }
  if (!data) return null;
  const ok = data.status === "success" || data.ok === true;
  const checks = Array.isArray(data.checks) ? data.checks : [];
  const message = data.message ?? data.error_details ?? data.error;
  return (
    <InlineAlert
      tone={!ok ? "error" : data.warning ? "warning" : "success"}
      title={ok ? `${subject} is reachable` : `${subject} is unreachable`}
      onDismiss={onDismiss}
    >
      {message && <p className="break-words">{message}</p>}
      {checks.length > 0 && (
        <ul className="mt-2 space-y-1">
          {checks.map((c) => (
            <li key={c.label} className="flex items-start gap-2">
              {c.ok ? <Check className="mt-0.5 size-3.5 shrink-0 text-success" aria-hidden="true" /> : <X className="mt-0.5 size-3.5 shrink-0 text-destructive" aria-hidden="true" />}
              <span className="min-w-0">
                {c.label}
                {c.message && <span className="block text-xs text-muted-foreground break-words">{c.message}</span>}
              </span>
            </li>
          ))}
        </ul>
      )}
      {data.warning && <p className="mt-2 break-words">{data.warning}</p>}
      {data.warning_sql && <LinesToRun sql={data.warning_sql} />}
    </InlineAlert>
  );
}
