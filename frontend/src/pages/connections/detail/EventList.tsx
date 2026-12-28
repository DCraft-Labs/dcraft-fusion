import { Link } from "react-router-dom";
import { format, isToday } from "date-fns";
import { Activity, AlertTriangle, Bell, Download, GitBranch, XCircle } from "lucide-react";
import type { PipelineEvent } from "./live-data";
import { formatExact } from "@/lib/relative";

export interface EventItem extends PipelineEvent {
  key: string;
  connection?: { id: string; name: string };
  /** Where the message leads (an alert's page). */
  href?: string;
}

const ICONS: Record<string, typeof Activity> = {
  schema_change: GitBranch,
  alert: Bell,
  initial_load: Download,
  sink_error: AlertTriangle,
  connection: Activity,
};

function color(severity: string) {
  if (severity === "error" || severity === "critical") return "var(--status-failed)";
  if (severity === "warning") return "var(--status-lagging)";
  return "var(--text-muted)";
}

function when(iso: string) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return isToday(d) ? format(d, "HH:mm") : format(d, "MMM d");
}

export function EventList({ items, wrap = false }: { items: EventItem[]; wrap?: boolean }) {
  return (
    <ul>
      {items.map((e) => {
        const Icon = e.severity === "error" ? XCircle : (ICONS[e.kind] ?? Activity);
        const message = wrap ? e.message : <span className="line-clamp-2">{e.message}</span>;
        return (
          <li key={e.key} className="grid grid-cols-[3rem_1rem_minmax(0,1fr)] items-start gap-2 border-b border-border-subtle px-4 py-1.5 text-ui last:border-b-0">
            <time dateTime={e.at} title={formatExact(e.at)} className="num text-xs leading-5 text-muted-foreground">
              {when(e.at)}
            </time>
            <Icon className="mt-0.5 size-3.5" style={{ color: color(e.severity) }} aria-label={`${e.severity} ${e.kind.replace(/_/g, " ")}`} />
            <div className="min-w-0 [overflow-wrap:anywhere]" title={wrap ? undefined : e.message}>
              {e.connection && (
                <Link to={`/connections/${e.connection.id}`} className="mr-1 font-semibold text-foreground hover:text-accent-text">
                  {e.connection.name}
                </Link>
              )}
              {e.href ? (
                <Link to={e.href} className="hover:underline hover:underline-offset-4">
                  {message}
                </Link>
              ) : (
                message
              )}
            </div>
          </li>
        );
      })}
    </ul>
  );
}
