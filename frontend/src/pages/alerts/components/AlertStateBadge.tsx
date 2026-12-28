import { StatusBadge } from "@/components/ui/status-badge";
import type { StatusKind } from "@/lib/status";

const STATE: Record<string, { kind: StatusKind; label: string }> = {
  active: { kind: "failed", label: "Firing" },
  acknowledged: { kind: "lagging", label: "Acknowledged" },
  resolved: { kind: "healthy", label: "Resolved" },
};

export function AlertStateBadge({ status, size = "sm" }: { status?: string | null; size?: "sm" | "md" }) {
  const s = STATE[(status ?? "").toLowerCase()] ?? { kind: "neutral" as const, label: status ?? "Unknown" };
  return <StatusBadge kind={s.kind} label={s.label} size={size} />;
}
