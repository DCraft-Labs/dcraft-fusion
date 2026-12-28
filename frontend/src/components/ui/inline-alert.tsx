import type { ReactNode } from "react";
import { CheckCircle2, CircleAlert, Info, TriangleAlert, X, type LucideIcon } from "lucide-react";
import { cn } from "@/lib/utils";

type Tone = "info" | "success" | "warning" | "error" | "neutral";

const TONE: Record<Tone, { token: string; icon: LucideIcon }> = {
  info: { token: "initial", icon: Info },
  success: { token: "healthy", icon: CheckCircle2 },
  warning: { token: "lagging", icon: TriangleAlert },
  error: { token: "failed", icon: CircleAlert },
  neutral: { token: "paused", icon: Info },
};

interface InlineAlertProps {
  tone?: Tone;
  title?: ReactNode;
  children?: ReactNode;
  /** Trailing action (e.g. a small Button). Wraps under the text on narrow widths. */
  action?: ReactNode;
  /** Override the tone icon; pass `null` for no icon. */
  icon?: ReactNode | null;
  onDismiss?: () => void;
  className?: string;
}

/** Callout with icon, tinted background and a full hairline border. */
export function InlineAlert({ tone = "info", title, children, action, icon, onDismiss, className }: InlineAlertProps) {
  const cfg = TONE[tone];
  const Icon = cfg.icon;
  return (
    <div
      role={tone === "error" ? "alert" : "status"}
      className={cn(
        "flex min-w-0 flex-wrap items-start gap-x-3 gap-y-2 rounded-lg border px-3.5 py-3 text-ui sm:flex-nowrap",
        className,
      )}
      style={{
        backgroundColor: `var(--status-${cfg.token}-soft)`,
        borderColor: `var(--status-${cfg.token}-line)`,
      }}
    >
      {icon !== null && (
        <span className="mt-0.5 shrink-0 [&_svg]:size-4" style={{ color: `var(--status-${cfg.token})` }} aria-hidden="true">
          {icon ?? <Icon />}
        </span>
      )}
      <div className="min-w-0 flex-1 basis-48">
        {title && <p className="font-medium leading-5 text-foreground">{title}</p>}
        {children && (
          <div className={cn("leading-5 text-foreground/80 [overflow-wrap:anywhere]", title && "mt-0.5")}>{children}</div>
        )}
      </div>
      {(action || onDismiss) && (
        <div className="flex shrink-0 items-center gap-1 max-sm:pl-7">
          {action}
          {onDismiss && (
            <button
              type="button"
              onClick={onDismiss}
              aria-label="Dismiss"
              className="relative hit-area flex size-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-surface-3 hover:text-foreground"
            >
              <X className="size-4" />
            </button>
          )}
        </div>
      )}
    </div>
  );
}
