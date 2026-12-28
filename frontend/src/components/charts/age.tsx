import { cn, formatDuration } from "@/lib/utils";
import { statusToken, type StatusKind } from "@/lib/status";
import { formatAge } from "./format";


/** Time since the last commit, drawn on a 0-2 minute scale and coloured by pipeline health. */
export function AgeBar({ seconds, kind, className }: { seconds: number | null; kind: StatusKind; className?: string }) {
  const pct = seconds == null ? 0 : Math.min(100, Math.max(2, (seconds / 120) * 100));
  return (
    <span className={cn("relative block h-1.5 rounded-full bg-surface-3", className)} aria-hidden="true">
      {seconds != null && (
        <span
          className="absolute inset-y-0 left-0 rounded-full"
          style={{ width: `${pct}%`, background: `var(--status-${statusToken(kind)})` }}
        />
      )}
    </span>
  );
}

/**
 * Data age over time, from real commit timestamps: it climbs until a commit
 * lands, then drops to zero. Covers up to the last 10 minutes of the log.
 */
export function AgeSawtooth({ commitTimes, now }: { commitTimes: number[]; now: number }) {
  const times = [...commitTimes].filter((t) => Number.isFinite(t) && t <= now + 5000).sort((a, b) => a - b);
  const span = Math.min(600_000, Math.max(1000, now - (times[0] ?? now)));
  const start = now - span;
  let last = [...times].reverse().find((t) => t <= start) ?? times[0] ?? now;
  const points: Array<[number, number]> = [[start, Math.max(0, start - last)]];
  for (const t of times) {
    if (t <= start) continue;
    points.push([t, t - last], [t, 0]);
    last = t;
  }
  points.push([now, Math.max(0, now - last)]);
  const peak = Math.max(1000, ...points.map((p) => p[1]));
  const d = points.map(([t, age]) => `${((t - start) / span) * 1000},${196 - (age / peak) * 188}`).join(" ");
  return (
    <div className="flex h-full min-h-0 flex-col px-4 pb-2">
      <svg
        className="min-h-10 w-full flex-1"
        viewBox="0 0 1000 200"
        preserveAspectRatio="none"
        role="img"
        aria-label={`Data age over the last ${formatDuration(Math.round(span / 1000))}, peak ${formatAge(peak / 1000)}`}
      >
        <polyline points={d} fill="none" stroke="var(--accent)" strokeWidth="1.6" strokeLinejoin="round" vectorEffect="non-scaling-stroke" />
      </svg>
      <div className="flex shrink-0 justify-between gap-2 text-xs text-faint">
        <span>−{formatDuration(Math.round(span / 1000))}</span>
        <span>peak {formatAge(peak / 1000)}</span>
        <span>now</span>
      </div>
    </div>
  );
}
