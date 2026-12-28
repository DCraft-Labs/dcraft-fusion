import type { LucideIcon } from "lucide-react";
import { CheckCircle2, Clock, AlertTriangle, XCircle, Pause, DownloadCloud, Circle, CircleDashed } from "lucide-react";
import { cn } from "@/lib/utils";
import { STATUS_LABEL, statusToken, type StatusKind } from "@/lib/status";

/**
 * StatusBadge: color-blind-safe hue + icon + text (never color alone).
 * Pass a StatusKind (map backend strings with statusKind() from lib/status).
 */
const ICONS: Record<StatusKind, LucideIcon> = {
  healthy: CheckCircle2,
  lagging: Clock,
  degraded: AlertTriangle,
  failed: XCircle,
  paused: Pause,
  initial: DownloadCloud,
  draft: CircleDashed,
  neutral: Circle,
};

interface StatusBadgeProps {
  kind: StatusKind;
  /** Override the default label (e.g. show the raw status text). */
  label?: string;
  size?: "sm" | "md";
  /**
   * `soft` (default): tinted chip with icon. `dot`: dot + text, no chip; use in
   * dense tables. `plain`: icon + text, no chip.
   */
  variant?: "soft" | "dot" | "plain";
  /** Pulse the dot (dot variant) to signal live data flow. */
  pulse?: boolean;
  className?: string;
}

export function StatusBadge({ kind, label, size = "md", variant = "soft", pulse = false, className }: StatusBadgeProps) {
  const token = statusToken(kind);
  const Icon = ICONS[kind] ?? Circle;
  const color = `var(--status-${token})`;
  const text = label ?? STATUS_LABEL[kind] ?? STATUS_LABEL.neutral;

  if (variant === "dot") {
    return (
      <span
        className={cn(
          "inline-flex min-w-0 items-center gap-2 whitespace-nowrap font-medium text-foreground",
          size === "sm" ? "text-xs" : "text-ui",
          className,
        )}
      >
        <span className="relative flex size-2 shrink-0" aria-hidden="true">
          {pulse && (
            <span
              className="motion-ping absolute inset-0 rounded-full"
              style={{ backgroundColor: color, animation: "fx-ping 1.8s var(--ease-out) infinite" }}
            />
          )}
          <span className="relative size-2 rounded-full" style={{ backgroundColor: color }} />
        </span>
        <span className="truncate">{text}</span>
      </span>
    );
  }

  return (
    <span
      className={cn(
        "inline-flex min-w-0 items-center gap-1.5 whitespace-nowrap font-medium",
        variant === "soft" && "rounded-full border",
        variant === "soft" && (size === "sm" ? "h-5 px-2 text-xs" : "h-6 px-2.5 text-xs"),
        variant === "plain" && (size === "sm" ? "text-xs" : "text-ui"),
        className,
      )}
      style={{
        color,
        backgroundColor: variant === "soft" ? `var(--status-${token}-soft)` : undefined,
        borderColor: variant === "soft" ? `var(--status-${token}-line)` : undefined,
      }}
    >
      <Icon className={size === "sm" ? "size-3" : "size-3.5"} aria-hidden="true" />
      <span className="truncate">{text}</span>
    </span>
  );
}
