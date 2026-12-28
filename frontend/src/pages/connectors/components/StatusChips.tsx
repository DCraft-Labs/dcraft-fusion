import { StatusBadge } from "@/components/ui/status-badge";
import { RelativeTime } from "@/components/ui/relative-time";
import { REACHABILITY_KIND, REACHABILITY_LABEL, reachability, resourceStatus } from "./connector-meta";

export function ResourceStatusBadge({ status, size = "md", variant = "soft" }: { status?: string | null; size?: "sm" | "md"; variant?: "soft" | "dot" | "plain" }) {
  const { kind, label } = resourceStatus(status);
  return <StatusBadge kind={kind} label={label} size={size} variant={variant} />;
}

/** Result of the last connection test: reachable / unreachable / not tested, with when. */
export function ReachabilityBadge({
  status,
  at,
  size = "sm",
  showTime = true,
}: {
  status?: string | null;
  at?: string | null;
  size?: "sm" | "md";
  showTime?: boolean;
}) {
  const r = reachability(status);
  return (
    <span className="inline-flex min-w-0 items-center gap-2">
      <StatusBadge kind={REACHABILITY_KIND[r]} label={REACHABILITY_LABEL[r]} variant="dot" size={size} />
      {showTime && r !== "untested" && at && (
        <span className="num text-xs text-muted-foreground">
          <RelativeTime date={at} />
        </span>
      )}
    </span>
  );
}
