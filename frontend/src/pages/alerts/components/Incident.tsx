import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { CircleDot } from "lucide-react";
import { api } from "@/lib/api";
import { RelativeTime } from "@/components/ui/relative-time";
import { Section } from "@/components/ui/section";
import { Skeleton } from "@/components/ui/skeleton";
import { AlertStateBadge } from "./AlertStateBadge";
import { QueryError } from "./QueryError";
import { SeverityBadge } from "./SeverityBadge";
import type { Alert, Incident, RelatedAlert, TimelineEntry } from "./api";
import { formatExact } from "@/lib/relative";

function useIncident(id: string) {
  return useQuery({
    queryKey: ["alerts", id, "incident"],
    queryFn: () => api.get<Incident>(`/alerts/${id}/incident`).then((r) => r.data),
    refetchInterval: (query) => (query.state.data ? 15_000 : false),
  });
}

const COLOR: Record<TimelineEntry["kind"], string> = {
  raised: "var(--status-failed)",
  joined: "var(--status-degraded)",
  not_sent: "var(--status-failed)",
  escalated: "var(--status-lagging)",
  sent: "var(--status-initial)",
  note: "var(--status-initial)",
  confirmed: "var(--status-healthy)",
  resolved: "var(--status-healthy)",
};

const PENDING: Partial<Record<Alert["status"], string>> = {
  active: "Waiting for somebody to confirm it",
  acknowledged: "Not resolved yet",
};

function Step({ color, last, children }: { color?: string; last: boolean; children: React.ReactNode }) {
  return (
    <li className="relative flex gap-3 pb-5 last:pb-0">
      {!last && <span className="absolute left-[7px] top-5 bottom-0 w-px bg-border" aria-hidden="true" />}
      <span
        className="relative mt-0.5 flex size-4 shrink-0 items-center justify-center rounded-full bg-background text-faint"
        style={color ? { color } : undefined}
        aria-hidden="true"
      >
        <CircleDot className="size-4" />
      </span>
      <div className="min-w-0">{children}</div>
    </li>
  );
}

export function IncidentTimeline({ id, status }: { id: string; status: Alert["status"] }) {
  const { data, isError, error, refetch } = useIncident(id);
  if (!data) return isError ? <QueryError what="the time line" error={error} onRetry={() => refetch()} /> : <Skeleton className="h-32 w-full" />;
  const pending = PENDING[status];
  return (
    <ol>
      {data.timeline.map((e, i) => (
        <Step key={`${e.at}-${e.kind}-${i}`} color={COLOR[e.kind]} last={!pending && i === data.timeline.length - 1}>
          <p className="break-words text-ui font-medium text-foreground">
            {e.alert_id ? (
              <Link to={`/alerts/${e.alert_id}`} className="hover:underline">
                {e.text}
              </Link>
            ) : (
              e.text
            )}
          </p>
          {e.detail && <p className="break-words text-xs text-muted-foreground">{e.detail}</p>}
          <p className="text-xs text-muted-foreground">
            <RelativeTime date={e.at} /> · <span className="num">{formatExact(e.at)}</span>
          </p>
        </Step>
      ))}
      {pending && (
        <Step last>
          <p className="text-ui text-muted-foreground">{pending}</p>
        </Step>
      )}
    </ol>
  );
}

function RelatedRow({ alert }: { alert: RelatedAlert }) {
  return (
    <li className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5 text-ui">
      <Link to={`/alerts/${alert.alert_id}`} className="min-w-0 flex-1 basis-48 truncate text-accent-text hover:underline">
        {alert.title}
      </Link>
      <SeverityBadge severity={alert.severity} />
      <AlertStateBadge status={alert.status} />
      <RelativeTime date={alert.triggered_at} className="text-xs text-muted-foreground" />
    </li>
  );
}

/** What explains this alert, or what it explains. Nothing when it stands alone. */
export function RelatedAlerts({ id }: { id: string }) {
  const { data } = useIncident(id); // the time line shows a failed request
  if (!data || (!data.cause && data.effects.length === 0)) return null;
  const rows = data.cause ? [data.cause] : data.effects;
  return (
    <Section
      title={data.cause ? "What explains it" : `What follows from it (${rows.length})`}
      description={
        data.cause
          ? "This alert was not sent by itself. If it is still open half an hour after the other one ended, it is sent."
          : "These alerts are part of this one, so nobody gets a separate message for them."
      }
    >
      <ul className="divide-y divide-border-subtle rounded-lg border border-border">
        {rows.map((a) => (
          <RelatedRow key={a.alert_id} alert={a} />
        ))}
      </ul>
    </Section>
  );
}
