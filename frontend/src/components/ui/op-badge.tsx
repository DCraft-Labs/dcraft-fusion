import { Plus, Pencil, Minus, Camera, HelpCircle, type LucideIcon } from "lucide-react";
import { cn } from "@/lib/utils";
import { opKind, type OpKind } from "@/lib/status";

const OP: Record<OpKind, { label: string; icon: LucideIcon; color: string; soft: string }> = {
  insert: { label: "Insert", icon: Plus, color: "var(--op-insert)", soft: "var(--op-insert-soft)" },
  update: { label: "Update", icon: Pencil, color: "var(--op-update)", soft: "var(--op-update-soft)" },
  delete: { label: "Delete", icon: Minus, color: "var(--op-delete)", soft: "var(--op-delete-soft)" },
  snapshot: { label: "Snapshot", icon: Camera, color: "var(--status-initial)", soft: "var(--status-initial-soft)" },
  unknown: { label: "Unknown", icon: HelpCircle, color: "var(--status-paused)", soft: "var(--status-paused-soft)" },
};

interface OpBadgeProps {
  /** OpKind or a raw op code ("c", "u", "d", "r", "INSERT", ...). */
  op: OpKind | string;
  /** Show the icon only (label stays available to screen readers and as a tooltip). */
  compact?: boolean;
  className?: string;
}

/** Change-event operation chip: insert (green +), update (amber pencil), delete (destructive −). */
export function OpBadge({ op, compact = false, className }: OpBadgeProps) {
  const kind = op in OP ? (op as OpKind) : opKind(op);
  const cfg = OP[kind];
  const Icon = cfg.icon;
  return (
    <span
      title={compact ? cfg.label : undefined}
      className={cn(
        "inline-flex h-5 shrink-0 items-center gap-1 rounded-[5px] text-xs font-medium",
        compact ? "w-5 justify-center" : "px-1.5",
        className,
      )}
      style={{ color: cfg.color, backgroundColor: cfg.soft }}
    >
      <Icon className="size-3" strokeWidth={2.5} aria-hidden="true" />
      {compact ? <span className="sr-only">{cfg.label}</span> : cfg.label}
    </span>
  );
}
