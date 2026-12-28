import { Link } from "react-router-dom";
import { Button } from "@/components/ui/button";
import { InlineAlert } from "@/components/ui/inline-alert";
import { RelativeTime } from "@/components/ui/relative-time";
import type { Alert } from "@/pages/alerts/components/api";

/** What the worker said, in full: it often holds the command that solves it. */
export function CaptureStopped({ alert, className }: { alert: Alert; className?: string }) {
  return (
    <InlineAlert
      tone="error"
      title="Copying stopped: the source cannot be read"
      className={className}
      action={
        <Button size="sm" variant="outline" asChild>
          <Link to={`/alerts/${alert.alert_id}`}>Open alert</Link>
        </Button>
      }
    >
      <p className="max-h-40 overflow-auto whitespace-pre-wrap">{alert.message || "The worker gave no reason."}</p>
      <p className="mt-1 text-xs text-muted-foreground">
        First reported <RelativeTime date={alert.triggered_at} />. The worker tries again every 5 minutes.
      </p>
    </InlineAlert>
  );
}
