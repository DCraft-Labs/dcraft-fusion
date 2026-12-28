import { CircleAlert, Info, OctagonAlert, TriangleAlert, type LucideIcon } from "lucide-react";
import { cn } from "@/lib/utils";
import { severityLabel } from "./alert-options";

const SEVERITY: Record<string, { token: string; icon: LucideIcon }> = {
  critical: { token: "failed", icon: OctagonAlert },
  error: { token: "degraded", icon: CircleAlert },
  warning: { token: "lagging", icon: TriangleAlert },
  info: { token: "initial", icon: Info },
};

interface SeverityBadgeProps {
  severity?: string | null;
  size?: "sm" | "md";
  className?: string;
}

/** Severity chip: hue + icon + text, never color alone. */
export function SeverityBadge({ severity, size = "sm", className }: SeverityBadgeProps) {
  const cfg = SEVERITY[(severity ?? "").toLowerCase()] ?? { token: "paused", icon: Info };
  const Icon = cfg.icon;
  return (
    <span
      className={cn(
        "inline-flex min-w-0 items-center gap-1.5 whitespace-nowrap rounded-full border font-medium",
        size === "sm" ? "h-5 px-2 text-xs" : "h-6 px-2.5 text-xs",
        className,
      )}
      style={{
        color: `var(--status-${cfg.token})`,
        backgroundColor: `var(--status-${cfg.token}-soft)`,
        borderColor: `var(--status-${cfg.token}-line)`,
      }}
    >
      <Icon className={size === "sm" ? "size-3" : "size-3.5"} aria-hidden="true" />
      <span className="truncate">{severityLabel(severity)}</span>
    </span>
  );
}
