import { cn, formatCompact, formatNumber } from "@/lib/utils";

export interface MinuteBucket {
  t: string;
  inserts: number;
  updates: number;
  deletes: number;
}

const SLOTS = 60;

const total = (m: MinuteBucket) => m.inserts + m.updates + m.deletes;

/** Change events per minute, stacked insert / update / delete, newest on the right. */
export function ChangeTape({
  minutes,
  peak,
  scale = "linear",
  className,
}: {
  minutes: MinuteBucket[];
  /** Shared maximum so several tapes compare. */
  peak?: number;
  /** `sqrt` keeps quiet pipelines visible next to busy ones. */
  scale?: "linear" | "sqrt";
  className?: string;
}) {
  const end = minutes.reduce((max, m) => Math.max(max, Date.parse(m.t)), 0);
  const top = Math.max(peak ?? 0, ...minutes.map(total), 1);
  const H = 40;
  const sums = minutes.reduce(
    (a, m) => ({ i: a.i + m.inserts, u: a.u + m.updates, d: a.d + m.deletes }),
    { i: 0, u: 0, d: 0 },
  );
  return (
    <svg
      className={cn("block w-full", className)}
      viewBox={`0 0 ${SLOTS} ${H}`}
      preserveAspectRatio="none"
      role="img"
      aria-label={`Last 60 minutes: ${formatNumber(sums.i)} inserts, ${formatNumber(sums.u)} updates, ${formatNumber(sums.d)} deletes`}
    >
      {minutes.map((m) => {
        const n = total(m);
        const slot = SLOTS - 1 - Math.round((end - Date.parse(m.t)) / 60_000);
        if (!n || slot < 0 || slot >= SLOTS) return null;
        const ratio = scale === "sqrt" ? Math.sqrt(n / top) : n / top;
        const height = Math.max(1.5, ratio * (H - 1));
        const hi = (height * m.inserts) / n;
        const hu = (height * m.updates) / n;
        const hd = height - hi - hu;
        return (
          <g key={m.t}>
            <title>{`${new Date(m.t).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}: +${formatNumber(m.inserts)} ~${formatNumber(m.updates)} −${formatNumber(m.deletes)}`}</title>
            {m.inserts > 0 && <rect x={slot + 0.14} width={0.72} y={H - hi} height={hi} fill="var(--op-insert)" />}
            {m.updates > 0 && <rect x={slot + 0.14} width={0.72} y={H - hi - hu} height={hu} fill="var(--op-update)" />}
            {m.deletes > 0 && <rect x={slot + 0.14} width={0.72} y={H - height} height={hd} fill="var(--op-delete)" />}
          </g>
        );
      })}
    </svg>
  );
}

/** "+3.3K ~6.0K −94" */
export function OpCounts({
  inserts,
  updates,
  deletes,
  exact = false,
  className,
}: {
  inserts: number;
  updates: number;
  deletes: number;
  exact?: boolean;
  className?: string;
}) {
  const f = exact ? formatNumber : formatCompact;
  return (
    <span className={cn("num whitespace-nowrap font-mono text-xs", className)}>
      <span className="text-[var(--op-insert)]" title="inserts">+{f(inserts)}</span>{" "}
      <span className="text-[var(--op-update)]" title="updates">~{f(updates)}</span>{" "}
      <span className="text-[var(--op-delete)]" title="deletes">−{f(deletes)}</span>
    </span>
  );
}

export function OpLegend({ className }: { className?: string }) {
  return (
    <span className={cn("inline-flex items-center gap-2.5 whitespace-nowrap text-xs text-muted-foreground", className)}>
      {(["insert", "update", "delete"] as const).map((op) => (
        <span key={op} className="inline-flex items-center gap-1">
          <i className="size-2 rounded-[2px]" style={{ background: `var(--op-${op})` }} aria-hidden="true" />
          {op}
        </span>
      ))}
    </span>
  );
}
