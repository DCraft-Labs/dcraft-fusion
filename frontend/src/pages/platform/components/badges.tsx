import { Badge } from "@/components/ui/badge";
import { StatusBadge } from "@/components/ui/status-badge";
import type { StatusKind } from "@/lib/status";
import { JOB_STATUS, MODE_LABEL, TAG_LABEL, sentence } from "../labels";
import type { Decision, Finding, Mode, Tag } from "../types";

const MODE_KIND: Record<Mode, StatusKind> = { off: "paused", watch: "initial", enforce: "healthy" };

/** Watching changes nothing for anyone, so it never looks like enforcing. */
export function ModeBadge({ mode }: { mode: Mode }) {
  return <StatusBadge kind={MODE_KIND[mode]} label={MODE_LABEL[mode]} size="sm" variant={mode === "enforce" ? "soft" : "plain"} />;
}

const DONE = { allow: "Allowed", mask: "Masked", filter: "Rows left out", deny: "Blocked" };
const WOULD = { allow: "Would allow", mask: "Would mask", filter: "Would leave rows out", deny: "Would block" };

export function DecisionBadge({ decision, mode }: Pick<Decision, "decision" | "mode">) {
  const enforced = mode === "enforce";
  const kind: StatusKind = decision === "allow" ? "neutral" : !enforced ? "initial" : decision === "deny" ? "failed" : "lagging";
  return <StatusBadge kind={kind} label={(enforced ? DONE : WOULD)[decision]} size="sm" variant={enforced ? "soft" : "plain"} />;
}

const SEVERITY: Record<Finding["severity"], { kind: StatusKind; label: string }> = {
  high: { kind: "failed", label: "High" },
  medium: { kind: "degraded", label: "Medium" },
  low: { kind: "neutral", label: "Low" },
};

export function SeverityBadge({ severity }: { severity: Finding["severity"] }) {
  const s = SEVERITY[severity] ?? { kind: "neutral" as const, label: sentence(severity) };
  return <StatusBadge kind={s.kind} label={s.label} size="sm" />;
}

export function JobBadge({ status }: { status: string }) {
  const s = JOB_STATUS[status] ?? { kind: "neutral" as const, label: sentence(status) };
  return <StatusBadge kind={s.kind} label={s.label} size="sm" />;
}

/** A column nobody looked at is "not checked", which is not the same as harmless. */
export function TagBadge({ tag, suggested }: { tag: Tag | null; suggested?: boolean }) {
  if (!tag) return <StatusBadge kind="lagging" label="Not checked" size="sm" variant="plain" />;
  return (
    <span className="inline-flex flex-wrap items-center gap-1.5">
      <Badge variant={tag === "none" ? "outline" : "info"}>{TAG_LABEL[tag]}</Badge>
      {suggested && <span className="text-xs text-muted-foreground">suggested</span>}
    </span>
  );
}
